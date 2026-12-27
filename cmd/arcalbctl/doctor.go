package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
)

type doctorCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

type doctorReport struct {
	Healthy    bool          `json:"healthy"`
	Controller string        `json:"controller"`
	Checks     []doctorCheck `json:"checks"`
	Agents     []doctorAgent `json:"agents"`
	Vips       []doctorVIP   `json:"vips"`
}

type doctorAgent struct {
	AgentUUID       string `json:"agentUuid"`
	TargetRef       string `json:"targetRef"`
	ClusterRef      string `json:"clusterRef"`
	NodeName        string `json:"nodeName"`
	AuthIdentity    string `json:"authIdentity"`
	Version         string `json:"version"`
	Revoked         bool   `json:"revoked"`
	ReportFound     bool   `json:"reportFound"`
	DesiredRevision int64  `json:"desiredRevision"`
	AppliedRevision int64  `json:"appliedRevision"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
	Fresh           bool   `json:"fresh"`
	LastSyncTime    string `json:"lastSyncTime,omitempty"`
}

type doctorVIPAgent struct {
	AgentUUID       string `json:"agentUuid"`
	NodeName        string `json:"nodeName"`
	AppliedRevision int64  `json:"appliedRevision"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
	Fresh           bool   `json:"fresh"`
}

type doctorVIP struct {
	Namespace       string           `json:"namespace"`
	Name            string           `json:"name"`
	ClusterRef      string           `json:"clusterRef"`
	Owner           string           `json:"owner,omitempty"`
	Address         string           `json:"address"`
	Port            int32            `json:"port"`
	Protocol        string           `json:"protocol"`
	EncapType       string           `json:"encapType"`
	DesiredRevision int64            `json:"desiredRevision"`
	AppliedRevision int64            `json:"appliedRevision"`
	InSync          bool             `json:"inSync"`
	NACKReasons     []string         `json:"nackReasons"`
	Agents          []doctorVIPAgent `json:"agents"`
}

type controllerSnapshotState struct {
	revisions   map[string]int64
	clusterErrs map[string]error
	clusters    []*pb.LBClusterConfig
	vips        []*pb.VirtualIPConfig
	agents      []*pb.AgentRegistration
	reports     map[string]*pb.GetAgentReportResponse
}

