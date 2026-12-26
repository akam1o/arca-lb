// Package status updates Kubernetes VirtualIP status from agent observations.
package status

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// DefaultAgentStatusTTL is how long a per-agent observation remains valid
	// without a refresh from the reporting agent.
	DefaultAgentStatusTTL = 2 * time.Minute

	// MaxAgentStatusTTL caps agent-reported freshness so stale observations
	// cannot keep aggregate health green for an unbounded amount of time.
	MaxAgentStatusTTL = time.Hour

	// DefaultExpiredAgentStatusRetention is how long expired per-agent
	// observations are retained for diagnostics before being pruned.
	DefaultExpiredAgentStatusRetention = 7 * 24 * time.Hour

	// ConditionHealthCheckReady reports whether the agent accepted the current
	// health check configuration.
	ConditionHealthCheckReady = "HealthCheckReady"

	// ConditionServing reports whether this VirtualIP address:port/protocol has
	// at least one backend that can currently receive traffic on this node.
	ConditionServing = "Serving"

	// ConditionRouteAdvertised reports whether the shared VIP address route is
	// currently advertised by this node.
	ConditionRouteAdvertised = "RouteAdvertised"

	// ConditionDataPlaneReady reports whether the desired VIP generation is
	// applied to the local data plane.
	ConditionDataPlaneReady = "DataPlaneReady"

	// ConditionConfigInSync reports whether fresh agent observations exist for
	// the current VirtualIP generation.
	ConditionConfigInSync = "ConfigInSync"

	reasonAgentStatusExpired = "AgentStatusExpired"
)

// Config configures Kubernetes API access for status updates.
type Config struct {
	// Kubeconfig path. Empty uses in-cluster config.
	Kubeconfig string

	// AgentID identifies this agent in per-agent status, typically the node name.
	AgentID string

	// AgentStatusTTL controls when observations from other agents stop
	// contributing to the aggregate status. Zero uses DefaultAgentStatusTTL.
	AgentStatusTTL time.Duration
	// QPS and Burst configure the client-side rate limit. Zero uses client-go defaults.
	QPS   float32
	Burst int
}

// Updater writes agent-observed backend health to VirtualIP status.
type Updater struct {
	client         client.Client
	recorder       record.EventRecorder
	agentID        string
	agentStatusTTL time.Duration
	logger         *slog.Logger
	now            func() time.Time
}

// NewUpdater creates a Kubernetes-backed status updater.
func NewUpdater(cfg Config, logger *slog.Logger) (*Updater, error) {
	restCfg, err := buildRESTConfig(cfg.Kubeconfig, cfg.QPS, cfg.Burst)
	if err != nil {
		return nil, fmt.Errorf("failed to build REST config: %w", err)
	}

	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("failed to add VirtualIP scheme: %w", err)
	}

	k8sClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("failed to create status client: %w", err)
	}

	var recorder record.EventRecorder
	if kubeClient, err := kubernetes.NewForConfig(restCfg); err == nil {
		broadcaster := record.NewBroadcaster()
		broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kubeClient.CoreV1().Events("")})
		recorder = broadcaster.NewRecorder(scheme, corev1.EventSource{Component: "arca-lb-agent"})
	}

	if logger == nil {
		logger = slog.Default()
	}

	return &Updater{
		client:         k8sClient,
		recorder:       recorder,
		agentID:        normalizeAgentID(cfg.AgentID),
		agentStatusTTL: normalizeAgentStatusTTL(cfg.AgentStatusTTL),
		logger:         logger.With("component", "status-updater"),
		now:            time.Now,
	}, nil
}

