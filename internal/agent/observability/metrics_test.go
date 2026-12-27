package observability

import (
	"strings"
	"testing"
	"time"

	"github.com/akam1o/arca-lb/internal/agent/healthcheck"
	"github.com/prometheus/client_golang/prometheus"
)

func TestParseLBVIPOutput(t *testing.T) {
	output := ` ip4-gre4 [2] 10.80.0.102/32
  new_size:65536
  protocol:6 port:80
  dscp:10
  counters:
    packet from existing sessions: 52
    first session packet: 9
    untracked packet: 3
    no server configured: 1
  #as:2
    10.80.0.11 32768 buckets   5 flows  dpo:14 used
    10.80.0.12 32768 buckets   4 flows  dpo:15 used
`
	stats := parseLBVIPOutput(output)
	if len(stats) != 1 {
		t.Fatalf("stats len = %d, want 1", len(stats))
	}
	got := stats[0]
	if got.Address != "10.80.0.102" || got.Port != 80 || got.Proto != 6 {
		t.Fatalf("header = %+v", got)
	}
	if got.Counts["existing_session"] != 52 || got.Counts["first_session"] != 9 ||
		got.Counts["untracked"] != 3 || got.Counts["no_server"] != 1 {
		t.Fatalf("counts = %+v", got.Counts)
	}
	if got.Flows["10.80.0.11"] != 5 || got.Flows["10.80.0.12"] != 4 {
		t.Fatalf("flows = %+v", got.Flows)
	}
}

func TestParseInterfaceOutput(t *testing.T) {
	output := `              Name               Idx    State  MTU (L3/IP4/IP6/MPLS)     Counter          Count
host-ens19                        1      up          9000/0/0/0     rx packets                 41324
                                                                    rx bytes                 4715251
                                                                    tx packets                    64
                                                                    tx bytes                      6338
                                                                    drops                      41262
local0                            0     down          0/0/0/0
`
	stats := parseInterfaceOutput(output)
	if len(stats) != 2 {
		t.Fatalf("stats len = %d, want 2", len(stats))
	}
	if stats[0].Name != "host-ens19" || stats[0].Rx != 41324 || stats[0].Tx != 64 || !stats[0].HasDrop || stats[0].Drops != 41262 {
		t.Fatalf("host-ens19 = %+v", stats[0])
	}
	if stats[1].Name != "local0" || stats[1].HasDrop {
		t.Fatalf("local0 = %+v", stats[1])
	}
}

func TestStripTelnetAndTrimEcho(t *testing.T) {
	raw := []byte{0xff, 0xfb, 0x01, 0xff, 0xfd, 0x18, 0xff, 0xfe, 0x01}
	raw = append(raw, []byte("show lb vips verbose\r\n ip4-gre4 [1] 10.80.0.102/32\r\n")...)
	got := trimCommandEcho(stripTelnet(raw), "show lb vips verbose")
	if strings.Contains(got, "show lb vips verbose") || !strings.Contains(got, "10.80.0.102/32") {
		t.Fatalf("trimmed output = %q", got)
	}
}

type fakeStateProvider struct {
	states map[string]map[string]healthcheck.V2BackendState
}

func (f fakeStateProvider) GetAllBackendStates() map[string]map[string]healthcheck.V2BackendState {
	return f.states
}

func TestMetricsLifecycleAndCardinalityCleanup(t *testing.T) {
	reg := prometheus.NewRegistry()
	provider := fakeStateProvider{states: map[string]map[string]healthcheck.V2BackendState{
		"default/web": {"10.0.0.1": healthcheck.V2StateUp, "10.0.0.2": healthcheck.V2StateDown},
	}}
	m, err := NewMetrics(reg, provider, nil)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	m.ObserveDesiredVIP("default/web", "203.0.113.10", 80, "TCP", 5)
	if got := metricValue(t, reg, "arca_lb_vip_desired_generation", map[string]string{"vip": "default/web"}); got != 5 {
		t.Fatalf("desired generation = %v, want 5", got)
	}
	if got := metricValue(t, reg, "arca_lb_vip_config_mismatch", map[string]string{"vip": "default/web"}); got != 1 {
		t.Fatalf("mismatch before apply = %v, want 1", got)
	}
	m.ObserveAppliedVIP("default/web", 5)
	if got := metricValue(t, reg, "arca_lb_vip_config_mismatch", map[string]string{"vip": "default/web"}); got != 0 {
		t.Fatalf("mismatch after apply = %v, want 0", got)
	}
	m.ObserveVIPState("default/web", 1, 2, true, true)
	m.ObserveReconcile("default/web", 10*time.Millisecond)
	m.ObserveFailure("default/web", "dataplane")

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	foundBackendUp := false
	for _, fam := range families {
		if fam.GetName() == "arca_lb_backend_up" {
			foundBackendUp = true
			if len(fam.Metric) != 2 {
				t.Fatalf("backend_up series = %d, want 2", len(fam.Metric))
			}
		}
	}
	if !foundBackendUp {
		t.Fatal("arca_lb_backend_up metric not gathered")
	}

	m.DeleteVIP("default/web")
	families, err = reg.Gather()
	if err != nil {
		t.Fatalf("Gather after delete: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() == "arca_lb_vip_serving" || fam.GetName() == "arca_lb_failures_total" {
			if len(fam.Metric) != 0 {
				t.Fatalf("%s still has %d series after delete", fam.GetName(), len(fam.Metric))
			}
		}
	}
}

