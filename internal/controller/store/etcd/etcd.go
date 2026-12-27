// Package etcd implements the Controller storage API on a dedicated arca-lb
// etcd cluster. It uses its own key prefix and never accesses Kubernetes etcd.
package etcd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/akam1o/arca-lb/internal/controller/store"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	// DefaultKeyPrefix is separate from the legacy v1 Controller prefix (/arca-lb).
	DefaultKeyPrefix      = "/arca-lb/controller/v1"
	DefaultDialTimeout    = 5 * time.Second
	DefaultRequestTimeout = 5 * time.Second
	commitMaxRetries      = 8
)

// Config configures the dedicated arca-lb etcd backend.
type Config struct {
	Endpoints      []string
	KeyPrefix      string
	DialTimeout    time.Duration
	RequestTimeout time.Duration
	TLS            bool
	CertFile       string
	KeyFile        string
	CAFile         string
}

// Store is an etcd-backed Controller Store.
type Store struct {
	client         *clientv3.Client
	keyPrefix      string
	requestTimeout time.Duration
}

// New creates an etcd-backed store and initializes the revision key.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if len(cfg.Endpoints) == 0 {
		return nil, fmt.Errorf("etcd endpoints are required")
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	clientCfg := clientv3.Config{Endpoints: cfg.Endpoints, DialTimeout: dialTimeout}
	if cfg.TLS {
		tlsCfg, err := loadTLSConfig(cfg.CertFile, cfg.KeyFile, cfg.CAFile)
		if err != nil {
			return nil, err
		}
		clientCfg.TLS = tlsCfg
	}
	client, err := clientv3.New(clientCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create etcd client: %w", err)
	}
	prefix := strings.TrimRight(cfg.KeyPrefix, "/")
	if prefix == "" {
		prefix = DefaultKeyPrefix
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	s := &Store{client: client, keyPrefix: prefix, requestTimeout: timeout}
	initCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := client.Get(initCtx, s.revisionKey())
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("failed to initialize etcd revision: %w", err)
	}
	if len(resp.Kvs) == 0 {
		txn, err := client.Txn(initCtx).If(
			clientv3.Compare(clientv3.Version(s.revisionKey()), "=", 0),
		).Then(clientv3.OpPut(s.revisionKey(), "0")).Commit()
		if err != nil {
			_ = client.Close()
			return nil, fmt.Errorf("failed to initialize etcd revision: %w", err)
		}
		_ = txn
	}
	return s, nil
}

func loadTLSConfig(certFile, keyFile, caFile string) (*tls.Config, error) {
	caData, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read etcd CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caData) {
		return nil, fmt.Errorf("failed to parse etcd CA file")
	}
	tlsCfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("etcd cert_file and key_file must both be set")
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load etcd client certificate: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	return tlsCfg, nil
}

func (s *Store) Close() error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func (s *Store) contextWithTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, s.requestTimeout)
}

func (s *Store) revisionKey() string { return s.keyPrefix + "/revision" }
func (s *Store) targetKey(name string) string {
	return s.keyPrefix + "/targets/" + name
}
func (s *Store) targetPrefix() string { return s.keyPrefix + "/targets/" }
func (s *Store) clusterKey(name string) string {
	return s.keyPrefix + "/clusters/" + name
}
func (s *Store) clusterPrefix() string { return s.keyPrefix + "/clusters/" }
func (s *Store) vipKey(namespace, name string) string {
	return s.keyPrefix + "/vips/" + namespace + "/" + name
}
func (s *Store) vipPrefix() string { return s.keyPrefix + "/vips/" }
func (s *Store) agentKey(uuid string) string {
	return s.keyPrefix + "/agents/" + uuid
}
func (s *Store) agentPrefix() string { return s.keyPrefix + "/agents/" }
func (s *Store) reportKey(uuid string) string {
	return s.keyPrefix + "/reports/" + uuid
}
func (s *Store) idempotencyKey(keyHash string) string {
	return s.keyPrefix + "/idempotency/" + keyHash
}
func (s *Store) changeKey(revision int64) string {
	return fmt.Sprintf("%s/changes/%020d", s.keyPrefix, revision)
}
func (s *Store) changePrefix() string { return s.keyPrefix + "/changes/" }
func (s *Store) sessionKey(uuid string) string {
	return s.keyPrefix + "/sessions/" + uuid
}

