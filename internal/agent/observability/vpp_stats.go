package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"
)

// CLIVPPClient runs VPP CLI commands over the VPP CLI unix socket.
type CLIVPPClient struct {
	socketPath string
	timeout    time.Duration
}

// NewCLIVPPClient creates a VPP CLI client.
func NewCLIVPPClient(socketPath string, timeout time.Duration) *CLIVPPClient {
	if socketPath == "" {
		socketPath = "/run/vpp/cli.sock"
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &CLIVPPClient{socketPath: socketPath, timeout: timeout}
}

// Run executes a command and returns its output.
func (c *CLIVPPClient) Run(command string) (string, error) {
	conn, err := net.DialTimeout("unix", c.socketPath, c.timeout)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return "", err
	}
	if _, err := io.WriteString(conn, command+"\n"); err != nil {
		return "", err
	}

	var data []byte
	buf := make([]byte, 4096)
	gotData := false
	sentPager := 0
	for len(data) < 4*1024*1024 {
		if gotData {
			if err := conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
				return "", err
			}
		}
		n, err := conn.Read(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
			gotData = true
			// VPP CLI enables a pager for telnet-style sessions. Advance every
			// "-- more --" prompt so long command output is returned completely.
			if count := bytesCount(data, []byte("-- more --")); count > sentPager {
				for sentPager < count {
					if _, werr := io.WriteString(conn, " "); werr != nil {
						return "", werr
					}
					sentPager++
				}
				if err := conn.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
					return "", err
				}
				continue
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				if gotData {
					break
				}
				continue
			}
			return "", err
		}
	}
	if len(data) == 0 {
		return "", fmt.Errorf("empty VPP CLI response")
	}
	return trimCommandEcho(stripTelnet(data), command), nil
}

func bytesCount(data, needle []byte) int {
	return strings.Count(string(data), string(needle))
}

func stripTelnet(data []byte) string {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); i++ {
		if data[i] != 0xff {
			out = append(out, data[i])
			continue
		}
		if i+1 >= len(data) {
			break
		}
		cmd := data[i+1]
		switch {
		case cmd == 0xff:
			out = append(out, 0xff)
			i++
		case cmd >= 251 && cmd <= 254:
			i += 2
		case cmd == 250:
			i += 2
			for i+1 < len(data) {
				if data[i] == 0xff && data[i+1] == 240 {
					i++
					break
				}
				i++
			}
		default:
			i++
		}
	}
	return string(out)
}

func trimCommandEcho(output, command string) string {
	idx := strings.Index(output, command)
	if idx < 0 {
		return output
	}
	rest := output[idx+len(command):]
	nl := strings.Index(rest, "\n")
	if nl < 0 {
		return ""
	}
	return rest[nl+1:]
}

// VPPStatsPoller periodically polls VPP CLI counters and exports them.
type VPPStatsPoller struct {
	metrics  *Metrics
	cli      *CLIVPPClient
	interval time.Duration
	logger   *slog.Logger

	previousFlows map[string]bool
}

// NewVPPStatsPoller creates a poller for VPP LB and interface counters.
func NewVPPStatsPoller(cli *CLIVPPClient, interval time.Duration, metrics *Metrics, logger *slog.Logger) *VPPStatsPoller {
	if cli == nil {
		cli = NewCLIVPPClient("", 0)
	}
	if interval <= 0 {
		interval = 10 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &VPPStatsPoller{
		metrics:       metrics,
		cli:           cli,
		interval:      interval,
		logger:        logger.With("component", "vpp-stats-poller"),
		previousFlows: make(map[string]bool),
	}
}

// Run polls until ctx is cancelled.
func (p *VPPStatsPoller) Run(ctx context.Context) {
	if _, err := os.Stat(p.cli.socketPath); err != nil {
		p.logger.Info("VPP CLI socket unavailable; per-VIP traffic metrics disabled", "socket", p.cli.socketPath)
		return
	}
	p.PollOnce()
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.PollOnce()
		}
	}
}

