// Package observability provides Prometheus metrics for the v2 agent.
package observability

import (
	"bufio"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akam1o/arca-lb/internal/agent/healthcheck"
	"github.com/prometheus/client_golang/prometheus"
)

// BackendStateProvider exposes the current health state of all backends.
type BackendStateProvider interface {
	GetAllBackendStates() map[string]map[string]healthcheck.V2BackendState
}

// Metrics owns the agent's Prometheus collectors.
type Metrics struct {
	logger *slog.Logger

	healthCollector *backendHealthCollector

	reconcileTotal        *prometheus.CounterVec
	reconcileDuration     *prometheus.HistogramVec
	configPropagation     *prometheus.HistogramVec
	failuresTotal         *prometheus.CounterVec
	desiredGeneration     *prometheus.GaugeVec
	appliedGeneration     *prometheus.GaugeVec
	configMismatch        *prometheus.GaugeVec
	vipHealthyBackends    *prometheus.GaugeVec
	vipTotalBackends      *prometheus.GaugeVec
	vipServing            *prometheus.GaugeVec
	vipRouteAdvertised    *prometheus.GaugeVec
	vppReconnectsTotal    prometheus.Counter
	vppErrorsTotal        *prometheus.CounterVec
	vipPacketsTotal       *prometheus.CounterVec
	vipBackendFlows       *prometheus.GaugeVec
	vppInterfaceDrops     *prometheus.CounterVec
	vppInterfaceRx        *prometheus.CounterVec
	vppInterfaceTx        *prometheus.CounterVec
	statsPollFailures     *prometheus.CounterVec
	controllerConnected   prometheus.Gauge
	controllerFresh       prometheus.Gauge
	controllerLastSync    prometheus.Gauge
	controllerLastContact prometheus.Gauge
	controllerRevision    prometheus.Gauge

	mu             sync.Mutex
	desiredSince   map[string]desiredRecord
	appliedGen     map[string]int64
	addressToVIP   map[string]string
	vipLabels      map[string]vipLabelSet
	previousStats  map[string]uint64
	previousIfStat map[string]uint64
}

type desiredRecord struct {
	generation int64
	firstSeen  time.Time
}

type vipLabelSet struct {
	address  string
	port     string
	protocol string
}

