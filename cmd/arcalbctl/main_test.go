package main

import (
	"testing"

	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
)

func TestParseTargetType(t *testing.T) {
	cases := map[string]pb.DeploymentTargetType{
		"Kubernetes": pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES,
		"baremetal":  pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL,
		"bare-metal": pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL,
		"VM":         pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM,
	}
	for input, want := range cases {
		got, err := parseTargetType(input)
		if err != nil || got != want {
			t.Fatalf("parseTargetType(%q) = %v, %v; want %v", input, got, err, want)
		}
	}
	if _, err := parseTargetType("container"); err == nil {
		t.Fatal("parseTargetType accepted unsupported target type")
	}
}

func TestParseBackends(t *testing.T) {
	backends, err := parseBackends("10.0.0.1,10.0.0.2:5,[2001:db8::1]:3,2001:db8::2")
	if err != nil {
		t.Fatalf("parseBackends: %v", err)
	}
	if len(backends) != 4 {
		t.Fatalf("len(backends) = %d, want 4", len(backends))
	}
	want := []struct {
		address string
		weight  int32
	}{
		{"10.0.0.1", 1},
		{"10.0.0.2", 5},
		{"2001:db8::1", 3},
		{"2001:db8::2", 1},
	}
	for i, expected := range want {
		if backends[i].GetAddress() != expected.address || backends[i].GetWeight() != expected.weight {
			t.Fatalf("backend[%d] = %s/%d, want %s/%d", i, backends[i].GetAddress(), backends[i].GetWeight(), expected.address, expected.weight)
		}
	}
	for _, invalid := range []string{"10.0.0.1:abc", "10.0.0.1:0", "10.0.0.1:101", "not-an-ip", "[2001:db8::1", "[2001:db8::1]x:2"} {
		if _, err := parseBackends(invalid); err == nil {
			t.Fatalf("parseBackends(%q) succeeded, want error", invalid)
		}
	}
}

func TestParseInt32CSV(t *testing.T) {
	codes, err := parseInt32CSV("200, 204,301")
	if err != nil {
		t.Fatalf("parseInt32CSV: %v", err)
	}
	if len(codes) != 3 || codes[0] != 200 || codes[1] != 204 || codes[2] != 301 {
		t.Fatalf("codes = %v, want [200 204 301]", codes)
	}
	if _, err := parseInt32CSV("200,bad"); err == nil {
		t.Fatal("parseInt32CSV accepted non-integer")
	}
}
