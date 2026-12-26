package main

import (
	"testing"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestFilterOwnedVIPsScopesMembershipPlacementAndActivation(t *testing.T) {
	clusters := []v1alpha1.LBCluster{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       v1alpha1.LBClusterSpec{Nodes: []string{"lb1", "lb2"}, VIPRanges: []string{"10.80.0.0/24"}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "internal"},
			Spec:       v1alpha1.LBClusterSpec{Nodes: []string{"lb3", "lb4"}, AllowedNamespaces: []string{"default"}, VIPRanges: []string{"10.82.0.0/24"}},
			Status:     v1alpha1.LBClusterStatus{Active: true},
		},
	}
	vips := []v1alpha1.VirtualIP{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "legacy"}, Spec: v1alpha1.VirtualIPSpec{Address: "10.80.0.100"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "public"}, Spec: v1alpha1.VirtualIPSpec{Address: "10.80.0.101", ClusterRef: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "internal"}, Spec: v1alpha1.VirtualIPSpec{Address: "10.82.0.200", ClusterRef: "internal"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "conflict"}, Spec: v1alpha1.VirtualIPSpec{Address: "10.82.0.100", ClusterRef: "default"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "badrange"}, Spec: v1alpha1.VirtualIPSpec{Address: "10.83.0.100", ClusterRef: "internal"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "badns"}, Spec: v1alpha1.VirtualIPSpec{Address: "10.82.0.101", ClusterRef: "internal"}},
	}
	h := &vipEventHandler{nodeName: "lb1"}
	owned := h.filterOwnedVIPs(clusters, vips)
	if len(owned) != 2 {
		t.Fatalf("owned on lb1 = %#v, want legacy and public", owned)
	}
	names := map[string]bool{}
	for _, vip := range owned {
		names[vip.Name] = true
	}
	if !names["legacy"] || !names["public"] {
		t.Fatalf("owned on lb1 = %#v, want legacy and public", names)
	}

	internalNode := &vipEventHandler{nodeName: "lb3"}
	internalOwned := internalNode.filterOwnedVIPs(clusters, vips)
	if len(internalOwned) != 1 || internalOwned[0].Name != "internal" {
		t.Fatalf("owned on lb3 = %#v, want only internal (conflict/badrange/badns filtered)", internalOwned)
	}

	inactive := append([]v1alpha1.LBCluster(nil), clusters...)
	inactive[1].Status.Active = false
	if owned := internalNode.filterOwnedVIPs(inactive, vips); len(owned) != 0 {
		t.Fatalf("inactive cluster owned = %#v, want none", owned)
	}

	overlap := append([]v1alpha1.LBCluster(nil), clusters...)
	overlap[0].Spec.Nodes = append(overlap[0].Spec.Nodes, "lb3")
	if owned := internalNode.filterOwnedVIPs(overlap, vips); len(owned) != 0 {
		t.Fatalf("overlapping cluster owned = %#v, want none", owned)
	}
}