func (s *Store) GetRevision(ctx context.Context) (int64, error) {
	ctx, cancel := s.contextWithTimeout(ctx)
	defer cancel()
	resp, err := s.client.Get(ctx, s.revisionKey())
	if err != nil {
		return 0, fmt.Errorf("failed to read etcd revision: %w", err)
	}
	if len(resp.Kvs) == 0 {
		return 0, nil
	}
	rev, err := strconv.ParseInt(string(resp.Kvs[0].Value), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid etcd revision value: %w", err)
	}
	return rev, nil
}

func (s *Store) getJSON(ctx context.Context, key string, out any) error {
	ctx, cancel := s.contextWithTimeout(ctx)
	defer cancel()
	resp, err := s.client.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("failed to read etcd key %s: %w", key, err)
	}
	if len(resp.Kvs) == 0 {
		return store.ErrNotFound
	}
	if err := json.Unmarshal(resp.Kvs[0].Value, out); err != nil {
		return fmt.Errorf("failed to decode etcd key %s: %w", key, err)
	}
	return nil
}

func (s *Store) listJSON(ctx context.Context, prefix string, decode func([]byte) error) error {
	ctx, cancel := s.contextWithTimeout(ctx)
	defer cancel()
	resp, err := s.client.Get(ctx, prefix, clientv3.WithPrefix())
	if err != nil {
		return fmt.Errorf("failed to list etcd prefix %s: %w", prefix, err)
	}
	for _, kv := range resp.Kvs {
		if err := decode(kv.Value); err != nil {
			return fmt.Errorf("failed to decode etcd key %s: %w", string(kv.Key), err)
		}
	}
	return nil
}

func (s *Store) GetTarget(ctx context.Context, name string) (*store.DeploymentTarget, error) {
	var target store.DeploymentTarget
	if err := s.getJSON(ctx, s.targetKey(name), &target); err != nil {
		return nil, err
	}
	return &target, nil
}

func (s *Store) ListTargets(ctx context.Context) ([]store.DeploymentTarget, error) {
	out := make([]store.DeploymentTarget, 0)
	err := s.listJSON(ctx, s.targetPrefix(), func(data []byte) error {
		var target store.DeploymentTarget
		if err := json.Unmarshal(data, &target); err != nil {
			return err
		}
		out = append(out, target)
		return nil
	})
	return out, err
}

func (s *Store) GetCluster(ctx context.Context, name string) (*store.LBCluster, error) {
	var cluster store.LBCluster
	if err := s.getJSON(ctx, s.clusterKey(name), &cluster); err != nil {
		return nil, err
	}
	return &cluster, nil
}

func (s *Store) ListClusters(ctx context.Context) ([]store.LBCluster, error) {
	out := make([]store.LBCluster, 0)
	err := s.listJSON(ctx, s.clusterPrefix(), func(data []byte) error {
		var cluster store.LBCluster
		if err := json.Unmarshal(data, &cluster); err != nil {
			return err
		}
		out = append(out, cluster)
		return nil
	})
	return out, err
}

func (s *Store) GetVIP(ctx context.Context, namespace, name string) (*store.VirtualIP, error) {
	var vip store.VirtualIP
	if err := s.getJSON(ctx, s.vipKey(namespace, name), &vip); err != nil {
		return nil, err
	}
	return &vip, nil
}

func (s *Store) ListVIPs(ctx context.Context) ([]store.VirtualIP, error) {
	out := make([]store.VirtualIP, 0)
	err := s.listJSON(ctx, s.vipPrefix(), func(data []byte) error {
		var vip store.VirtualIP
		if err := json.Unmarshal(data, &vip); err != nil {
			return err
		}
		out = append(out, vip)
		return nil
	})
	return out, err
}

func (s *Store) GetAgent(ctx context.Context, agentUUID string) (*store.AgentRegistration, error) {
	var agent store.AgentRegistration
	if err := s.getJSON(ctx, s.agentKey(agentUUID), &agent); err != nil {
		return nil, err
	}
	return &agent, nil
}

func (s *Store) ListAgents(ctx context.Context) ([]store.AgentRegistration, error) {
	out := make([]store.AgentRegistration, 0)
	err := s.listJSON(ctx, s.agentPrefix(), func(data []byte) error {
		var agent store.AgentRegistration
		if err := json.Unmarshal(data, &agent); err != nil {
			return err
		}
		out = append(out, agent)
		return nil
	})
	return out, err
}