// UpdateVIPStatus updates backend health fields in the VirtualIP status
// subresource and optionally records additional agent-owned conditions.
func (u *Updater) UpdateVIPStatus(ctx context.Context, vip *v1alpha1.VirtualIP, healthyBackends []v1alpha1.BackendSpec, conditions ...metav1.Condition) error {
	if u == nil || u.client == nil || vip == nil {
		return nil
	}

	key := types.NamespacedName{Namespace: vip.Namespace, Name: vip.Name}
	healthySet := make(map[string]struct{}, len(healthyBackends))
	for _, be := range healthyBackends {
		healthySet[be.Address] = struct{}{}
	}
	healthyCount := countConfiguredHealthyBackends(vip.Spec.Backends, healthySet)

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current v1alpha1.VirtualIP
		if err := u.client.Get(ctx, key, &current); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		if current.UID != vip.UID || current.Generation != vip.Generation || !current.DeletionTimestamp.IsZero() {
			u.logger.Debug("skipping stale VirtualIP status update",
				"namespace", vip.Namespace,
				"name", vip.Name,
				"observed_generation", vip.Generation,
				"current_generation", current.Generation)
			return nil
		}

		agentID := normalizeAgentID(u.agentID)
		statusTTL := u.effectiveAgentStatusTTL()
		nowTime := u.currentTime()
		now := metav1.NewTime(nowTime)
		existing := findAgentStatus(current.Status.AgentStatuses, agentID)
		var preservedConditions []metav1.Condition
		if existing != nil && existing.ObservedGeneration == vip.Generation {
			preservedConditions = append([]metav1.Condition(nil), existing.Conditions...)
		}
		agentStatus := v1alpha1.AgentStatus{
			AgentID:            agentID,
			ObservedGeneration: vip.Generation,
			TotalBackends:      len(vip.Spec.Backends),
			HealthyBackends:    healthyCount,
			Backends:           buildBackendStatuses(vip.Spec.Backends, healthySet),
			HealthyBackendBitmap: buildHealthyBackendBitmap(
				vip.Spec.Backends, healthySet,
			),
			Conditions:     preservedConditions,
			LastUpdateTime: &now,
			TTLSeconds:     durationSeconds(statusTTL),
		}
		for _, condition := range conditions {
			condition.ObservedGeneration = vip.Generation
			meta.SetStatusCondition(&agentStatus.Conditions, condition)
		}

		if existing != nil && agentStatusEquivalent(existing, &agentStatus) &&
			agentStatusFresh(existing, nowTime, statusRefreshInterval(statusTTL)) {
			return nil
		}

		oldConditions := append([]metav1.Condition(nil), current.Status.Conditions...)
		current.Status.AgentStatuses = upsertAgentStatus(
			current.Status.AgentStatuses, agentStatus, vip.Generation,
		)
		RefreshAggregateStatus(&current, vip.Generation, nowTime, statusTTL)
		current.Status = SanitizeVirtualIPStatus(current.Status)

		if err := u.client.Status().Update(ctx, &current); err != nil {
			return err
		}
		u.emitConditionEvents(&current, oldConditions, current.Status.Conditions)
		return nil
	})
}

// UpdateHealthCheckCondition records whether the agent accepted the health check config.
func (u *Updater) UpdateHealthCheckCondition(ctx context.Context, vip *v1alpha1.VirtualIP, condition metav1.Condition) error {
	if u == nil || u.client == nil || vip == nil {
		return nil
	}

	key := types.NamespacedName{Namespace: vip.Namespace, Name: vip.Name}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current v1alpha1.VirtualIP
		if err := u.client.Get(ctx, key, &current); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		if current.UID != vip.UID || current.Generation != vip.Generation || !current.DeletionTimestamp.IsZero() {
			u.logger.Debug("skipping stale VirtualIP health check condition update",
				"namespace", vip.Namespace,
				"name", vip.Name,
				"observed_generation", vip.Generation,
				"current_generation", current.Generation)
			return nil
		}

		condition.Type = ConditionHealthCheckReady
		condition.ObservedGeneration = vip.Generation
		if existing := meta.FindStatusCondition(current.Status.Conditions, ConditionHealthCheckReady); existing != nil &&
			existing.Status == condition.Status &&
			existing.Reason == condition.Reason &&
			existing.Message == condition.Message &&
			existing.ObservedGeneration == condition.ObservedGeneration {
			return nil
		}
		oldConditions := append([]metav1.Condition(nil), current.Status.Conditions...)
		meta.SetStatusCondition(&current.Status.Conditions, condition)
		if condition.Status == metav1.ConditionFalse {
			RefreshAggregateStatus(&current, vip.Generation, time.Now(), u.effectiveAgentStatusTTL())
		} else {
			current.Status.AgentStatuses = SanitizeAgentStatuses(current.Status.AgentStatuses)
		}
		current.Status = SanitizeVirtualIPStatus(current.Status)

		if err := u.client.Status().Update(ctx, &current); err != nil {
			return err
		}
		u.emitConditionEvents(&current, oldConditions, current.Status.Conditions)
		return nil
	})
}