// NewMetrics creates and registers the agent collectors on registerer.
func NewMetrics(registerer prometheus.Registerer, provider BackendStateProvider, logger *slog.Logger) (*Metrics, error) {
	if registerer == nil {
		registerer = prometheus.DefaultRegisterer
	}
	if logger == nil {
		logger = slog.Default()
	}

	m := &Metrics{
		logger: logger.With("component", "metrics"),
		reconcileTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_reconcile_total",
			Help: "Total number of VirtualIP reconcile completions.",
		}, []string{"vip"}),
		reconcileDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "arca_lb_reconcile_duration_seconds",
			Help:    "Duration of VirtualIP reconcile cycles.",
			Buckets: prometheus.DefBuckets,
		}, []string{"vip"}),
		configPropagation: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "arca_lb_config_propagation_seconds",
			Help:    "Time from receiving a VirtualIP generation to applying it to the data plane.",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
		}, []string{"vip"}),
		failuresTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_failures_total",
			Help: "Total number of reconcile failures by component.",
		}, []string{"vip", "component"}),
		desiredGeneration: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_desired_generation",
			Help: "Desired VirtualIP generation observed from Kubernetes.",
		}, []string{"vip"}),
		appliedGeneration: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_applied_generation",
			Help: "VirtualIP generation last applied to the data plane.",
		}, []string{"vip"}),
		configMismatch: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_config_mismatch",
			Help: "1 when desired and applied VirtualIP generations differ, otherwise 0.",
		}, []string{"vip"}),
		vipHealthyBackends: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_healthy_backends",
			Help: "Number of healthy backends for a VirtualIP on this agent.",
		}, []string{"vip"}),
		vipTotalBackends: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_total_backends",
			Help: "Number of configured backends for a VirtualIP on this agent.",
		}, []string{"vip"}),
		vipServing: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_serving",
			Help: "1 when the VirtualIP has at least one healthy backend on this agent, otherwise 0.",
		}, []string{"vip"}),
		vipRouteAdvertised: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_route_advertised",
			Help: "1 when the VirtualIP route is advertised by this agent, otherwise 0.",
		}, []string{"vip"}),
		vppReconnectsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "arca_lb_vpp_reconnects_total",
			Help: "Total number of VPP reconnections.",
		}),
		vppErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_vpp_errors_total",
			Help: "Total number of VPP/API errors by operation.",
		}, []string{"operation"}),
		vipPacketsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_vip_packets_total",
			Help: "Total packets observed by VPP LB per VirtualIP and counter kind.",
		}, []string{"vip", "address", "port", "protocol", "kind"}),
		vipBackendFlows: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "arca_lb_vip_backend_flows",
			Help: "Current VPP LB flow count per backend.",
		}, []string{"vip", "backend"}),
		vppInterfaceDrops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_vpp_interface_drops_total",
			Help: "Total VPP interface packet drops.",
		}, []string{"interface"}),
		vppInterfaceRx: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_vpp_interface_rx_packets_total",
			Help: "Total VPP interface received packets.",
		}, []string{"interface"}),
		vppInterfaceTx: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_vpp_interface_tx_packets_total",
			Help: "Total VPP interface transmitted packets.",
		}, []string{"interface"}),
		statsPollFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "arca_lb_vpp_stats_poll_failures_total",
			Help: "Total failed VPP stats/CLI polling attempts.",
		}, []string{"source"}),
		controllerConnected: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "arca_lb_controller_connected",
			Help: "1 when the Agent has an active Controller stream, otherwise 0.",
		}),
		controllerFresh: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "arca_lb_controller_status_fresh",
			Help: "1 when the last Controller contact is within statusFreshness, otherwise 0.",
		}),
		controllerLastSync: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "arca_lb_controller_last_sync_timestamp_seconds",
			Help: "Unix timestamp of the Agent's last successful Controller synchronization.",
		}),
		controllerLastContact: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "arca_lb_controller_last_contact_timestamp_seconds",
			Help: "Unix timestamp of the Agent's last Controller contact.",
		}),
		controllerRevision: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "arca_lb_controller_applied_revision",
			Help: "Last revision applied from the Controller.",
		}),
		desiredSince:   make(map[string]desiredRecord),
		appliedGen:     make(map[string]int64),
		addressToVIP:   make(map[string]string),
		vipLabels:      make(map[string]vipLabelSet),
		previousStats:  make(map[string]uint64),
		previousIfStat: make(map[string]uint64),
	}

	if provider != nil {
		m.healthCollector = newBackendHealthCollector(provider)
	}

	collectors := []prometheus.Collector{
		m.reconcileTotal,
		m.reconcileDuration,
		m.configPropagation,
		m.failuresTotal,
		m.desiredGeneration,
		m.appliedGeneration,
		m.configMismatch,
		m.vipHealthyBackends,
		m.vipTotalBackends,
		m.vipServing,
		m.vipRouteAdvertised,
		m.vppReconnectsTotal,
		m.vppErrorsTotal,
		m.vipPacketsTotal,
		m.vipBackendFlows,
		m.vppInterfaceDrops,
		m.vppInterfaceRx,
		m.vppInterfaceTx,
		m.statsPollFailures,
		m.controllerConnected,
		m.controllerFresh,
		m.controllerLastSync,
		m.controllerLastContact,
		m.controllerRevision,
	}
	if m.healthCollector != nil {
		collectors = append(collectors, m.healthCollector)
	}
	for _, c := range collectors {
		if err := registerer.Register(c); err != nil {
			return nil, fmt.Errorf("failed to register metrics: %w", err)
		}
	}
	return m, nil
}

// UpdateControllerSync updates Controller connectivity, freshness, last sync
// and applied revision gauges for stateless Controller-source Agents.
func (m *Metrics) UpdateControllerSync(connected, fresh bool, lastSync, lastContact time.Time, appliedRevision int64) {
	if m == nil {
		return
	}
	setBool := func(g prometheus.Gauge, value bool) {
		if value {
			g.Set(1)
			return
		}
		g.Set(0)
	}
	setBool(m.controllerConnected, connected)
	setBool(m.controllerFresh, fresh)
	if lastSync.IsZero() {
		m.controllerLastSync.Set(0)
	} else {
		m.controllerLastSync.Set(float64(lastSync.UnixNano()) / 1e9)
	}
	if lastContact.IsZero() {
		m.controllerLastContact.Set(0)
	} else {
		m.controllerLastContact.Set(float64(lastContact.UnixNano()) / 1e9)
	}
	m.controllerRevision.Set(float64(appliedRevision))
}

// ObserveDesiredVIP records a desired VirtualIP generation received from Kubernetes.
func (m *Metrics) ObserveDesiredVIP(vip, address string, port int, protocol string, generation int64) {
	if m == nil {
		return
	}
	now := time.Now()
	m.mu.Lock()
	if prev, ok := m.desiredSince[vip]; !ok || prev.generation != generation {
		m.desiredSince[vip] = desiredRecord{generation: generation, firstSeen: now}
	}
	m.addressToVIP[address] = vip
	m.vipLabels[vip] = vipLabelSet{address: address, port: strconv.Itoa(port), protocol: protocol}
	m.mu.Unlock()

	m.desiredGeneration.WithLabelValues(vip).Set(float64(generation))
	m.updateMismatch(vip)
}