func (s *Store) GetAgentReport(ctx context.Context, agentUUID string) (*store.AgentReport, error) {
	var report store.AgentReport
	if err := s.getJSON(ctx, s.reportKey(agentUUID), &report); err != nil {
		return nil, err
	}
	return &report, nil
}

type mutation struct {
	key     string
	value   []byte
	deleted bool
}

type idempotencyRecord struct {
	Fingerprint string `json:"fingerprint"`
	Revision    int64  `json:"revision"`
	Changed     bool   `json:"changed"`
}

func (s *Store) NextAgentSession(ctx context.Context, agentUUID string) (int64, error) {
	if agentUUID == "" {
		return 0, fmt.Errorf("%w: agent UUID is required", store.ErrInvalidInput)
	}
	for attempt := 0; attempt < commitMaxRetries; attempt++ {
		reqCtx, cancel := s.contextWithTimeout(ctx)
		resp, err := s.client.Get(reqCtx, s.sessionKey(agentUUID))
		if err != nil {
			cancel()
			return 0, fmt.Errorf("failed to read agent session epoch: %w", err)
		}
		current := int64(0)
		modRevision := int64(0)
		exists := len(resp.Kvs) > 0
		if exists {
			modRevision = resp.Kvs[0].ModRevision
			current, err = strconv.ParseInt(string(resp.Kvs[0].Value), 10, 64)
			if err != nil {
				cancel()
				return 0, fmt.Errorf("invalid agent session epoch: %w", err)
			}
		}
		next := current + 1
		var cmp clientv3.Cmp
		if exists {
			cmp = clientv3.Compare(clientv3.ModRevision(s.sessionKey(agentUUID)), "=", modRevision)
		} else {
			cmp = clientv3.Compare(clientv3.Version(s.sessionKey(agentUUID)), "=", 0)
		}
		txn, err := s.client.Txn(reqCtx).If(cmp).Then(clientv3.OpPut(s.sessionKey(agentUUID), strconv.FormatInt(next, 10))).Commit()
		cancel()
		if err != nil {
			return 0, fmt.Errorf("failed to allocate agent session epoch: %w", err)
		}
		if txn.Succeeded {
			return next, nil
		}
	}
	return 0, fmt.Errorf("failed to allocate agent session epoch after %d attempts", commitMaxRetries)
}

func (s *Store) RecordAgentReport(ctx context.Context, report store.AgentReport) (bool, error) {
	if report.AgentUUID == "" {
		return false, fmt.Errorf("%w: agent UUID is required", store.ErrInvalidInput)
	}
	for attempt := 0; attempt < commitMaxRetries; attempt++ {
		reqCtx, cancel := s.contextWithTimeout(ctx)
		key := s.reportKey(report.AgentUUID)
		resp, err := s.client.Get(reqCtx, key)
		if err != nil {
			cancel()
			return false, fmt.Errorf("failed to read agent report: %w", err)
		}
		exists := len(resp.Kvs) > 0
		modRevision := int64(0)
		if exists {
			modRevision = resp.Kvs[0].ModRevision
			var existing store.AgentReport
			if err := json.Unmarshal(resp.Kvs[0].Value, &existing); err != nil {
				cancel()
				return false, fmt.Errorf("failed to decode agent report: %w", err)
			}
			if report.SessionEpoch < existing.SessionEpoch ||
				(report.SessionEpoch == existing.SessionEpoch && report.Revision < existing.Revision) {
				cancel()
				return false, nil
			}
		}
		data, err := json.Marshal(report)
		if err != nil {
			cancel()
			return false, err
		}
		var cmp clientv3.Cmp
		if exists {
			cmp = clientv3.Compare(clientv3.ModRevision(key), "=", modRevision)
		} else {
			cmp = clientv3.Compare(clientv3.Version(key), "=", 0)
		}
		txn, err := s.client.Txn(reqCtx).If(cmp).Then(clientv3.OpPut(key, string(data))).Commit()
		cancel()
		if err != nil {
			return false, fmt.Errorf("failed to store agent report: %w", err)
		}
		if txn.Succeeded {
			return true, nil
		}
	}
	return false, fmt.Errorf("failed to store agent report after %d attempts", commitMaxRetries)
}