func (u *Updater) currentTime() time.Time {
	if u != nil && u.now != nil {
		return u.now()
	}
	return time.Now()
}

func statusRefreshInterval(ttl time.Duration) time.Duration {
	ttl = normalizeAgentStatusTTL(ttl)
	interval := ttl / 2
	if interval < time.Second {
		interval = time.Second
	}
	return interval
}

func findAgentStatus(statuses []v1alpha1.AgentStatus, agentID string) *v1alpha1.AgentStatus {
	for i := range statuses {
		if statuses[i].AgentID == agentID {
			return &statuses[i]
		}
	}
	return nil
}

func agentStatusEquivalent(existing, desired *v1alpha1.AgentStatus) bool {
	if existing == nil || desired == nil {
		return false
	}
	if existing.AgentID != desired.AgentID ||
		existing.ObservedGeneration != desired.ObservedGeneration ||
		existing.TotalBackends != desired.TotalBackends ||
		existing.HealthyBackends != desired.HealthyBackends ||
		existing.HealthyBackendBitmap != desired.HealthyBackendBitmap ||
		existing.TTLSeconds != desired.TTLSeconds {
		return false
	}
	if !equality.Semantic.DeepEqual(existing.Backends, desired.Backends) {
		return false
	}
	return conditionsEquivalent(existing.Conditions, desired.Conditions)
}

func conditionsEquivalent(left, right []metav1.Condition) bool {
	if len(left) != len(right) {
		return false
	}
	byType := make(map[string]metav1.Condition, len(left))
	for _, condition := range left {
		byType[condition.Type] = condition
	}
	for _, condition := range right {
		prev, ok := byType[condition.Type]
		if !ok {
			return false
		}
		if prev.Status != condition.Status ||
			prev.Reason != condition.Reason ||
			prev.Message != condition.Message ||
			prev.ObservedGeneration != condition.ObservedGeneration {
			return false
		}
	}
	return true
}

func agentStatusFresh(existing *v1alpha1.AgentStatus, now time.Time, refreshInterval time.Duration) bool {
	if existing == nil || existing.LastUpdateTime == nil {
		return false
	}
	return now.Sub(existing.LastUpdateTime.Time) < refreshInterval
}

func (u *Updater) emitConditionEvents(vip *v1alpha1.VirtualIP, oldConditions, newConditions []metav1.Condition) {
	if u == nil || u.recorder == nil || vip == nil {
		return
	}
	oldByType := make(map[string]metav1.Condition, len(oldConditions))
	for _, condition := range oldConditions {
		oldByType[condition.Type] = condition
	}
	for _, next := range newConditions {
		prev, existed := oldByType[next.Type]
		if existed && prev.Status == next.Status && prev.Reason == next.Reason && prev.Message == next.Message {
			continue
		}
		eventType := corev1.EventTypeNormal
		if next.Status != metav1.ConditionTrue {
			eventType = corev1.EventTypeWarning
		}
		reason := next.Type + "Changed"
		message := fmt.Sprintf("Agent %s: %s=%s (%s): %s", normalizeAgentID(u.agentID), next.Type, next.Status, next.Reason, next.Message)
		u.recorder.Event(vip, eventType, reason, message)
	}
}

func countConfiguredHealthyBackends(backends []v1alpha1.BackendSpec, healthySet map[string]struct{}) int {
	count := 0
	seen := make(map[string]struct{}, len(backends))
	for _, backend := range backends {
		if _, alreadySeen := seen[backend.Address]; alreadySeen {
			continue
		}
		seen[backend.Address] = struct{}{}
		if _, healthy := healthySet[backend.Address]; healthy {
			count++
		}
	}
	return count
}