func TestVPPStatsPollerDeltaAndReset(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg, nil, nil)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	m.ObserveDesiredVIP("default/web", "10.80.0.102", 80, "TCP", 1)
	p := NewVPPStatsPoller(nil, time.Second, m, nil)

	p.updateLBStats([]VPPVIPPackets{{
		Address: "10.80.0.102",
		Port:    80,
		Proto:   6,
		Counts:  map[string]uint64{"existing_session": 10},
		Flows:   map[string]uint64{"10.80.0.11": 2},
	}})
	labels := map[string]string{"vip": "default/web", "address": "10.80.0.102", "port": "80", "protocol": "TCP", "kind": "existing_session"}
	if got := metricValue(t, reg, "arca_lb_vip_packets_total", labels); got != 10 {
		t.Fatalf("packets after first poll = %v, want 10", got)
	}
	p.updateLBStats([]VPPVIPPackets{{
		Address: "10.80.0.102",
		Port:    80,
		Proto:   6,
		Counts:  map[string]uint64{"existing_session": 15},
		Flows:   map[string]uint64{"10.80.0.11": 3},
	}})
	if got := metricValue(t, reg, "arca_lb_vip_packets_total", labels); got != 15 {
		t.Fatalf("packets after second poll = %v, want 15", got)
	}
	// VPP restart resets counters; the poller should add the new counter value.
	p.updateLBStats([]VPPVIPPackets{{
		Address: "10.80.0.102",
		Port:    80,
		Proto:   6,
		Counts:  map[string]uint64{"existing_session": 4},
	}})
	if got := metricValue(t, reg, "arca_lb_vip_packets_total", labels); got != 19 {
		t.Fatalf("packets after reset = %v, want 19", got)
	}
}

func metricValue(t *testing.T, reg *prometheus.Registry, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		for _, metric := range fam.GetMetric() {
			matched := true
			for k, v := range labels {
				found := false
				for _, lp := range metric.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == v {
						found = true
						break
					}
				}
				if !found {
					matched = false
					break
				}
			}
			if !matched {
				continue
			}
			if metric.GetGauge() != nil {
				return metric.GetGauge().GetValue()
			}
			if metric.GetCounter() != nil {
				return metric.GetCounter().GetValue()
			}
		}
	}
	t.Fatalf("metric %s with labels %v not found", name, labels)
	return 0
}

func TestParseLBVIPOutputAcrossPagerPrompts(t *testing.T) {
	output := " ip4-gre4 [2] 10.80.0.102/32\r\n  new_size:65536\r\n  protocol:6 port:80\r\n  counters:\r\n    packet from existing sessions: 6\r\n    first session packet: 1\r\n  #as:2\r\n    10.80.0.11 32768 buckets   0 flows  dpo:14 used\r-- more -- (1-23/25)\r                                                                               \r    10.80.0.12 32768 buckets   1 flows  dpo:15 used\r\n\r\n\r-- more -- (3-25/25)\r                                                                               \rvpp# "
	stats := parseLBVIPOutput(output)
	if len(stats) != 1 {
		t.Fatalf("stats len = %d, want 1", len(stats))
	}
	if len(stats[0].Flows) != 2 || stats[0].Flows["10.80.0.11"] != 0 || stats[0].Flows["10.80.0.12"] != 1 {
		t.Fatalf("flows = %+v", stats[0].Flows)
	}
}

func TestControllerSyncMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := NewMetrics(reg, nil, nil)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	syncAt := time.Unix(1700000000, 0).UTC()
	contactAt := syncAt.Add(2 * time.Second)
	m.UpdateControllerSync(true, true, syncAt, contactAt, 12)
	if got := metricValue(t, reg, "arca_lb_controller_connected", nil); got != 1 {
		t.Fatalf("connected = %v, want 1", got)
	}
	if got := metricValue(t, reg, "arca_lb_controller_status_fresh", nil); got != 1 {
		t.Fatalf("status_fresh = %v, want 1", got)
	}
	if got := metricValue(t, reg, "arca_lb_controller_last_sync_timestamp_seconds", nil); got != float64(syncAt.UnixNano())/1e9 {
		t.Fatalf("last_sync = %v", got)
	}
	if got := metricValue(t, reg, "arca_lb_controller_last_contact_timestamp_seconds", nil); got != float64(contactAt.UnixNano())/1e9 {
		t.Fatalf("last_contact = %v", got)
	}
	if got := metricValue(t, reg, "arca_lb_controller_applied_revision", nil); got != 12 {
		t.Fatalf("applied_revision = %v, want 12", got)
	}
	m.UpdateControllerSync(false, false, time.Time{}, time.Time{}, 12)
	if got := metricValue(t, reg, "arca_lb_controller_connected", nil); got != 0 {
		t.Fatalf("connected after disconnect = %v, want 0", got)
	}
	if got := metricValue(t, reg, "arca_lb_controller_status_fresh", nil); got != 0 {
		t.Fatalf("status_fresh after disconnect = %v, want 0", got)
	}
}
