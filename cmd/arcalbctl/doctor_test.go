package main

import (
	"strings"
	"testing"
	"time"

	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
)

func doctorTestState() *controllerSnapshotState {
	return &controllerSnapshotState{
		revisions:   map[string]int64{"vm-edge": 5},
		clusterErrs: map[string]error{},
		clusters:    []*pb.LBClusterConfig{{Name: "vm-edge", TargetRef: "vm-site"}},
		vips: []*pb.VirtualIPConfig{{
			Namespace: "default", Name: "web", ClusterRef: "vm-edge", Address: "10.82.0.102", Port: 80, Protocol: "TCP", EncapType: "GRE4",
		}},
		agents: []*pb.AgentRegistration{
			{AgentUuid: "uuid-1", TargetRef: "vm-site", ClusterRef: "vm-edge", NodeName: "lb03"},
			{AgentUuid: "uuid-2", TargetRef: "vm-site", ClusterRef: "vm-edge", NodeName: "lb04"},
		},
		reports: map[string]*pb.GetAgentReportResponse{
			"uuid-1": {Found: true, Report: &pb.AgentReport{AgentUuid: "uuid-1", Revision: 5, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED, Fresh: true, LastSyncUnixNano: time.Unix(1700000000, 0).UnixNano()}},
			"uuid-2": {Found: true, Report: &pb.AgentReport{AgentUuid: "uuid-2", Revision: 4, Status: pb.ApplyStatus_APPLY_STATUS_FAILED, Error: "VPP apply failed", Fresh: true}},
		},
	}
}

func TestDoctorAggregatesVIPStatusAndNACKReasons(t *testing.T) {
	state := doctorTestState()
	agents := buildDoctorAgents(state)
	if len(agents) != 2 || agents[0].DesiredRevision != 5 || agents[0].Status != "APPLIED" {
		t.Fatalf("agents = %+v", agents)
	}
	vips := buildDoctorVIPs(state)
	if len(vips) != 1 {
		t.Fatalf("vips = %+v", vips)
	}
	vip := vips[0]
	if vip.DesiredRevision != 5 || vip.AppliedRevision != 4 || vip.InSync {
		t.Fatalf("vip status = %+v, want desired 5 applied 4 out of sync", vip)
	}
	if len(vip.NACKReasons) != 1 || vip.NACKReasons[0] != "VPP apply failed" {
		t.Fatalf("nack reasons = %+v", vip.NACKReasons)
	}
	checks := evaluateAgentSyncChecks(state, agents)
	if len(checks) == 0 || checks[0].Status != "fail" || !strings.Contains(checks[0].Message, "lb04") {
		t.Fatalf("agent checks = %+v", checks)
	}
	vipChecks := evaluateVIPChecks(vips, state)
	if len(vipChecks) == 0 || vipChecks[0].Status != "fail" || !strings.Contains(vipChecks[0].Message, "VPP apply failed") {
		t.Fatalf("vip checks = %+v", vipChecks)
	}
}

func TestDoctorHealthyStatePasses(t *testing.T) {
	state := doctorTestState()
	state.reports["uuid-2"] = &pb.GetAgentReportResponse{Found: true, Report: &pb.AgentReport{
		AgentUuid: "uuid-2", Revision: 5, Status: pb.ApplyStatus_APPLY_STATUS_APPLIED, Fresh: true,
	}}
	agents := buildDoctorAgents(state)
	vips := buildDoctorVIPs(state)
	if !vips[0].InSync || vips[0].AppliedRevision != 5 {
		t.Fatalf("vip = %+v, want in sync", vips[0])
	}
	if checks := evaluateAgentSyncChecks(state, agents); checks[0].Status != "pass" {
		t.Fatalf("agent checks = %+v", checks)
	}
	if checks := evaluateVIPChecks(vips, state); checks[0].Status != "pass" {
		t.Fatalf("vip checks = %+v", checks)
	}
}

func TestDoctorCertificateChecksFailOnMissingFiles(t *testing.T) {
	checks := checkCertificateFiles("", "", "", time.Now())
	if len(checks) != 2 {
		t.Fatalf("checks = %+v", checks)
	}
	for _, check := range checks {
		if check.Status != "fail" {
			t.Fatalf("check = %+v, want fail", check)
		}
	}
}
