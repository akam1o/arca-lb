package lbcluster

import (
	"testing"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testVIP(namespace, name, address, cluster string) v1alpha1.VirtualIP {
	return v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: v1alpha1.VirtualIPSpec{
			Address:    address,
			Port:       80,
			Protocol:   v1alpha1.ProtocolTCP,
			ClusterRef: cluster,
		},
	}
}

func activeCluster(name string, nodes []string, namespaces, ranges []string) v1alpha1.LBCluster {
	return v1alpha1.LBCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LBClusterSpec{
			Nodes:             nodes,
			AllowedNamespaces: namespaces,
			VIPRanges:         ranges,
		},
		Status: v1alpha1.LBClusterStatus{Active: true},
	}
}

func TestNodeClusterImplicitAndExplicitDefault(t *testing.T) {
	clusters := []v1alpha1.LBCluster{activeCluster("internal", []string{"lb3"}, nil, nil)}
	if got, ok := NodeCluster(clusters, "lb1"); !ok || got != "default" {
		t.Fatalf("NodeCluster(unclaimed) = %q,%v want default,true", got, ok)
	}
	if got, ok := NodeCluster(clusters, "lb3"); !ok || got != "internal" {
		t.Fatalf("NodeCluster(lb3) = %q,%v want internal,true", got, ok)
	}

	clusters = append(clusters, activeCluster("default", []string{"lb1"}, nil, nil))
	if got, ok := NodeCluster(clusters, "lb2"); ok || got != "" {
		t.Fatalf("NodeCluster(unlisted with explicit default) = %q,%v want false", got, ok)
	}
}

func TestEvaluatePlacementRejectsInvalidPlacement(t *testing.T) {
	clusters := []v1alpha1.LBCluster{
		activeCluster("internal", []string{"lb3"}, []string{"default"}, []string{"10.82.0.0/24"}),
	}
	vip := testVIP("default", "web", "10.82.0.100", "internal")
	if got := EvaluatePlacement(&vip, clusters, []v1alpha1.VirtualIP{vip}, true); !got.Valid {
		t.Fatalf("valid placement rejected: %+v", got)
	}

	unknown := testVIP("default", "web", "10.82.0.100", "missing")
	if got := EvaluatePlacement(&unknown, clusters, []v1alpha1.VirtualIP{unknown}, true); got.Valid || got.Reason != ReasonUnknownCluster {
		t.Fatalf("unknown cluster placement = %+v", got)
	}

	wrongNS := testVIP("other", "web", "10.82.0.100", "internal")
	if got := EvaluatePlacement(&wrongNS, clusters, []v1alpha1.VirtualIP{wrongNS}, true); got.Valid || got.Reason != ReasonNamespaceNotAllowed {
		t.Fatalf("namespace placement = %+v", got)
	}

	outOfRange := testVIP("default", "web", "10.83.0.100", "internal")
	if got := EvaluatePlacement(&outOfRange, clusters, []v1alpha1.VirtualIP{outOfRange}, true); got.Valid || got.Reason != ReasonAddressOutOfRange {
		t.Fatalf("range placement = %+v", got)
	}

	inactive := clusters[0]
	inactive.Status.Active = false
	if got := EvaluatePlacement(&vip, []v1alpha1.LBCluster{inactive}, []v1alpha1.VirtualIP{vip}, true); got.Valid || got.Reason != ReasonClusterInactive {
		t.Fatalf("inactive placement = %+v", got)
	}

	other := testVIP("default", "other", "10.82.0.100", "default")
	if got := EvaluatePlacement(&vip, clusters, []v1alpha1.VirtualIP{vip, other}, true); got.Valid || got.Reason != ReasonAddressConflict {
		t.Fatalf("conflict placement = %+v", got)
	}
}

func TestOverlappingClusters(t *testing.T) {
	clusters := []v1alpha1.LBCluster{
		activeCluster("a", []string{"n1", "n2"}, nil, nil),
		activeCluster("b", []string{"n2", "n3"}, nil, nil),
	}
	overlaps := OverlappingClusters(clusters)
	if overlaps["a"] == "" || overlaps["b"] == "" {
		t.Fatalf("overlaps = %#v, want both a and b", overlaps)
	}
	if overlaps["c"] != "" {
		t.Fatalf("unexpected overlap for c: %#v", overlaps)
	}

	// The same node name is allowed on different DeploymentTargets.
	a := activeCluster("a", []string{"lb01"}, nil, nil)
	a.Spec.TargetRef = "tokyo-k8s"
	b := activeCluster("b", []string{"lb01"}, nil, nil)
	b.Spec.TargetRef = "osaka-k8s"
	if got := OverlappingClusters([]v1alpha1.LBCluster{a, b}); len(got) != 0 {
		t.Fatalf("cross-target overlaps = %#v, want none", got)
	}
	b.Spec.TargetRef = "tokyo-k8s"
	if got := OverlappingClusters([]v1alpha1.LBCluster{a, b}); got["a"] == "" || got["b"] == "" {
		t.Fatalf("same-target overlaps = %#v, want both a and b", got)
	}
}

func TestValidateSpec(t *testing.T) {
	valid := v1alpha1.LBClusterSpec{Nodes: []string{"lb1"}, AllowedNamespaces: []string{"default"}, VIPRanges: []string{"10.0.0.0/24"}}
	if err := ValidateSpec(&valid); err != nil {
		t.Fatalf("ValidateSpec(valid): %v", err)
	}
	for name, spec := range map[string]v1alpha1.LBClusterSpec{
		"no nodes":  {},
		"duplicate": {Nodes: []string{"lb1", "lb1"}},
		"bad range": {Nodes: []string{"lb1"}, VIPRanges: []string{"not-cidr"}},
		"bad ns":    {Nodes: []string{"lb1"}, AllowedNamespaces: []string{"Bad_NS"}},
	} {
		if err := ValidateSpec(&spec); err == nil {
			t.Fatalf("ValidateSpec(%s) succeeded, want error", name)
		}
	}
}
