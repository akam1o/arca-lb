package stateless

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"sync/atomic"
	"time"

	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// ClientConfig configures the stateless Controller-stream Agent.
type ClientConfig struct {
	Endpoint          string
	CertFile          string
	KeyFile           string
	CAFile            string
	AgentUUID         string
	TargetRef         string
	ClusterRef        string
	NodeName          string
	Version           string
	Capabilities      []string
	HeartbeatInterval time.Duration
	StatusFreshness   time.Duration
	ReconnectMin      time.Duration
	ReconnectMax      time.Duration
}

// Client maintains an Agent-initiated mTLS stream to the Controller, applies
// full snapshots with ACK/NACK and sends heartbeats.
type Client struct {
	cfg         ClientConfig
	applier     *Applier
	logger      *slog.Logger
	conn        *grpc.ClientConn
	agentClient pb.AgentServiceClient
	agentUUID   string
	lastApplied atomic.Int64
	lastSync    atomic.Int64
	lastContact atomic.Int64
	connected   atomic.Bool
	hadSnapshot bool
}

// SyncStatus reports the Agent's last successful synchronization and whether
// Controller contact is still fresh. A stale status does not stop forwarding.
type SyncStatus struct {
	Connected       bool
	Fresh           bool
	LastSync        time.Time
	LastContact     time.Time
	AppliedRevision int64
}

// Status returns a snapshot of synchronization/status freshness at now.
func (c *Client) Status(now time.Time) SyncStatus {
	lastSync := timeFromUnixNano(c.lastSync.Load())
	lastContact := timeFromUnixNano(c.lastContact.Load())
	fresh := false
	if !lastContact.IsZero() {
		age := now.Sub(lastContact)
		if age < 0 {
			age = 0
		}
		fresh = age <= c.cfg.StatusFreshness
	}
	return SyncStatus{
		Connected:       c.connected.Load(),
		Fresh:           fresh,
		LastSync:        lastSync,
		LastContact:     lastContact,
		AppliedRevision: c.lastApplied.Load(),
	}
}

func timeFromUnixNano(nano int64) time.Time {
	if nano <= 0 {
		return time.Time{}
	}
	return time.Unix(0, nano).UTC()
}

// NewClient validates mTLS configuration and creates the Controller client.
func NewClient(cfg ClientConfig, applier *Applier, logger *slog.Logger) (*Client, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("controller endpoint is required")
	}
	if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.CAFile == "" {
		return nil, fmt.Errorf("controller certFile, keyFile and caFile are required")
	}
	if cfg.TargetRef == "" || cfg.NodeName == "" {
		return nil, fmt.Errorf("controller targetRef and nodeName are required")
	}
	if cfg.Version == "" {
		cfg.Version = "0.18.0"
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 10 * time.Second
	}
	if cfg.StatusFreshness <= 0 {
		cfg.StatusFreshness = 3 * cfg.HeartbeatInterval
	}
	if cfg.ReconnectMin <= 0 {
		cfg.ReconnectMin = time.Second
	}
	if cfg.ReconnectMax < cfg.ReconnectMin {
		cfg.ReconnectMax = 30 * time.Second
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load controller client certificate: %w", err)
	}
	caData, err := os.ReadFile(cfg.CAFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read controller CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caData) {
		return nil, fmt.Errorf("failed to parse controller CA file")
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		MinVersion:   tls.VersionTLS12,
	}
	conn, err := grpc.NewClient(cfg.Endpoint, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		return nil, fmt.Errorf("failed to create controller client: %w", err)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:         cfg,
		applier:     applier,
		logger:      logger.With("component", "stateless-controller-client"),
		conn:        conn,
		agentClient: pb.NewAgentServiceClient(conn),
		agentUUID:   cfg.AgentUUID,
	}, nil
}

// Close closes the underlying gRPC connection.
func (c *Client) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// AgentUUID returns the current enrolled UUID.
func (c *Client) AgentUUID() string {
	return c.agentUUID
}

// LastAppliedRevision returns the last revision successfully applied and ACKed.
func (c *Client) LastAppliedRevision() int64 {
	return c.lastApplied.Load()
}