func cmdDoctor(opts globalOptions, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cluster := fs.String("cluster", "", "Optional LBCluster filter")
	if err := fs.Parse(args); err != nil {
		return err
	}
	report := doctorReport{
		Healthy:    true,
		Controller: opts.endpoint,
		Checks:     []doctorCheck{},
		Agents:     []doctorAgent{},
		Vips:       []doctorVIP{},
	}
	report.Checks = append(report.Checks, checkCertificateFiles(opts.cert, opts.key, opts.ca, time.Now())...)

	var conn *grpc.ClientConn
	var dialErr error
	if opts.endpoint == "" {
		dialErr = fmt.Errorf("--endpoint is required")
	} else {
		conn, dialErr = dial(opts)
	}
	if dialErr != nil {
		report.Checks = append(report.Checks, doctorCheck{Name: "controller-connectivity", Status: "fail", Message: fmt.Sprintf("failed to initialize mTLS client: %v", dialErr)})
	} else {
		defer func() { _ = conn.Close() }()
		client := pb.NewManagementServiceClient(conn)
		ctx, cancel := context.WithTimeout(context.Background(), opts.timeout)
		defer cancel()
		start := time.Now()
		state, err := loadControllerState(ctx, client, *cluster)
		if err != nil {
			report.Checks = append(report.Checks, doctorCheck{Name: "controller-connectivity", Status: "fail", Message: fmt.Sprintf("management RPC failed: %v", err)})
		} else {
			report.Checks = append(report.Checks, doctorCheck{
				Name:    "controller-connectivity",
				Status:  "pass",
				Message: fmt.Sprintf("management RPC succeeded in %s", time.Since(start).Round(time.Millisecond)),
			})
			report.Agents = buildDoctorAgents(state)
			report.Vips = buildDoctorVIPs(state)
			report.Checks = append(report.Checks, evaluateAgentSyncChecks(state, report.Agents)...)
			report.Checks = append(report.Checks, evaluateVIPChecks(report.Vips, state)...)
		}
	}

	for _, check := range report.Checks {
		if check.Status != "pass" {
			report.Healthy = false
		}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	if !report.Healthy {
		return fmt.Errorf("doctor found unhealthy conditions")
	}
	return nil
}

func checkCertificateFiles(certFile, keyFile, caFile string, now time.Time) []doctorCheck {
	var checks []doctorCheck
	if certFile == "" || keyFile == "" {
		checks = append(checks, doctorCheck{Name: "client-certificate", Status: "fail", Message: "client certificate/key files are required"})
	} else if pair, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		checks = append(checks, doctorCheck{Name: "client-certificate", Status: "fail", Message: fmt.Sprintf("failed to load client certificate/key: %v", err)})
	} else if len(pair.Certificate) == 0 {
		checks = append(checks, doctorCheck{Name: "client-certificate", Status: "fail", Message: "client certificate chain is empty"})
	} else if leaf, err := x509.ParseCertificate(pair.Certificate[0]); err != nil {
		checks = append(checks, doctorCheck{Name: "client-certificate", Status: "fail", Message: fmt.Sprintf("failed to parse client certificate: %v", err)})
	} else if now.Before(leaf.NotBefore) {
		checks = append(checks, doctorCheck{Name: "client-certificate", Status: "fail", Message: fmt.Sprintf("client certificate is not valid before %s", leaf.NotBefore.UTC().Format(time.RFC3339))})
	} else if now.After(leaf.NotAfter) {
		checks = append(checks, doctorCheck{Name: "client-certificate", Status: "fail", Message: fmt.Sprintf("client certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339))})
	} else {
		checks = append(checks, doctorCheck{
			Name:    "client-certificate",
			Status:  "pass",
			Message: fmt.Sprintf("client certificate %q valid until %s", certificateIdentity(leaf), leaf.NotAfter.UTC().Format(time.RFC3339)),
		})
	}

	if caFile == "" {
		checks = append(checks, doctorCheck{Name: "ca-certificate", Status: "fail", Message: "CA file is required"})
	} else if data, err := os.ReadFile(caFile); err != nil {
		checks = append(checks, doctorCheck{Name: "ca-certificate", Status: "fail", Message: fmt.Sprintf("failed to read CA file: %v", err)})
	} else {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(data) {
			checks = append(checks, doctorCheck{Name: "ca-certificate", Status: "fail", Message: "failed to parse CA certificates"})
		} else {
			checks = append(checks, doctorCheck{Name: "ca-certificate", Status: "pass", Message: "CA certificate bundle parsed"})
		}
	}
	return checks
}

func certificateIdentity(cert *x509.Certificate) string {
	if len(cert.URIs) > 0 {
		return cert.URIs[0].String()
	}
	if len(cert.DNSNames) > 0 {
		return cert.DNSNames[0]
	}
	if cert.Subject.CommonName != "" {
		return cert.Subject.CommonName
	}
	return cert.Subject.String()
}

func loadControllerState(ctx context.Context, client pb.ManagementServiceClient, clusterFilter string) (*controllerSnapshotState, error) {
	state := &controllerSnapshotState{
		revisions:   map[string]int64{},
		clusterErrs: map[string]error{},
		reports:     map[string]*pb.GetAgentReportResponse{},
	}
	clustersResp, err := client.ListLBClusters(ctx, &pb.ListLBClustersRequest{})
	if err != nil {
		return nil, err
	}
	for _, cluster := range clustersResp.GetClusters() {
		if clusterFilter != "" && cluster.GetName() != clusterFilter {
			continue
		}
		state.clusters = append(state.clusters, cluster)
	}
	vipsResp, err := client.ListVirtualIPs(ctx, &pb.ListVirtualIPsRequest{ClusterRef: clusterFilter})
	if err != nil {
		return nil, err
	}
	state.vips = vipsResp.GetVips()
	agentsResp, err := client.ListAgentRegistrations(ctx, &pb.ListAgentRegistrationsRequest{})
	if err != nil {
		return nil, err
	}
	state.agents = agentsResp.GetAgents()
	for _, agent := range state.agents {
		report, err := client.GetAgentReport(ctx, &pb.GetAgentReportRequest{AgentUuid: agent.GetAgentUuid()})
		if err != nil {
			return nil, fmt.Errorf("get report for %s: %w", agent.GetNodeName(), err)
		}
		state.reports[agent.GetAgentUuid()] = report
	}
	clusters := append([]*pb.LBClusterConfig(nil), state.clusters...)
	if len(clusters) == 0 {
		seen := map[string]struct{}{}
		for _, vip := range state.vips {
			name := vip.GetClusterRef()
			if name == "" {
				name = "default"
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			clusters = append(clusters, &pb.LBClusterConfig{Name: name})
		}
	}
	for _, cluster := range clusters {
		snapshot, err := client.GetSnapshot(ctx, &pb.GetSnapshotRequest{ClusterRef: cluster.GetName()})
		if err != nil {
			state.clusterErrs[cluster.GetName()] = err
			continue
		}
		state.revisions[cluster.GetName()] = snapshot.GetSnapshot().GetRevision()
	}
	return state, nil
}

func reportStatusName(report *pb.AgentReport) string {
	if report == nil {
		return "UNKNOWN"
	}
	switch report.GetStatus() {
	case pb.ApplyStatus_APPLY_STATUS_APPLIED:
		return "APPLIED"
	case pb.ApplyStatus_APPLY_STATUS_FAILED:
		return "FAILED"
	default:
		return "UNKNOWN"
	}
}

func buildDoctorAgents(state *controllerSnapshotState) []doctorAgent {
	agents := make([]doctorAgent, 0, len(state.agents))
	for _, agent := range state.agents {
		clusterRef := agent.GetClusterRef()
		if clusterRef == "" {
			clusterRef = "default"
		}
		entry := doctorAgent{
			AgentUUID:       agent.GetAgentUuid(),
			TargetRef:       agent.GetTargetRef(),
			ClusterRef:      clusterRef,
			NodeName:        agent.GetNodeName(),
			AuthIdentity:    agent.GetAuthIdentity(),
			Version:         agent.GetVersion(),
			Revoked:         agent.GetRevoked(),
			DesiredRevision: state.revisions[clusterRef],
			Status:          "UNKNOWN",
		}
		if response := state.reports[agent.GetAgentUuid()]; response != nil && response.GetFound() {
			report := response.GetReport()
			entry.ReportFound = true
			entry.AppliedRevision = report.GetRevision()
			entry.Status = reportStatusName(report)
			entry.Error = report.GetError()
			entry.Fresh = report.GetFresh()
			if report.GetLastSyncUnixNano() > 0 {
				entry.LastSyncTime = time.Unix(0, report.GetLastSyncUnixNano()).UTC().Format(time.RFC3339Nano)
			}
		}
		agents = append(agents, entry)
	}
	sort.Slice(agents, func(i, j int) bool {
		if agents[i].ClusterRef != agents[j].ClusterRef {
			return agents[i].ClusterRef < agents[j].ClusterRef
		}
		return agents[i].NodeName < agents[j].NodeName
	})
	return agents
}

func buildDoctorVIPs(state *controllerSnapshotState) []doctorVIP {
	vips := make([]doctorVIP, 0, len(state.vips))
	for _, vip := range state.vips {
		clusterRef := vip.GetClusterRef()
		if clusterRef == "" {
			clusterRef = "default"
		}
		desired := state.revisions[clusterRef]
		entry := doctorVIP{
			Namespace:       vip.GetNamespace(),
			Name:            vip.GetName(),
			ClusterRef:      clusterRef,
			Owner:           vip.GetOwner(),
			Address:         vip.GetAddress(),
			Port:            vip.GetPort(),
			Protocol:        vip.GetProtocol(),
			EncapType:       vip.GetEncapType(),
			DesiredRevision: desired,
			NACKReasons:     []string{},
			Agents:          []doctorVIPAgent{},
		}
		seenReasons := map[string]struct{}{}
		appliedMin := int64(0)
		haveApplied := false
		allApplied := true
		for _, agent := range state.agents {
			if agent.GetRevoked() || effectiveClusterRef(agent.GetClusterRef()) != clusterRef {
				continue
			}
			agentEntry := doctorVIPAgent{
				AgentUUID: agent.GetAgentUuid(),
				NodeName:  agent.GetNodeName(),
				Status:    "UNKNOWN",
			}
			if response := state.reports[agent.GetAgentUuid()]; response != nil && response.GetFound() {
				report := response.GetReport()
				agentEntry.AppliedRevision = report.GetRevision()
				agentEntry.Status = reportStatusName(report)
				agentEntry.Error = report.GetError()
				agentEntry.Fresh = report.GetFresh()
				if !haveApplied || report.GetRevision() < appliedMin {
					appliedMin = report.GetRevision()
				}
				haveApplied = true
				if report.GetStatus() != pb.ApplyStatus_APPLY_STATUS_APPLIED || !report.GetFresh() || report.GetRevision() < desired {
					allApplied = false
				}
				if report.GetStatus() == pb.ApplyStatus_APPLY_STATUS_FAILED && report.GetError() != "" {
					if _, ok := seenReasons[report.GetError()]; !ok {
						seenReasons[report.GetError()] = struct{}{}
						entry.NACKReasons = append(entry.NACKReasons, report.GetError())
					}
				}
			} else {
				allApplied = false
			}
			entry.Agents = append(entry.Agents, agentEntry)
		}
		if haveApplied {
			entry.AppliedRevision = appliedMin
		}
		entry.InSync = allApplied && haveApplied && len(entry.Agents) > 0 && len(entry.NACKReasons) == 0
		vips = append(vips, entry)
	}
	sort.Slice(vips, func(i, j int) bool {
		if vips[i].Namespace != vips[j].Namespace {
			return vips[i].Namespace < vips[j].Namespace
		}
		return vips[i].Name < vips[j].Name
	})
	return vips
}

func effectiveClusterRef(clusterRef string) string {
	if clusterRef == "" {
		return "default"
	}
	return clusterRef
}

func evaluateAgentSyncChecks(state *controllerSnapshotState, agents []doctorAgent) []doctorCheck {
	var problems []string
	activeByCluster := map[string]int{}
	for _, agent := range agents {
		if agent.Revoked {
			continue
		}
		activeByCluster[agent.ClusterRef]++
		if !agent.ReportFound {
			problems = append(problems, fmt.Sprintf("%s/%s: no report", agent.ClusterRef, agent.NodeName))
			continue
		}
		if !agent.Fresh {
			problems = append(problems, fmt.Sprintf("%s/%s: report stale", agent.ClusterRef, agent.NodeName))
		}
		if agent.Status != "APPLIED" {
			reason := agent.Error
			if reason == "" {
				reason = "status " + agent.Status
			}
			problems = append(problems, fmt.Sprintf("%s/%s: %s", agent.ClusterRef, agent.NodeName, reason))
		}
		if agent.AppliedRevision < agent.DesiredRevision {
			problems = append(problems, fmt.Sprintf("%s/%s: applied revision %d behind desired %d", agent.ClusterRef, agent.NodeName, agent.AppliedRevision, agent.DesiredRevision))
		}
		if agent.AppliedRevision > agent.DesiredRevision {
			problems = append(problems, fmt.Sprintf("%s/%s: applied revision %d ahead of desired %d (restore reconciliation required)", agent.ClusterRef, agent.NodeName, agent.AppliedRevision, agent.DesiredRevision))
		}
	}
	for _, cluster := range state.clusters {
		if activeByCluster[cluster.GetName()] == 0 && clusterHasVIPs(state.vips, cluster.GetName()) {
			problems = append(problems, fmt.Sprintf("%s: no active Agents", cluster.GetName()))
		}
	}
	checks := make([]doctorCheck, 0, 1+len(state.clusterErrs))
	if len(problems) == 0 {
		checks = append(checks, doctorCheck{Name: "agent-sync", Status: "pass", Message: fmt.Sprintf("%d active Agents synchronized", len(agents)-countRevoked(agents))})
	} else {
		sort.Strings(problems)
		checks = append(checks, doctorCheck{Name: "agent-sync", Status: "fail", Message: strings.Join(problems, "; ")})
	}
	for cluster, err := range state.clusterErrs {
		checks = append(checks, doctorCheck{Name: "snapshot", Status: "fail", Message: fmt.Sprintf("%s: %v", cluster, err)})
	}
	return checks
}

func clusterHasVIPs(vips []*pb.VirtualIPConfig, clusterRef string) bool {
	for _, vip := range vips {
		if effectiveClusterRef(vip.GetClusterRef()) == clusterRef {
			return true
		}
	}
	return false
}

func countRevoked(agents []doctorAgent) int {
	count := 0
	for _, agent := range agents {
		if agent.Revoked {
			count++
		}
	}
	return count
}

func evaluateVIPChecks(vips []doctorVIP, state *controllerSnapshotState) []doctorCheck {
	checks := make([]doctorCheck, 0, 1+len(state.clusterErrs))
	var unsynced []string
	for _, vip := range vips {
		if vip.InSync {
			continue
		}
		reason := fmt.Sprintf("%s/%s (desired=%d applied=%d", vip.Namespace, vip.Name, vip.DesiredRevision, vip.AppliedRevision)
		if len(vip.NACKReasons) > 0 {
			reason += " nack=" + strings.Join(vip.NACKReasons, " | ")
		}
		reason += ")"
		unsynced = append(unsynced, reason)
	}
	if len(unsynced) == 0 {
		checks = append(checks, doctorCheck{Name: "virtual-ips", Status: "pass", Message: fmt.Sprintf("%d VirtualIPs in sync", len(vips))})
	} else {
		sort.Strings(unsynced)
		checks = append(checks, doctorCheck{Name: "virtual-ips", Status: "fail", Message: strings.Join(unsynced, "; ")})
	}
	return checks
}