func (s *Store) Commit(ctx context.Context, changes store.ChangeSet) (store.CommitResult, error) {
	if err := store.ValidateChangeSet(changes); err != nil {
		return store.CommitResult{}, err
	}
	fingerprint := store.ChangesFingerprint(changes)
	keyHash := ""
	if changes.IdempotencyKey != "" {
		keyHash = store.IdempotencyKeyHash(changes.IdempotencyKey)
	}
	for attempt := 0; attempt < commitMaxRetries; attempt++ {
		result, retry, err := s.commitOnce(ctx, changes, fingerprint, keyHash)
		if err != nil {
			return store.CommitResult{}, err
		}
		if !retry {
			return result, nil
		}
	}
	return store.CommitResult{}, fmt.Errorf("etcd commit conflicted after %d attempts", commitMaxRetries)
}

func (s *Store) commitOnce(ctx context.Context, changes store.ChangeSet, fingerprint, keyHash string) (store.CommitResult, bool, error) {
	ctx, cancel := s.contextWithTimeout(ctx)
	defer cancel()
	revResp, err := s.client.Get(ctx, s.revisionKey())
	if err != nil {
		return store.CommitResult{}, false, fmt.Errorf("failed to read etcd revision: %w", err)
	}
	currentRev := int64(0)
	revModRevision := int64(0)
	revExists := len(revResp.Kvs) > 0
	if revExists {
		revModRevision = revResp.Kvs[0].ModRevision
		currentRev, err = strconv.ParseInt(string(revResp.Kvs[0].Value), 10, 64)
		if err != nil {
			return store.CommitResult{}, false, fmt.Errorf("invalid etcd revision value: %w", err)
		}
	}

	if keyHash != "" {
		resp, err := s.client.Get(ctx, s.idempotencyKey(keyHash))
		if err != nil {
			return store.CommitResult{}, false, fmt.Errorf("failed to read idempotency key: %w", err)
		}
		if len(resp.Kvs) > 0 {
			var record idempotencyRecord
			if err := json.Unmarshal(resp.Kvs[0].Value, &record); err != nil {
				return store.CommitResult{}, false, fmt.Errorf("failed to decode idempotency record: %w", err)
			}
			if record.Fingerprint != fingerprint {
				return store.CommitResult{}, false, fmt.Errorf("%w: idempotency key reused with different changes", store.ErrConflict)
			}
			return store.CommitResult{Revision: record.Revision, Changed: false, Idempotent: true}, false, nil
		}
	}
	if changes.ExpectedRevision != nil && *changes.ExpectedRevision != currentRev {
		return store.CommitResult{}, false, fmt.Errorf("%w: expected revision %d, current %d", store.ErrConflict, *changes.ExpectedRevision, currentRev)
	}

	put := func(key string, value any, mutations *[]mutation) (bool, error) {
		data, err := json.Marshal(value)
		if err != nil {
			return false, err
		}
		existing, err := s.client.Get(ctx, key)
		if err != nil {
			return false, fmt.Errorf("failed to read existing etcd key %s: %w", key, err)
		}
		if len(existing.Kvs) > 0 && string(existing.Kvs[0].Value) == string(data) {
			return false, nil
		}
		*mutations = append(*mutations, mutation{key: key, value: data})
		return true, nil
	}
	del := func(key string, mutations *[]mutation) (bool, error) {
		existing, err := s.client.Get(ctx, key)
		if err != nil {
			return false, fmt.Errorf("failed to read existing etcd key %s: %w", key, err)
		}
		if len(existing.Kvs) == 0 {
			return false, nil
		}
		*mutations = append(*mutations, mutation{key: key, deleted: true})
		return true, nil
	}

	mutations := make([]mutation, 0)
	appliedConfig := store.ChangeSet{ForceSnapshot: changes.ForceSnapshot}
	configChanged := changes.ForceSnapshot
	for _, target := range changes.TargetsPut {
		changed, err := put(s.targetKey(target.Name), target, &mutations)
		if err != nil {
			return store.CommitResult{}, false, err
		}
		if changed {
			configChanged = true
			appliedConfig.TargetsPut = append(appliedConfig.TargetsPut, target)
		}
	}
	for _, name := range changes.TargetsDelete {
		changed, err := del(s.targetKey(name), &mutations)
		if err != nil {
			return store.CommitResult{}, false, err
		}
		if changed {
			configChanged = true
			appliedConfig.TargetsDelete = append(appliedConfig.TargetsDelete, name)
		}
	}
	for _, cluster := range changes.ClustersPut {
		changed, err := put(s.clusterKey(cluster.Name), cluster, &mutations)
		if err != nil {
			return store.CommitResult{}, false, err
		}
		if changed {
			configChanged = true
			appliedConfig.ClustersPut = append(appliedConfig.ClustersPut, cluster)
		}
	}
	for _, name := range changes.ClustersDelete {
		changed, err := del(s.clusterKey(name), &mutations)
		if err != nil {
			return store.CommitResult{}, false, err
		}
		if changed {
			configChanged = true
			appliedConfig.ClustersDelete = append(appliedConfig.ClustersDelete, name)
		}
	}
	for _, vip := range changes.VIPsPut {
		changed, err := put(s.vipKey(vip.Namespace, vip.Name), vip, &mutations)
		if err != nil {
			return store.CommitResult{}, false, err
		}
		if changed {
			configChanged = true
			appliedConfig.VIPsPut = append(appliedConfig.VIPsPut, vip)
		}
	}
	for _, key := range changes.VIPsDelete {
		existingResp, err := s.client.Get(ctx, s.vipKey(key.Namespace, key.Name))
		if err != nil {
			return store.CommitResult{}, false, fmt.Errorf("failed to read VIP before delete: %w", err)
		}
		changed, err := del(s.vipKey(key.Namespace, key.Name), &mutations)
		if err != nil {
			return store.CommitResult{}, false, err
		}
		if changed {
			configChanged = true
			deletedKey := key
			if len(existingResp.Kvs) > 0 {
				var existing store.VirtualIP
				if err := json.Unmarshal(existingResp.Kvs[0].Value, &existing); err == nil {
					deletedKey.ClusterRef = existing.ClusterRef
				}
			}
			appliedConfig.VIPsDelete = append(appliedConfig.VIPsDelete, deletedKey)
		}
	}
	for _, agent := range changes.AgentsPut {
		if _, err := put(s.agentKey(agent.AgentUUID), agent, &mutations); err != nil {
			return store.CommitResult{}, false, err
		}
	}
	for _, agentUUID := range changes.AgentsDelete {
		if _, err := del(s.agentKey(agentUUID), &mutations); err != nil {
			return store.CommitResult{}, false, err
		}
	}
	for _, report := range changes.ReportsPut {
		if _, err := put(s.reportKey(report.AgentUUID), report, &mutations); err != nil {
			return store.CommitResult{}, false, err
		}
	}

	changed := len(mutations) > 0 || configChanged
	newRev := currentRev
	if configChanged {
		newRev = currentRev + 1
		if changes.MinimumRevision > newRev {
			newRev = changes.MinimumRevision
		}
		record := store.ChangeRecord{Revision: newRev, Changes: appliedConfig, CreatedAt: time.Now().UTC()}
		data, err := json.Marshal(record)
		if err != nil {
			return store.CommitResult{}, false, err
		}
		mutations = append(mutations, mutation{key: s.changeKey(newRev), value: data})
	}
	if keyHash != "" {
		data, err := json.Marshal(idempotencyRecord{Fingerprint: fingerprint, Revision: newRev, Changed: changed})
		if err != nil {
			return store.CommitResult{}, false, err
		}
		mutations = append(mutations, mutation{key: s.idempotencyKey(keyHash), value: data})
	}

	if len(mutations) == 0 {
		return store.CommitResult{Revision: currentRev, Changed: false}, false, nil
	}
	ops := make([]clientv3.Op, 0, len(mutations)+1)
	if configChanged {
		ops = append(ops, clientv3.OpPut(s.revisionKey(), strconv.FormatInt(newRev, 10)))
	}
	for _, m := range mutations {
		if m.deleted {
			ops = append(ops, clientv3.OpDelete(m.key))
		} else {
			ops = append(ops, clientv3.OpPut(m.key, string(m.value)))
		}
	}
	cmps := make([]clientv3.Cmp, 0, 2)
	if revExists {
		cmps = append(cmps, clientv3.Compare(clientv3.ModRevision(s.revisionKey()), "=", revModRevision))
	} else {
		cmps = append(cmps, clientv3.Compare(clientv3.Version(s.revisionKey()), "=", 0))
	}
	if keyHash != "" {
		cmps = append(cmps, clientv3.Compare(clientv3.Version(s.idempotencyKey(keyHash)), "=", 0))
	}
	txnResp, err := s.client.Txn(ctx).If(cmps...).Then(ops...).Commit()
	if err != nil {
		return store.CommitResult{}, false, fmt.Errorf("failed to commit etcd transaction: %w", err)
	}
	if !txnResp.Succeeded {
		return store.CommitResult{}, true, nil
	}
	return store.CommitResult{Revision: newRev, Changed: changed}, false, nil
}

