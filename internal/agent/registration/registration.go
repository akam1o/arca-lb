// Package registration publishes a per-node Lease advertising the Agent
// version and cluster-scoping capability. The operator requires this Lease from
// every Agent before activating multi-cluster placement.
package registration

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/lbcluster"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Config configures Agent registration Lease publication.
type Config struct {
	Kubeconfig string
	Namespace  string
	NodeName   string
	AgentID    string
	Version    string
	Interval   time.Duration
	QPS        float32
	Burst      int
}

// Registrar maintains the Agent capability Lease.
type Registrar struct {
	client    kubernetes.Interface
	namespace string
	nodeName  string
	agentID   string
	version   string
	interval  time.Duration
	logger    *slog.Logger
	now       func() time.Time
}

// New creates a Lease-backed Agent registrar.
func New(cfg Config, logger *slog.Logger) (*Registrar, error) {
	if cfg.NodeName == "" {
		return nil, fmt.Errorf("registration node name is required")
	}
	if cfg.Version == "" {
		cfg.Version = v1alpha1.AgentClusterCapabilityVersion
	}
	if cfg.AgentID == "" {
		cfg.AgentID = cfg.NodeName
	}
	if cfg.Namespace == "" {
		cfg.Namespace = os.Getenv("POD_NAMESPACE")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = "arca-lb-system"
	}
	if cfg.Interval <= 0 {
		cfg.Interval = lbcluster.AgentRegistrationInterval
	}
	restCfg, err := buildRESTConfig(cfg.Kubeconfig, cfg.QPS, cfg.Burst)
	if err != nil {
		return nil, fmt.Errorf("failed to build registration REST config: %w", err)
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create registration client: %w", err)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Registrar{
		client:    client,
		namespace: cfg.Namespace,
		nodeName:  cfg.NodeName,
		agentID:   cfg.AgentID,
		version:   cfg.Version,
		interval:  cfg.Interval,
		logger:    logger.With("component", "agent-registration"),
		now:       time.Now,
	}, nil
}

// NewWithClient creates a Registrar using an existing client (for tests).
func NewWithClient(client kubernetes.Interface, namespace, nodeName, agentID, version string, interval time.Duration, logger *slog.Logger) *Registrar {
	if interval <= 0 {
		interval = lbcluster.AgentRegistrationInterval
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Registrar{
		client:    client,
		namespace: namespace,
		nodeName:  nodeName,
		agentID:   agentID,
		version:   version,
		interval:  interval,
		logger:    logger.With("component", "agent-registration"),
		now:       time.Now,
	}
}

// Run registers immediately and then renews until ctx is cancelled.
func (r *Registrar) Run(ctx context.Context) {
	r.registerWithRetry(ctx)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.registerWithRetry(ctx)
		}
	}
}

// RegisterOnce publishes the Lease once.
func (r *Registrar) RegisterOnce(ctx context.Context) error {
	leases := r.client.CoordinationV1().Leases(r.namespace)
	name := lbcluster.AgentLeaseName(r.nodeName)
	now := metav1.NewMicroTime(r.now())
	duration := int32(lbcluster.AgentLeaseDuration / time.Second)
	holder := r.nodeName
	annotations := map[string]string{
		lbcluster.AnnotationAgentVersion:   r.version,
		lbcluster.AnnotationClusterCapable: "true",
		lbcluster.AnnotationAgentID:        r.agentID,
	}
	lease, err := leases.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = leases.Create(ctx, &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   r.namespace,
				Labels:      lbcluster.AgentLeaseLabels(),
				Annotations: annotations,
			},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity:       &holder,
				LeaseDurationSeconds: &duration,
				RenewTime:            &now,
			},
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return r.RegisterOnce(ctx)
		}
		return err
	}
	if err != nil {
		return err
	}
	if lease.Labels == nil {
		lease.Labels = map[string]string{}
	}
	for k, v := range lbcluster.AgentLeaseLabels() {
		lease.Labels[k] = v
	}
	if lease.Annotations == nil {
		lease.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		lease.Annotations[k] = v
	}
	lease.Spec.HolderIdentity = &holder
	lease.Spec.LeaseDurationSeconds = &duration
	lease.Spec.RenewTime = &now
	_, err = leases.Update(ctx, lease, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) {
		return r.RegisterOnce(ctx)
	}
	return err
}

func (r *Registrar) registerWithRetry(ctx context.Context) {
	if err := r.RegisterOnce(ctx); err != nil && ctx.Err() == nil {
		r.logger.Warn("failed to publish Agent capability lease", "error", err)
	}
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