// ObserveAppliedVIP records a generation successfully applied to the data plane.
func (m *Metrics) ObserveAppliedVIP(vip string, generation int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	rec, ok := m.desiredSince[vip]
	m.mu.Unlock()
	if ok && rec.generation == generation && !rec.firstSeen.IsZero() {
		m.configPropagation.WithLabelValues(vip).Observe(time.Since(rec.firstSeen).Seconds())
		m.mu.Lock()
		if cur, exists := m.desiredSince[vip]; exists && cur.generation == generation {
			cur.firstSeen = time.Time{}
			m.desiredSince[vip] = cur
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	m.appliedGen[vip] = generation
	m.mu.Unlock()
	m.appliedGeneration.WithLabelValues(vip).Set(float64(generation))
	m.updateMismatch(vip)
}

func (m *Metrics) updateMismatch(vip string) {
	m.mu.Lock()
	rec, ok := m.desiredSince[vip]
	applied := m.appliedGen[vip]
	m.mu.Unlock()
	if !ok {
		return
	}
	if applied == rec.generation {
		m.configMismatch.WithLabelValues(vip).Set(0)
	} else {
		m.configMismatch.WithLabelValues(vip).Set(1)
	}
}

// ObserveVIPState records the reconciled serving/route/backend state for a VIP.
func (m *Metrics) ObserveVIPState(vip string, healthy, total int, serving, routeAdvertised bool) {
	if m == nil {
		return
	}
	m.vipHealthyBackends.WithLabelValues(vip).Set(float64(healthy))
	m.vipTotalBackends.WithLabelValues(vip).Set(float64(total))
	m.vipServing.WithLabelValues(vip).Set(boolFloat(serving))
	m.vipRouteAdvertised.WithLabelValues(vip).Set(boolFloat(routeAdvertised))
}

// ObserveReconcile records a reconcile completion and duration.
func (m *Metrics) ObserveReconcile(vip string, duration time.Duration) {
	if m == nil {
		return
	}
	m.reconcileTotal.WithLabelValues(vip).Inc()
	m.reconcileDuration.WithLabelValues(vip).Observe(duration.Seconds())
}

// ObserveFailure increments a component failure counter for a VIP.
func (m *Metrics) ObserveFailure(vip, component string) {
	if m == nil {
		return
	}
	m.failuresTotal.WithLabelValues(vip, component).Inc()
}

// ObserveVPPError increments a VPP/API error counter.
func (m *Metrics) ObserveVPPError(operation string) {
	if m == nil {
		return
	}
	m.vppErrorsTotal.WithLabelValues(operation).Inc()
}

// ObserveVPPReconnect increments the VPP reconnect counter.
func (m *Metrics) ObserveVPPReconnect() {
	if m == nil {
		return
	}
	m.vppReconnectsTotal.Inc()
}

// ObserveStatsPollFailure records a failed VPP stats/CLI poll.
func (m *Metrics) ObserveStatsPollFailure(source string) {
	if m == nil {
		return
	}
	m.statsPollFailures.WithLabelValues(source).Inc()
}

// DeleteVIP removes all per-VIP metric series for a deleted VirtualIP.
func (m *Metrics) DeleteVIP(vip string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	labels, hasLabels := m.vipLabels[vip]
	delete(m.desiredSince, vip)
	delete(m.appliedGen, vip)
	delete(m.vipLabels, vip)
	if labels.address != "" {
		delete(m.addressToVIP, labels.address)
	}
	m.mu.Unlock()

	m.reconcileTotal.DeleteLabelValues(vip)
	m.reconcileDuration.DeleteLabelValues(vip)
	m.configPropagation.DeleteLabelValues(vip)
	m.failuresTotal.DeletePartialMatch(prometheus.Labels{"vip": vip})
	m.desiredGeneration.DeleteLabelValues(vip)
	m.appliedGeneration.DeleteLabelValues(vip)
	m.configMismatch.DeleteLabelValues(vip)
	m.vipHealthyBackends.DeleteLabelValues(vip)
	m.vipTotalBackends.DeleteLabelValues(vip)
	m.vipServing.DeleteLabelValues(vip)
	m.vipRouteAdvertised.DeleteLabelValues(vip)
	if hasLabels {
		for _, kind := range []string{"existing_session", "first_session", "untracked", "no_server"} {
			m.vipPacketsTotal.DeleteLabelValues(vip, labels.address, labels.port, labels.protocol, kind)
		}
	}
	m.vipBackendFlows.DeletePartialMatch(prometheus.Labels{"vip": vip})
}

func boolFloat(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

// --- backend health collector ---

type backendHealthCollector struct {
	provider BackendStateProvider
	desc     *prometheus.Desc
}

func newBackendHealthCollector(provider BackendStateProvider) *backendHealthCollector {
	return &backendHealthCollector{
		provider: provider,
		desc: prometheus.NewDesc(
			"arca_lb_backend_up",
			"Backend health state on this agent (1 = up, 0 = down/unknown).",
			[]string{"vip", "backend"},
			nil,
		),
	}
}

func (c *backendHealthCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *backendHealthCollector) Collect(ch chan<- prometheus.Metric) {
	states := c.provider.GetAllBackendStates()
	for vip, backends := range states {
		for backend, state := range backends {
			value := 0.0
			if state == healthcheck.V2StateUp {
				value = 1.0
			}
			ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, value, vip, backend)
		}
	}
}

// --- VPP CLI stats parsing ---

// VPPVIPPackets holds VPP LB counter values for one VIP.
type VPPVIPPackets struct {
	Address string
	Port    int
	Proto   int
	Counts  map[string]uint64
	Flows   map[string]uint64
}

var (
	lbVIPHeaderRe = regexp.MustCompile(`^\s*ip[46]-\S+\s+\[\d+\]\s+(\S+)/\d+\s*$`)
	lbPortRe      = regexp.MustCompile(`^\s*protocol:(\d+)\s+port:(\d+)\s*$`)
	lbCounterRe   = regexp.MustCompile(`^\s*([^:]+):\s+(\d+)\s*$`)
	lbBackendRe   = regexp.MustCompile(`^\s*(\S+)\s+\d+\s+buckets\s+(\d+)\s+flows\b`)
)

func parseLBVIPOutput(output string) []VPPVIPPackets {
	var result []VPPVIPPackets
	var cur *VPPVIPPackets
	scanner := bufio.NewScanner(strings.NewReader(strings.ReplaceAll(output, "\r", "\n")))
	for scanner.Scan() {
		line := scanner.Text()
		if m := lbVIPHeaderRe.FindStringSubmatch(line); m != nil {
			result = append(result, VPPVIPPackets{Address: m[1], Counts: map[string]uint64{}, Flows: map[string]uint64{}})
			cur = &result[len(result)-1]
			continue
		}
		if cur == nil {
			continue
		}
		if m := lbPortRe.FindStringSubmatch(line); m != nil {
			cur.Proto, _ = strconv.Atoi(m[1])
			cur.Port, _ = strconv.Atoi(m[2])
			continue
		}
		if m := lbBackendRe.FindStringSubmatch(line); m != nil {
			flows, _ := strconv.ParseUint(m[2], 10, 64)
			cur.Flows[m[1]] = flows
			continue
		}
		if m := lbCounterRe.FindStringSubmatch(line); m != nil {
			name := strings.ToLower(strings.TrimSpace(m[1]))
			if kind, ok := lbCounterKind(name); ok {
				value, _ := strconv.ParseUint(m[2], 10, 64)
				cur.Counts[kind] = value
			}
		}
	}
	return result
}

func lbCounterKind(name string) (string, bool) {
	switch {
	case strings.Contains(name, "existing session"):
		return "existing_session", true
	case strings.Contains(name, "first session"):
		return "first_session", true
	case strings.Contains(name, "untracked"):
		return "untracked", true
	case strings.Contains(name, "no server"):
		return "no_server", true
	default:
		return "", false
	}
}

// InterfaceStats holds parsed VPP interface counters.
type InterfaceStats struct {
	Name    string
	Rx      uint64
	Tx      uint64
	Drops   uint64
	HasDrop bool
}

var (
	ifaceRxRe    = regexp.MustCompile(`\brx packets\s+(\d+)`)
	ifaceTxRe    = regexp.MustCompile(`\btx packets\s+(\d+)`)
	ifaceDropsRe = regexp.MustCompile(`\bdrops\s+(\d+)`)
)

func parseInterfaceOutput(output string) []InterfaceStats {
	var result []InterfaceStats
	var cur *InterfaceStats
	scanner := bufio.NewScanner(strings.NewReader(strings.ReplaceAll(output, "\r", "\n")))
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Name") {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			result = append(result, InterfaceStats{Name: fields[0]})
			cur = &result[len(result)-1]
		}
		if cur == nil {
			continue
		}
		if m := ifaceRxRe.FindStringSubmatch(line); m != nil {
			cur.Rx, _ = strconv.ParseUint(m[1], 10, 64)
		}
		if m := ifaceTxRe.FindStringSubmatch(line); m != nil {
			cur.Tx, _ = strconv.ParseUint(m[1], 10, 64)
		}
		if m := ifaceDropsRe.FindStringSubmatch(line); m != nil {
			cur.Drops, _ = strconv.ParseUint(m[1], 10, 64)
			cur.HasDrop = true
		}
	}
	return result
}

func protocolName(proto int) string {
	switch proto {
	case 6:
		return "TCP"
	case 17:
		return "UDP"
	default:
		return strconv.Itoa(proto)
	}
}