// PollOnce collects one snapshot of VPP counters.
func (p *VPPStatsPoller) PollOnce() {
	if out, err := p.cli.Run("show lb vips verbose"); err != nil {
		p.metrics.ObserveStatsPollFailure("lb_vips")
		p.logger.Debug("failed to poll VPP LB VIP counters", "error", err)
	} else {
		p.updateLBStats(parseLBVIPOutput(out))
	}
	if out, err := p.cli.Run("show interface"); err != nil {
		p.metrics.ObserveStatsPollFailure("interfaces")
		p.logger.Debug("failed to poll VPP interface counters", "error", err)
	} else {
		p.updateInterfaceStats(parseInterfaceOutput(out))
	}
}

func (p *VPPStatsPoller) updateLBStats(stats []VPPVIPPackets) {
	if p.metrics == nil {
		return
	}
	currentFlows := make(map[string]bool)
	for _, vipStats := range stats {
		vipName, labels := p.metrics.vipLabelsForAddress(vipStats.Address, vipStats.Port, vipStats.Proto)
		for kind, value := range vipStats.Counts {
			key := strings.Join([]string{"vip", vipName, vipStats.Address, labels.port, labels.protocol, kind}, "|")
			delta := p.metrics.counterDelta(key, value)
			if delta > 0 {
				p.metrics.vipPacketsTotal.WithLabelValues(vipName, vipStats.Address, labels.port, labels.protocol, kind).Add(float64(delta))
			}
		}
		for backend, flows := range vipStats.Flows {
			key := vipName + "|" + backend
			currentFlows[key] = true
			p.metrics.vipBackendFlows.WithLabelValues(vipName, backend).Set(float64(flows))
		}
	}
	for key := range p.previousFlows {
		if currentFlows[key] {
			continue
		}
		parts := strings.SplitN(key, "|", 2)
		if len(parts) == 2 {
			p.metrics.vipBackendFlows.DeleteLabelValues(parts[0], parts[1])
		}
	}
	p.previousFlows = currentFlows
}

func (p *VPPStatsPoller) updateInterfaceStats(stats []InterfaceStats) {
	if p.metrics == nil {
		return
	}
	for _, iface := range stats {
		if iface.Name == "" || iface.Name == "local0" {
			continue
		}
		if iface.Rx > 0 {
			key := "if_rx|" + iface.Name
			if delta := p.metrics.counterDelta(key, iface.Rx); delta > 0 {
				p.metrics.vppInterfaceRx.WithLabelValues(iface.Name).Add(float64(delta))
			}
		}
		if iface.Tx > 0 {
			key := "if_tx|" + iface.Name
			if delta := p.metrics.counterDelta(key, iface.Tx); delta > 0 {
				p.metrics.vppInterfaceTx.WithLabelValues(iface.Name).Add(float64(delta))
			}
		}
		if iface.HasDrop {
			key := "if_drops|" + iface.Name
			if delta := p.metrics.counterDelta(key, iface.Drops); delta > 0 {
				p.metrics.vppInterfaceDrops.WithLabelValues(iface.Name).Add(float64(delta))
			}
		}
	}
}

func (m *Metrics) vipLabelsForAddress(address string, port, proto int) (string, vipLabelSet) {
	m.mu.Lock()
	defer m.mu.Unlock()
	vipName := address
	if name, ok := m.addressToVIP[address]; ok && name != "" {
		vipName = name
	}
	labels, ok := m.vipLabels[vipName]
	if !ok || labels.address == "" {
		labels = vipLabelSet{address: address, port: fmt.Sprint(port), protocol: protocolName(proto)}
	}
	return vipName, labels
}

func (m *Metrics) counterDelta(key string, current uint64) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.previousStats[key]
	m.previousStats[key] = current
	if !ok || current < prev {
		return current
	}
	return current - prev
}