func buildBackendStatuses(backends []v1alpha1.BackendSpec, healthySet map[string]struct{}) []v1alpha1.BackendStatus {
	limit := len(backends)
	if limit > v1alpha1.MaxVirtualIPStatusBackends {
		limit = v1alpha1.MaxVirtualIPStatusBackends
	}
	statuses := make([]v1alpha1.BackendStatus, 0, limit)
	for _, be := range backends {
		if len(statuses) == limit {
			break
		}
		_, healthy := healthySet[be.Address]
		message := "unhealthy"
		if healthy {
			message = "healthy"
		}
		statuses = append(statuses, v1alpha1.BackendStatus{
			Address: be.Address,
			Healthy: healthy,
			Message: message,
		})
	}
	return statuses
}

func buildHealthyBackendBitmap(backends []v1alpha1.BackendSpec, healthySet map[string]struct{}) string {
	if len(backends) == 0 || len(healthySet) == 0 {
		return ""
	}

	bitmap := make([]byte, (len(backends)+7)/8)
	for i, be := range backends {
		if _, healthy := healthySet[be.Address]; healthy {
			bitmap[i/8] |= 1 << uint(i%8)
		}
	}
	for len(bitmap) > 0 && bitmap[len(bitmap)-1] == 0 {
		bitmap = bitmap[:len(bitmap)-1]
	}
	if len(bitmap) == 0 {
		return ""
	}
	return hex.EncodeToString(bitmap)
}

func normalizeAgentID(agentID string) string {
	if agentID != "" {
		return agentID
	}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		return hostname
	}
	return "unknown"
}

func normalizeAgentStatusTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultAgentStatusTTL
	}
	if ttl > MaxAgentStatusTTL {
		return MaxAgentStatusTTL
	}
	return ttl
}

func durationSeconds(ttl time.Duration) int64 {
	ttl = normalizeAgentStatusTTL(ttl)
	if ttl%time.Second == 0 {
		return int64(ttl / time.Second)
	}
	return int64(ttl/time.Second) + 1
}

func sanitizeAgentStatusTTLSeconds(ttlSeconds int64) int64 {
	if ttlSeconds <= 0 {
		return 0
	}
	if ttlSeconds > int64(MaxAgentStatusTTL/time.Second) {
		return int64(MaxAgentStatusTTL / time.Second)
	}
	return ttlSeconds
}

// SanitizeVirtualIPStatus clamps retained status details so existing status
// values remain accepted by the CRD schema on future status updates.
func SanitizeVirtualIPStatus(status v1alpha1.VirtualIPStatus) v1alpha1.VirtualIPStatus {
	status.Backends = SanitizeBackendStatuses(status.Backends)
	status.AgentStatuses = SanitizeAgentStatuses(status.AgentStatuses)
	return status
}

// SanitizeBackendStatuses caps per-backend status details to the CRD schema
// limit while preserving the existing order.
func SanitizeBackendStatuses(statuses []v1alpha1.BackendStatus) []v1alpha1.BackendStatus {
	if len(statuses) <= v1alpha1.MaxVirtualIPStatusBackends {
		return statuses
	}
	return statuses[:v1alpha1.MaxVirtualIPStatusBackends]
}

// SanitizeAgentStatuses clamps retained per-agent observations so existing
// status values remain accepted by the CRD schema on future status updates.
func SanitizeAgentStatuses(statuses []v1alpha1.AgentStatus) []v1alpha1.AgentStatus {
	var out []v1alpha1.AgentStatus
	for i, status := range statuses {
		nextTTL := sanitizeAgentStatusTTLSeconds(status.TTLSeconds)
		nextBackends := SanitizeBackendStatuses(status.Backends)
		if nextTTL == status.TTLSeconds && len(nextBackends) == len(status.Backends) {
			if out != nil {
				out = append(out, status)
			}
			continue
		}
		if out == nil {
			out = make([]v1alpha1.AgentStatus, 0, len(statuses))
			out = append(out, statuses[:i]...)
		}
		status.TTLSeconds = nextTTL
		status.Backends = nextBackends
		out = append(out, status)
	}
	if out == nil {
		out = statuses
	}
	return capAgentStatuses(out)
}