// Run enrolls and streams until ctx is cancelled, reconnecting with
// exponential backoff. It never deletes retained dataplane state while the
// Controller is unreachable.
func (c *Client) Run(ctx context.Context, onSynced func()) error {
	backoff := c.cfg.ReconnectMin
	for {
		if ctx.Err() != nil {
			return nil
		}
		err := c.runSession(ctx, onSynced)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			c.logger.Warn("controller stream ended; will reconnect", "error", err, "backoff", backoff)
		}
		if !sleepContext(ctx, jitteredBackoff(backoff)) {
			return nil
		}
		backoff *= 2
		if backoff > c.cfg.ReconnectMax {
			backoff = c.cfg.ReconnectMax
		}
	}
}

func (c *Client) runSession(ctx context.Context, onSynced func()) error {
	defer c.connected.Store(false)
	enrollCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	resp, err := c.agentClient.Enroll(enrollCtx, &pb.EnrollAgentRequest{
		AgentUuid:    c.agentUUID,
		TargetRef:    c.cfg.TargetRef,
		ClusterRef:   c.cfg.ClusterRef,
		NodeName:     c.cfg.NodeName,
		Version:      c.cfg.Version,
		Capabilities: append([]string(nil), c.cfg.Capabilities...),
	})
	cancel()
	if err != nil {
		return fmt.Errorf("enrollment failed: %w", err)
	}
	if resp.GetAgentUuid() == "" {
		return fmt.Errorf("controller returned empty agent UUID")
	}
	c.agentUUID = resp.GetAgentUuid()
	if resp.GetClusterRef() != "" {
		c.cfg.ClusterRef = resp.GetClusterRef()
	}
	if c.cfg.ClusterRef == "" {
		return fmt.Errorf("controller returned empty clusterRef")
	}
	c.lastContact.Store(time.Now().UnixNano())

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	stream, err := c.agentClient.Stream(streamCtx)
	if err != nil {
		return fmt.Errorf("failed to open agent stream: %w", err)
	}

	sendMu := make(chan struct{}, 1)
	sendMu <- struct{}{}
	send := func(msg *pb.AgentMessage) error {
		select {
		case <-streamCtx.Done():
			return streamCtx.Err()
		case <-sendMu:
		}
		defer func() { sendMu <- struct{}{} }()
		return stream.Send(msg)
	}

	helloRevision := int64(0)
	if c.hadSnapshot {
		helloRevision = c.lastApplied.Load()
	}
	if err := send(&pb.AgentMessage{Payload: &pb.AgentMessage_Hello{Hello: &pb.AgentHello{
		AgentUuid:           c.agentUUID,
		LastAppliedRevision: helloRevision,
		Version:             c.cfg.Version,
		Capabilities:        append([]string(nil), c.cfg.Capabilities...),
	}}}); err != nil {
		return fmt.Errorf("failed to send hello: %w", err)
	}
	c.connected.Store(true)
	c.logger.Info("agent stream connected", "agent_uuid", c.agentUUID, "target", c.cfg.TargetRef, "cluster", c.cfg.ClusterRef, "node", c.cfg.NodeName)

	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(c.cfg.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-ticker.C:
				if err := send(&pb.AgentMessage{Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.AgentHeartbeat{
					AppliedRevision: c.lastApplied.Load(),
				}}}); err != nil {
					streamCancel()
					return
				}
			}
		}
	}()
	defer func() {
		streamCancel()
		<-heartbeatDone
	}()

	var retryAfterAck error
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		c.lastContact.Store(time.Now().UnixNano())
		switch payload := msg.Payload.(type) {
		case *pb.ControllerMessage_Snapshot:
			snapshot := payload.Snapshot
			if snapshot == nil {
				continue
			}
			vips, convErr := SnapshotToVirtualIPs(snapshot)
			if convErr != nil {
				c.logger.Error("invalid snapshot received", "revision", snapshot.GetRevision(), "error", convErr)
				if err := send(applyResultMessage(snapshot.GetRevision(), pb.ApplyStatus_APPLY_STATUS_FAILED, convErr.Error())); err != nil {
					return err
				}
				retryAfterAck = fmt.Errorf("snapshot revision %d is invalid: %w", snapshot.GetRevision(), convErr)
				continue
			}
			if applyErr := c.applier.ApplySnapshot(streamCtx, vips); applyErr != nil {
				c.logger.Error("failed to apply snapshot; previous configuration restored", "revision", snapshot.GetRevision(), "error", applyErr)
				if err := send(applyResultMessage(snapshot.GetRevision(), pb.ApplyStatus_APPLY_STATUS_FAILED, applyErr.Error())); err != nil {
					return err
				}
				retryAfterAck = fmt.Errorf("apply snapshot revision %d: %w", snapshot.GetRevision(), applyErr)
				continue
			}
			c.lastApplied.Store(snapshot.GetRevision())
			c.lastSync.Store(time.Now().UnixNano())
			c.hadSnapshot = true
			c.logger.Info("applied configuration snapshot", "revision", snapshot.GetRevision(), "vips", len(vips))
			if onSynced != nil {
				onSynced()
			}
			if err := send(applyResultMessage(snapshot.GetRevision(), pb.ApplyStatus_APPLY_STATUS_APPLIED, "")); err != nil {
				return err
			}
		case *pb.ControllerMessage_Delta:
			delta := payload.Delta
			if delta == nil {
				continue
			}
			if delta.GetBaseRevision() != c.lastApplied.Load() {
				return fmt.Errorf("delta base revision %d does not match applied revision %d", delta.GetBaseRevision(), c.lastApplied.Load())
			}
			upserts, deletes, convErr := DeltaToChanges(delta)
			if convErr != nil {
				c.logger.Error("invalid delta received", "revision", delta.GetRevision(), "error", convErr)
				if err := send(applyResultMessage(delta.GetRevision(), pb.ApplyStatus_APPLY_STATUS_FAILED, convErr.Error())); err != nil {
					return err
				}
				retryAfterAck = fmt.Errorf("delta revision %d is invalid: %w", delta.GetRevision(), convErr)
				continue
			}
			if applyErr := c.applier.ApplyDelta(streamCtx, upserts, deletes); applyErr != nil {
				c.logger.Error("failed to apply delta; previous configuration restored", "revision", delta.GetRevision(), "error", applyErr)
				if err := send(applyResultMessage(delta.GetRevision(), pb.ApplyStatus_APPLY_STATUS_FAILED, applyErr.Error())); err != nil {
					return err
				}
				retryAfterAck = fmt.Errorf("apply delta revision %d: %w", delta.GetRevision(), applyErr)
				continue
			}
			c.lastApplied.Store(delta.GetRevision())
			c.lastSync.Store(time.Now().UnixNano())
			c.hadSnapshot = true
			c.logger.Info("applied configuration delta", "base_revision", delta.GetBaseRevision(), "revision", delta.GetRevision(), "upserts", len(upserts), "deletes", len(deletes))
			if onSynced != nil {
				onSynced()
			}
			if err := send(applyResultMessage(delta.GetRevision(), pb.ApplyStatus_APPLY_STATUS_APPLIED, "")); err != nil {
				return err
			}
		case *pb.ControllerMessage_ApplyAck:
			if !payload.ApplyAck.GetAccepted() {
				c.logger.Warn("controller rejected apply result", "revision", payload.ApplyAck.GetRevision(), "message", payload.ApplyAck.GetMessage())
			}
			if retryAfterAck != nil {
				// The NACK has been recorded by the Controller. Reconnect and
				// retry after backoff so a transient VPP/FRR startup failure
				// recovers without waiting for another configuration revision.
				return retryAfterAck
			}
		case *pb.ControllerMessage_HeartbeatAck:
			if payload.HeartbeatAck.GetResyncRequired() {
				return fmt.Errorf("controller requested full resync at revision %d", payload.HeartbeatAck.GetRevision())
			}
		case *pb.ControllerMessage_Error:
			ctrlErr := payload.Error
			c.logger.Warn("controller reported error", "code", ctrlErr.GetCode(), "message", ctrlErr.GetMessage(), "retryable", ctrlErr.GetRetryable())
			if !ctrlErr.GetRetryable() {
				return fmt.Errorf("controller error %s: %s", ctrlErr.GetCode(), ctrlErr.GetMessage())
			}
		}
	}
}

func applyResultMessage(revision int64, status pb.ApplyStatus, errMessage string) *pb.AgentMessage {
	return &pb.AgentMessage{Payload: &pb.AgentMessage_ApplyResult{ApplyResult: &pb.ApplyResult{
		Revision: revision,
		Status:   status,
		Error:    errMessage,
	}}}
}

func jitteredBackoff(delay time.Duration) time.Duration {
	if delay <= 0 {
		return 0
	}
	half := delay / 2
	if half <= 0 {
		return delay
	}
	return half + time.Duration(rand.Int63n(int64(half)+1))
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
