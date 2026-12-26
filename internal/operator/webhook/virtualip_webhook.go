// Package webhook provides admission webhooks for VirtualIP and LBCluster resources.
package webhook

import (
	"context"
	"fmt"

	"github.com/akam1o/arca-lb/internal/lbcluster"
	vipvalidation "github.com/akam1o/arca-lb/internal/virtualip/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
)

// VirtualIPValidator validates VirtualIP resources on create and update.
type VirtualIPValidator struct {
	Client client.Client
}

var _ admission.Validator[*v1alpha1.VirtualIP] = &VirtualIPValidator{}

// ValidateCreate validates a new VirtualIP.
func (v *VirtualIPValidator) ValidateCreate(ctx context.Context, vip *v1alpha1.VirtualIP) (admission.Warnings, error) {
	log.Log.Info("validating VirtualIP create", "name", vip.Name)
	if err := validateVirtualIP(vip); err != nil {
		return nil, err
	}
	if v.Client == nil {
		return nil, nil
	}
	return nil, v.validatePlacement(ctx, vip)
}

// ValidateUpdate validates a VirtualIP update.
func (v *VirtualIPValidator) ValidateUpdate(ctx context.Context, oldVIP *v1alpha1.VirtualIP, newVIP *v1alpha1.VirtualIP) (admission.Warnings, error) {
	log.Log.Info("validating VirtualIP update", "name", newVIP.Name)
	if oldVIP != nil && oldVIP.Spec.ClusterRef != newVIP.Spec.ClusterRef {
		return nil, fmt.Errorf("spec.clusterRef is immutable: cannot reassign VirtualIP from %q to %q",
			lbcluster.EffectiveName(oldVIP), lbcluster.EffectiveName(newVIP))
	}
	if err := validateVirtualIP(newVIP); err != nil {
		return nil, err
	}
	if v.Client == nil {
		return nil, nil
	}
	return nil, v.validatePlacement(ctx, newVIP)
}

// ValidateDelete validates a VirtualIP deletion. Always allowed.
func (v *VirtualIPValidator) ValidateDelete(_ context.Context, _ *v1alpha1.VirtualIP) (admission.Warnings, error) {
	return nil, nil
}

// SetupWithManager registers the webhook with the manager.
func (v *VirtualIPValidator) SetupWithManager(mgr ctrl.Manager) error {
	if v.Client == nil {
		v.Client = mgr.GetClient()
	}
	return ctrl.NewWebhookManagedBy(mgr, &v1alpha1.VirtualIP{}).
		WithValidator(v).
		Complete()
}

func (v *VirtualIPValidator) validatePlacement(ctx context.Context, vip *v1alpha1.VirtualIP) error {
	var clusters v1alpha1.LBClusterList
	if err := v.Client.List(ctx, &clusters); err != nil {
		return fmt.Errorf("failed to list LBClusters: %w", err)
	}
	var vips v1alpha1.VirtualIPList
	if err := v.Client.List(ctx, &vips); err != nil {
		return fmt.Errorf("failed to list VirtualIPs: %w", err)
	}
	placement := lbcluster.EvaluatePlacement(vip, clusters.Items, vips.Items, true)
	if !placement.Valid {
		return fmt.Errorf("%s: %s", placement.Reason, placement.Message)
	}
	return nil
}

func validateVirtualIP(vip *v1alpha1.VirtualIP) error {
	return vipvalidation.Validate(vip)
}

// LBClusterValidator validates LBCluster membership and deletion.
type LBClusterValidator struct {
	Client client.Client
}

var _ admission.Validator[*v1alpha1.LBCluster] = &LBClusterValidator{}

// ValidateCreate validates a new LBCluster.
func (v *LBClusterValidator) ValidateCreate(ctx context.Context, cluster *v1alpha1.LBCluster) (admission.Warnings, error) {
	if err := lbcluster.ValidateSpec(&cluster.Spec); err != nil {
		return nil, err
	}
	return nil, v.validateOverlap(ctx, cluster, false)
}

// ValidateUpdate validates an LBCluster update.
func (v *LBClusterValidator) ValidateUpdate(ctx context.Context, _ *v1alpha1.LBCluster, newCluster *v1alpha1.LBCluster) (admission.Warnings, error) {
	if err := lbcluster.ValidateSpec(&newCluster.Spec); err != nil {
		return nil, err
	}
	return nil, v.validateOverlap(ctx, newCluster, true)
}

// ValidateDelete rejects deletion of an LBCluster that still owns VirtualIPs.
func (v *LBClusterValidator) ValidateDelete(ctx context.Context, cluster *v1alpha1.LBCluster) (admission.Warnings, error) {
	if v.Client == nil {
		return nil, nil
	}
	var vips v1alpha1.VirtualIPList
	if err := v.Client.List(ctx, &vips); err != nil {
		return nil, fmt.Errorf("failed to list VirtualIPs: %w", err)
	}
	for i := range vips.Items {
		if lbcluster.EffectiveName(&vips.Items[i]) == cluster.Name {
			return nil, fmt.Errorf("LBCluster %q is in use by VirtualIP %s/%s", cluster.Name, vips.Items[i].Namespace, vips.Items[i].Name)
		}
	}
	return nil, nil
}

// SetupWithManager registers the LBCluster webhook with the manager.
func (v *LBClusterValidator) SetupWithManager(mgr ctrl.Manager) error {
	if v.Client == nil {
		v.Client = mgr.GetClient()
	}
	return ctrl.NewWebhookManagedBy(mgr, &v1alpha1.LBCluster{}).
		WithValidator(v).
		Complete()
}

func (v *LBClusterValidator) validateOverlap(ctx context.Context, cluster *v1alpha1.LBCluster, replace bool) error {
	if v.Client == nil {
		return nil
	}
	var clusters v1alpha1.LBClusterList
	if err := v.Client.List(ctx, &clusters); err != nil {
		return fmt.Errorf("failed to list LBClusters: %w", err)
	}
	items := make([]v1alpha1.LBCluster, 0, len(clusters.Items)+1)
	replaced := false
	for i := range clusters.Items {
		if clusters.Items[i].Name == cluster.Name {
			if replace {
				items = append(items, *cluster)
				replaced = true
			}
			continue
		}
		items = append(items, clusters.Items[i])
	}
	if !replace || !replaced {
		items = append(items, *cluster)
	}
	if reason := lbcluster.OverlappingClusters(items)[cluster.Name]; reason != "" {
		return fmt.Errorf("%s: %s", lbcluster.ReasonNodeOverlap, reason)
	}
	return nil
}