func (s *Store) ListChanges(ctx context.Context, afterRevision int64, limit int) ([]store.ChangeRecord, error) {
	if afterRevision < 0 {
		return nil, fmt.Errorf("%w: afterRevision must be non-negative", store.ErrInvalidInput)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	ctx, cancel := s.contextWithTimeout(ctx)
	defer cancel()
	revResp, err := s.client.Get(ctx, s.revisionKey())
	if err != nil {
		return nil, fmt.Errorf("failed to read etcd revision: %w", err)
	}
	currentRev := int64(0)
	if len(revResp.Kvs) > 0 {
		currentRev, err = strconv.ParseInt(string(revResp.Kvs[0].Value), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid etcd revision value: %w", err)
		}
	}
	if afterRevision > currentRev {
		return nil, fmt.Errorf("%w: afterRevision %d is ahead of current revision %d", store.ErrInvalidInput, afterRevision, currentRev)
	}
	if afterRevision == currentRev {
		return []store.ChangeRecord{}, nil
	}
	startKey := s.changeKey(afterRevision + 1)
	endKey := s.keyPrefix + "/changes0"
	resp, err := s.client.Get(ctx, startKey, clientv3.WithRange(endKey), clientv3.WithLimit(int64(limit)))
	if err != nil {
		return nil, fmt.Errorf("failed to list etcd change history: %w", err)
	}
	if len(resp.Kvs) == 0 {
		return nil, fmt.Errorf("%w: no history after revision %d", store.ErrHistoryLost, afterRevision)
	}
	out := make([]store.ChangeRecord, 0, len(resp.Kvs))
	expected := afterRevision + 1
	for _, kv := range resp.Kvs {
		var record store.ChangeRecord
		if err := json.Unmarshal(kv.Value, &record); err != nil {
			return nil, fmt.Errorf("failed to decode etcd change record: %w", err)
		}
		if record.Revision != expected {
			return nil, fmt.Errorf("%w: expected revision %d, found %d", store.ErrHistoryLost, expected, record.Revision)
		}
		out = append(out, record)
		expected++
	}
	if len(out) < limit && out[len(out)-1].Revision < currentRev {
		return nil, fmt.Errorf("%w: history ends at revision %d before current %d", store.ErrHistoryLost, out[len(out)-1].Revision, currentRev)
	}
	return out, nil
}

func (s *Store) PruneChanges(ctx context.Context, upToRevision int64) error {
	if upToRevision < 0 {
		return fmt.Errorf("%w: upToRevision must be non-negative", store.ErrInvalidInput)
	}
	ctx, cancel := s.contextWithTimeout(ctx)
	defer cancel()
	endKey := s.changeKey(upToRevision + 1)
	if _, err := s.client.Delete(ctx, s.changePrefix(), clientv3.WithRange(endKey)); err != nil {
		return fmt.Errorf("failed to prune etcd change history: %w", err)
	}
	return nil
}

func (s *Store) Watch(ctx context.Context) (<-chan store.ChangeEvent, error) {
	out := make(chan store.ChangeEvent, 16)
	watchCh := s.client.Watch(ctx, s.revisionKey())
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case resp, ok := <-watchCh:
				if !ok {
					return
				}
				if resp.Err() != nil {
					select {
					case out <- store.ChangeEvent{Err: resp.Err()}:
					case <-ctx.Done():
					}
					return
				}
				for _, event := range resp.Events {
					if event.Kv == nil {
						continue
					}
					rev, err := strconv.ParseInt(string(event.Kv.Value), 10, 64)
					if err != nil {
						continue
					}
					select {
					case out <- store.ChangeEvent{Revision: rev}:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	return out, nil
}