func capAgentStatuses(statuses []v1alpha1.AgentStatus) []v1alpha1.AgentStatus {
	if len(statuses) <= v1alpha1.MaxVirtualIPStatusAgentStatuses {
		return statuses
	}

	out := append([]v1alpha1.AgentStatus(nil), statuses...)
	sort.SliceStable(out, func(i, j int) bool {
		left := agentStatusUpdateTime(out[i])
		right := agentStatusUpdateTime(out[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		return out[i].AgentID < out[j].AgentID
	})
	return out[:v1alpha1.MaxVirtualIPStatusAgentStatuses]
}

func agentStatusUpdateTime(status v1alpha1.AgentStatus) time.Time {
	if status.LastUpdateTime == nil {
		return time.Time{}
	}
	return status.LastUpdateTime.Time
}

func (u *Updater) effectiveAgentStatusTTL() time.Duration {
	if u == nil {
		return DefaultAgentStatusTTL
	}
	return normalizeAgentStatusTTL(u.agentStatusTTL)
}

func upsertAgentStatus(statuses []v1alpha1.AgentStatus, next v1alpha1.AgentStatus, generation int64) []v1alpha1.AgentStatus {
	out := make([]v1alpha1.AgentStatus, 0, len(statuses)+1)
	replaced := false
	for _, status := range statuses {
		if status.AgentID == next.AgentID {
			out = append(out, next)
			replaced = true
			continue
		}
		if status.ObservedGeneration == generation {
			out = append(out, status)
		}
	}
	if !replaced {
		out = append(out, next)
	}
	return out
}

// RefreshAggregateStatus prunes old per-agent observations and rebuilds the
// aggregate status fields for the requested generation.
func RefreshAggregateStatus(vip *v1alpha1.VirtualIP, generation int64, now time.Time, ttl time.Duration) {
	RefreshAggregateStatusForNodes(vip, generation, now, ttl, nil)
}

// RefreshAggregateStatusForNodes is RefreshAggregateStatus restricted to the
// supplied set of Agent IDs (normally the member nodes of the VIP's LBCluster).
// A nil set keeps observations from every Agent for backwards compatibility.
func RefreshAggregateStatusForNodes(vip *v1alpha1.VirtualIP, generation int64, now time.Time, ttl time.Duration, allowedNodes map[string]struct{}) {
	if vip == nil {
		return
	}
	statuses := filterAgentStatuses(vip.Status.AgentStatuses, allowedNodes)
	freshStatuses, expiredStatuses := splitAgentStatuses(statuses, generation, now, ttl)
	vip.Status.AgentStatuses = SanitizeAgentStatuses(append(append([]v1alpha1.AgentStatus{}, freshStatuses...), expiredStatuses...))
	applyAggregateStatus(vip, generation, freshStatuses, expiredStatuses)
}

func filterAgentStatuses(statuses []v1alpha1.AgentStatus, allowedNodes map[string]struct{}) []v1alpha1.AgentStatus {
	if allowedNodes == nil {
		return statuses
	}
	out := make([]v1alpha1.AgentStatus, 0, len(statuses))
	for _, status := range statuses {
		if _, ok := allowedNodes[status.AgentID]; ok {
			out = append(out, status)
		}
	}
	return out
}

func splitAgentStatuses(statuses []v1alpha1.AgentStatus, generation int64, now time.Time, ttl time.Duration) ([]v1alpha1.AgentStatus, []v1alpha1.AgentStatus) {
	ttl = normalizeAgentStatusTTL(ttl)
	if now.IsZero() {
		now = time.Now()
	}

	fresh := make([]v1alpha1.AgentStatus, 0, len(statuses))
	expired := make([]v1alpha1.AgentStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.ObservedGeneration != generation {
			continue
		}
		if agentStatusExpired(status, now, agentStatusTTL(status, ttl)) {
			if agentStatusExpired(status, now, DefaultExpiredAgentStatusRetention) {
				continue
			}
			expired = append(expired, status)
			continue
		}
		fresh = append(fresh, status)
	}
	return fresh, expired
}

func agentStatusExpired(status v1alpha1.AgentStatus, now time.Time, ttl time.Duration) bool {
	if status.LastUpdateTime == nil {
		return true
	}
	return now.Sub(status.LastUpdateTime.Time) > ttl
}

func agentStatusTTL(status v1alpha1.AgentStatus, fallback time.Duration) time.Duration {
	if status.TTLSeconds > 0 {
		if status.TTLSeconds > int64(MaxAgentStatusTTL/time.Second) {
			return MaxAgentStatusTTL
		}
		return normalizeAgentStatusTTL(time.Duration(status.TTLSeconds) * time.Second)
	}
	return normalizeAgentStatusTTL(fallback)
}

func applyAggregateStatus(vip *v1alpha1.VirtualIP, generation int64, freshStatuses []v1alpha1.AgentStatus, expiredStatuses []v1alpha1.AgentStatus) {
	healthySet, healthyCount := aggregateHealthyBackends(vip.Spec.Backends, freshStatuses)

	vip.Status.ObservedGeneration = generation
	vip.Status.TotalBackends = len(vip.Spec.Backends)
	vip.Status.HealthyBackends = healthyCount
	vip.Status.Backends = buildBackendStatuses(vip.Spec.Backends, healthySet)

	conditions := preserveNonAgentConditions(vip.Status.Conditions)
	meta.SetStatusCondition(&conditions, aggregateServingCondition(vip, freshStatuses, expiredStatuses))
	meta.SetStatusCondition(&conditions, aggregateRouteAdvertisedCondition(vip, freshStatuses, expiredStatuses))
	if dataPlane, ok := aggregateDataPlaneReadyCondition(vip, freshStatuses, expiredStatuses); ok {
		meta.SetStatusCondition(&conditions, dataPlane)
	}
	meta.SetStatusCondition(&conditions, aggregateConfigInSyncCondition(vip, freshStatuses, expiredStatuses))
	vip.Status.Conditions = conditions
}

func aggregateHealthyBackends(backends []v1alpha1.BackendSpec, statuses []v1alpha1.AgentStatus) (map[string]struct{}, int) {
	healthySet := make(map[string]struct{})
	reportedCount := 0
	for _, status := range statuses {
		if addHealthyBackendsFromBitmap(healthySet, backends, status.HealthyBackendBitmap) {
			continue
		}
		for _, backend := range status.Backends {
			if backend.Healthy {
				healthySet[backend.Address] = struct{}{}
			}
		}
		if status.TotalBackends == len(backends) && status.HealthyBackends >= len(backends) {
			for _, backend := range backends {
				healthySet[backend.Address] = struct{}{}
			}
		}
		if count := clampHealthyBackendCount(status.HealthyBackends, len(backends)); count > reportedCount {
			reportedCount = count
		}
	}
	if len(healthySet) > reportedCount {
		reportedCount = len(healthySet)
	}
	return healthySet, reportedCount
}

func addHealthyBackendsFromBitmap(healthySet map[string]struct{}, backends []v1alpha1.BackendSpec, bitmap string) bool {
	if bitmap == "" {
		return false
	}
	decoded, err := hex.DecodeString(bitmap)
	if err != nil {
		return false
	}
	for i, backend := range backends {
		byteIndex := i / 8
		if byteIndex >= len(decoded) {
			break
		}
		if decoded[byteIndex]&(1<<uint(i%8)) != 0 {
			healthySet[backend.Address] = struct{}{}
		}
	}
	return true
}

func clampHealthyBackendCount(count, total int) int {
	if count < 0 {
		return 0
	}
	if count > total {
		return total
	}
	return count
}

func preserveNonAgentConditions(conditions []metav1.Condition) []metav1.Condition {
	out := make([]metav1.Condition, 0, len(conditions))
	for _, condition := range conditions {
		switch condition.Type {
		case ConditionServing, ConditionRouteAdvertised, ConditionDataPlaneReady, ConditionConfigInSync:
			continue
		default:
			out = append(out, condition)
		}
	}
	return out
}

func aggregateServingCondition(vip *v1alpha1.VirtualIP, statuses []v1alpha1.AgentStatus, expiredStatuses []v1alpha1.AgentStatus) metav1.Condition {
	condition := metav1.Condition{
		Type:               ConditionServing,
		ObservedGeneration: vip.Generation,
	}
	if len(statuses) == 0 {
		if len(expiredStatuses) > 0 {
			condition.Status = metav1.ConditionUnknown
			condition.Reason = reasonAgentStatusExpired
			condition.Message = "Only expired agent observations are available; serving state is unknown"
			return condition
		}
		condition.Status = metav1.ConditionUnknown
		condition.Reason = "NoAgentStatus"
		condition.Message = "No agent has reported serving state for this generation"
		return condition
	}

	var unknown *metav1.Condition
	for _, status := range statuses {
		serving := meta.FindStatusCondition(status.Conditions, ConditionServing)
		if serving == nil {
			if unknown == nil {
				unknown = &metav1.Condition{
					Status:  metav1.ConditionUnknown,
					Reason:  "MissingAgentCondition",
					Message: fmt.Sprintf("Agent %s has not reported serving state", status.AgentID),
				}
			}
			continue
		}
		if serving.Status == metav1.ConditionTrue {
			condition.Status = metav1.ConditionTrue
			condition.Reason = "AgentServing"
			condition.Message = fmt.Sprintf("At least one agent is serving %s:%d/%s", vip.Spec.Address, vip.Spec.Port, vip.Spec.Protocol)
			return condition
		}
		if serving.Status == metav1.ConditionUnknown && unknown == nil {
			copy := *serving
			unknown = &copy
		}
	}
	if unknown != nil {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = unknown.Reason
		condition.Message = unknown.Message
		return condition
	}
	if len(expiredStatuses) > 0 {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = reasonAgentStatusExpired
		condition.Message = "Some agent observations have expired; serving state is unknown"
		return condition
	}

	condition.Status = metav1.ConditionFalse
	if len(vip.Spec.Backends) == 0 {
		condition.Reason = "NoBackends"
		condition.Message = fmt.Sprintf("No backends configured for %s:%d/%s",
			vip.Spec.Address, vip.Spec.Port, vip.Spec.Protocol)
		return condition
	}
	condition.Reason = "NoAgentServing"
	condition.Message = fmt.Sprintf("No agent is serving %s:%d/%s", vip.Spec.Address, vip.Spec.Port, vip.Spec.Protocol)
	return condition
}

func aggregateDataPlaneReadyCondition(vip *v1alpha1.VirtualIP, statuses []v1alpha1.AgentStatus, expiredStatuses []v1alpha1.AgentStatus) (metav1.Condition, bool) {
	condition := metav1.Condition{
		Type:               ConditionDataPlaneReady,
		ObservedGeneration: vip.Generation,
	}

	hasFreshDataPlaneCondition := false
	var missing *metav1.Condition
	for _, status := range statuses {
		dataPlane := meta.FindStatusCondition(status.Conditions, ConditionDataPlaneReady)
		if dataPlane == nil {
			if missing == nil {
				missing = &metav1.Condition{
					Status:  metav1.ConditionUnknown,
					Reason:  "MissingAgentCondition",
					Message: fmt.Sprintf("Agent %s has not reported data plane apply state", status.AgentID),
				}
			}
			continue
		}
		hasFreshDataPlaneCondition = true
		if dataPlane.Status != metav1.ConditionTrue {
			condition.Status = dataPlane.Status
			condition.Reason = dataPlane.Reason
			condition.Message = dataPlane.Message
			return condition, true
		}
	}

	if missing != nil {
		condition.Status = missing.Status
		condition.Reason = missing.Reason
		condition.Message = missing.Message
		return condition, true
	}

	if hasFreshDataPlaneCondition {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "Applied"
		condition.Message = "Desired VIP is applied to the data plane by all reporting agents"
		return condition, true
	}

	if len(statuses) == 0 {
		for _, status := range expiredStatuses {
			if dataPlane := meta.FindStatusCondition(status.Conditions, ConditionDataPlaneReady); dataPlane != nil {
				condition.Status = metav1.ConditionUnknown
				condition.Reason = reasonAgentStatusExpired
				condition.Message = "Only expired agent observations are available; data plane apply state is unknown"
				return condition, true
			}
		}
	}

	return metav1.Condition{}, false
}

func aggregateRouteAdvertisedCondition(vip *v1alpha1.VirtualIP, statuses []v1alpha1.AgentStatus, expiredStatuses []v1alpha1.AgentStatus) metav1.Condition {
	condition := metav1.Condition{
		Type:               ConditionRouteAdvertised,
		ObservedGeneration: vip.Generation,
	}
	if len(statuses) == 0 {
		if len(expiredStatuses) > 0 {
			condition.Status = metav1.ConditionUnknown
			condition.Reason = reasonAgentStatusExpired
			condition.Message = "Only expired agent observations are available; route advertisement state is unknown"
			return condition
		}
		condition.Status = metav1.ConditionUnknown
		condition.Reason = "NoAgentStatus"
		condition.Message = "No agent has reported route advertisement state for this generation"
		return condition
	}

	var unknown *metav1.Condition
	advertised := 0
	for _, status := range statuses {
		route := meta.FindStatusCondition(status.Conditions, ConditionRouteAdvertised)
		if route == nil {
			if unknown == nil {
				unknown = &metav1.Condition{
					Status:  metav1.ConditionUnknown,
					Reason:  "MissingAgentCondition",
					Message: fmt.Sprintf("Agent %s has not reported route advertisement state", status.AgentID),
				}
			}
			continue
		}
		switch route.Status {
		case metav1.ConditionTrue:
			advertised++
		case metav1.ConditionUnknown:
			if unknown == nil {
				copy := *route
				unknown = &copy
			}
		}
	}

	if unknown != nil {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = unknown.Reason
		condition.Message = unknown.Message
		return condition
	}
	if advertised > 0 {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "Advertised"
		condition.Message = fmt.Sprintf("VIP address %s is advertised by %d agent(s)", vip.Spec.Address, advertised)
		return condition
	}
	if len(expiredStatuses) > 0 {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = reasonAgentStatusExpired
		condition.Message = "Some agent observations have expired; route advertisement state is unknown"
		return condition
	}

	condition.Status = metav1.ConditionFalse
	condition.Reason = "NotAdvertised"
	condition.Message = fmt.Sprintf("VIP address %s is not advertised by any reporting agent", vip.Spec.Address)
	return condition
}

func aggregateConfigInSyncCondition(vip *v1alpha1.VirtualIP, statuses []v1alpha1.AgentStatus, expiredStatuses []v1alpha1.AgentStatus) metav1.Condition {
	condition := metav1.Condition{
		Type:               ConditionConfigInSync,
		ObservedGeneration: vip.Generation,
	}
	if len(statuses) == 0 {
		if len(expiredStatuses) > 0 {
			condition.Status = metav1.ConditionUnknown
			condition.Reason = reasonAgentStatusExpired
			condition.Message = "Only expired agent observations are available; configuration sync is unknown"
			return condition
		}
		condition.Status = metav1.ConditionUnknown
		condition.Reason = "NoAgentStatus"
		condition.Message = "No agent has reported the desired configuration generation"
		return condition
	}
	if len(expiredStatuses) > 0 {
		condition.Status = metav1.ConditionFalse
		condition.Reason = reasonAgentStatusExpired
		condition.Message = fmt.Sprintf("%d agent observation(s) are stale for generation %d", len(expiredStatuses), vip.Generation)
		return condition
	}
	condition.Status = metav1.ConditionTrue
	condition.Reason = "InSync"
	condition.Message = fmt.Sprintf("%d agent(s) report desired generation %d", len(statuses), vip.Generation)
	return condition
}

func buildRESTConfig(kubeconfig string, qps float32, burst int) (*rest.Config, error) {
	var (
		cfg *rest.Config
		err error
	)
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	if qps > 0 {
		cfg.QPS = qps
	}
	if burst > 0 {
		cfg.Burst = burst
	}
	return cfg, nil
}
