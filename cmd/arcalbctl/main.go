// Command arcalbctl is a small mTLS management client for the v0.20 Controller.
// It manages DeploymentTargets, LBClusters and VirtualIPs without Kubernetes.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type globalOptions struct {
	endpoint string
	cert     string
	key      string
	ca       string
	timeout  time.Duration
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	var opts globalOptions
	fs := flag.NewFlagSet("arcalbctl", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&opts.endpoint, "endpoint", "", "Controller gRPC endpoint (host:9443)")
	fs.StringVar(&opts.cert, "cert", "", "Client certificate for management mTLS")
	fs.StringVar(&opts.key, "key", "", "Client key for management mTLS")
	fs.StringVar(&opts.ca, "ca", "", "CA bundle for Controller server verification")
	fs.DurationVar(&opts.timeout, "timeout", 10*time.Second, "RPC timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) < 1 {
		return fmt.Errorf("usage: arcalbctl [--endpoint HOST:9443 --cert FILE --key FILE --ca FILE] <config|doctor|target|cluster|vip|snapshot|agent|report|restore>")
	}
	if rest[0] == "config" {
		if len(rest) < 2 || rest[1] != "validate" {
			return fmt.Errorf("usage: arcalbctl config validate --controller-config FILE | --agent-config FILE")
		}
		return cmdConfigValidate(rest[2:])
	}
	if rest[0] == "doctor" {
		return cmdDoctor(opts, rest[1:])
	}
	if opts.endpoint == "" || opts.cert == "" || opts.key == "" || opts.ca == "" {
		return fmt.Errorf("--endpoint, --cert, --key and --ca are required")
	}
	conn, err := dial(opts)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	client := pb.NewManagementServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), opts.timeout)
	defer cancel()

	switch rest[0] {
	case "target":
		if len(rest) < 2 || rest[1] != "upsert" {
			return fmt.Errorf("usage: arcalbctl ... target upsert --name NAME --type BareMetal|VM|Kubernetes [--region REGION]")
		}
		return cmdTargetUpsert(ctx, client, rest[2:])
	case "cluster":
		if len(rest) < 2 {
			return fmt.Errorf("usage: arcalbctl cluster <upsert|delete|list>")
		}
		switch rest[1] {
		case "upsert":
			return cmdClusterUpsert(ctx, client, rest[2:])
		case "delete":
			return cmdClusterDelete(ctx, client, rest[2:])
		case "list":
			return cmdClusterList(ctx, client)
		default:
			return fmt.Errorf("unknown cluster subcommand %q", rest[1])
		}
	case "vip":
		if len(rest) < 2 {
			return fmt.Errorf("usage: arcalbctl vip <upsert|delete|list>")
		}
		switch rest[1] {
		case "upsert":
			return cmdVIPUpsert(ctx, client, rest[2:])
		case "delete":
			return cmdVIPDelete(ctx, client, rest[2:])
		case "list":
			return cmdVIPList(ctx, client, rest[2:])
		default:
			return fmt.Errorf("unknown vip subcommand %q", rest[1])
		}
	case "snapshot":
		if len(rest) < 2 || rest[1] != "get" {
			return fmt.Errorf("usage: arcalbctl ... snapshot get --cluster NAME")
		}
		return cmdSnapshotGet(ctx, client, rest[2:])
	case "agent":
		if len(rest) < 2 {
			return fmt.Errorf("usage: arcalbctl agent <list|register|revoke>")
		}
		switch rest[1] {
		case "list":
			return cmdAgentList(ctx, client)
		case "register":
			return cmdAgentRegister(ctx, client, rest[2:])
		case "revoke":
			return cmdAgentRevoke(ctx, client, rest[2:])
		default:
			return fmt.Errorf("unknown agent subcommand %q", rest[1])
		}
	case "restore":
		if len(rest) < 2 || rest[1] != "reconcile" {
			return fmt.Errorf("usage: arcalbctl ... restore reconcile [--min-revision N]")
		}
		return cmdRestoreReconcile(ctx, client, rest[2:])
	case "report":
		if len(rest) < 2 || rest[1] != "get" {
			return fmt.Errorf("usage: arcalbctl ... report get --uuid UUID")
		}
		return cmdReportGet(ctx, client, rest[2:])
	default:
		return fmt.Errorf("unknown command %q", rest[0])
	}
}

func dial(opts globalOptions) (*grpc.ClientConn, error) {
	cert, err := tls.LoadX509KeyPair(opts.cert, opts.key)
	if err != nil {
		return nil, fmt.Errorf("load client certificate: %w", err)
	}
	caData, err := os.ReadFile(opts.ca)
	if err != nil {
		return nil, fmt.Errorf("read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caData) {
		return nil, fmt.Errorf("parse CA file")
	}
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, MinVersion: tls.VersionTLS12}
	return grpc.NewClient(opts.endpoint, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
}

func printProto(msg proto.Message) error {
	data, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(msg)
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

func cmdTargetUpsert(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("target upsert", flag.ContinueOnError)
	name := fs.String("name", "", "DeploymentTarget name")
	targetType := fs.String("type", "", "Kubernetes, BareMetal or VM")
	region := fs.String("region", "", "Region")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || *targetType == "" {
		return fmt.Errorf("--name and --type are required")
	}
	t, err := parseTargetType(*targetType)
	if err != nil {
		return err
	}
	resp, err := client.UpsertDeploymentTarget(ctx, &pb.UpsertDeploymentTargetRequest{Target: &pb.DeploymentTarget{Name: *name, Type: t, Region: *region}})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func parseTargetType(value string) (pb.DeploymentTargetType, error) {
	switch strings.ToLower(value) {
	case "kubernetes":
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_KUBERNETES, nil
	case "baremetal", "bare-metal", "bare_metal":
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_BARE_METAL, nil
	case "vm":
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_VM, nil
	default:
		return pb.DeploymentTargetType_DEPLOYMENT_TARGET_TYPE_UNSPECIFIED, fmt.Errorf("unsupported target type %q", value)
	}
}

func cmdClusterUpsert(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("cluster upsert", flag.ContinueOnError)
	name := fs.String("name", "", "LBCluster name")
	target := fs.String("target", "", "DeploymentTarget name")
	nodes := fs.String("nodes", "", "Comma-separated node names")
	namespaces := fs.String("allowed-namespaces", "", "Comma-separated allowed namespaces")
	ranges := fs.String("vip-ranges", "", "Comma-separated VIP CIDR ranges")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || *target == "" || *nodes == "" {
		return fmt.Errorf("--name, --target and --nodes are required")
	}
	resp, err := client.UpsertLBCluster(ctx, &pb.UpsertLBClusterRequest{Cluster: &pb.LBClusterConfig{
		Name: *name, TargetRef: *target, Nodes: splitCSV(*nodes),
		AllowedNamespaces: splitCSV(*namespaces), VipRanges: splitCSV(*ranges),
	}})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdClusterDelete(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("cluster delete", flag.ContinueOnError)
	name := fs.String("name", "", "LBCluster name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("--name is required")
	}
	resp, err := client.DeleteLBCluster(ctx, &pb.DeleteLBClusterRequest{Name: *name})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdClusterList(ctx context.Context, client pb.ManagementServiceClient) error {
	resp, err := client.ListLBClusters(ctx, &pb.ListLBClustersRequest{})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdVIPUpsert(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("vip upsert", flag.ContinueOnError)
	namespace := fs.String("namespace", "default", "VirtualIP namespace")
	name := fs.String("name", "", "VirtualIP name")
	cluster := fs.String("cluster", "", "LBCluster name")
	owner := fs.String("owner", "management", "Resource owner used for cross-owner protection")
	address := fs.String("address", "", "VIP address")
	port := fs.Int("port", 0, "VIP port")
	protocol := fs.String("protocol", "TCP", "TCP or UDP")
	encap := fs.String("encap", "GRE4", "GRE4, GRE6, L3DSR, NAT4, NAT6")
	dscp := fs.Int("dscp", 0, "Optional DSCP 1-63")
	backends := fs.String("backends", "", "Comma-separated backends ip[:weight]")
	hcType := fs.String("hc-type", "", "Health check type: http, https, tcp, ping, tls-hello")
	hcPort := fs.Int("hc-port", 0, "Health check port")
	hcPath := fs.String("hc-path", "/", "HTTP health check path")
	hcMethod := fs.String("hc-method", "GET", "HTTP health check method")
	hcHost := fs.String("hc-host", "", "HTTP health check Host header")
	hcInterval := fs.Int("hc-interval", 5, "Health check interval seconds")
	hcTimeout := fs.Int("hc-timeout", 3, "Health check timeout seconds")
	hcRise := fs.Int("hc-rise", 3, "Health check rise count")
	hcFall := fs.Int("hc-fall", 2, "Health check fall count")
	hcCodes := fs.String("hc-expected-codes", "", "Comma-separated HTTP expected codes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" || *cluster == "" || *address == "" || *port <= 0 {
		return fmt.Errorf("--name, --cluster, --address and --port are required")
	}
	backendList, err := parseBackends(*backends)
	if err != nil {
		return err
	}
	vip := &pb.VirtualIPConfig{
		Namespace: *namespace, Name: *name, ClusterRef: *cluster, Owner: *owner,
		Address: *address, Port: int32(*port), Protocol: strings.ToUpper(*protocol), EncapType: strings.ToUpper(*encap),
		Backends: backendList,
	}
	if *dscp > 0 {
		value := uint32(*dscp)
		vip.Dscp = &value
	}
	if *hcType != "" {
		hc := &pb.HealthCheckConfig{
			Type: strings.ToLower(*hcType), IntervalSeconds: int32(*hcInterval), TimeoutSeconds: int32(*hcTimeout),
			RiseCount: int32(*hcRise), FallCount: int32(*hcFall),
		}
		switch hc.Type {
		case "http", "https":
			if *hcPort <= 0 {
				return fmt.Errorf("--hc-port is required for HTTP health checks")
			}
			httpHC := &pb.HTTPHealthCheckConfig{Port: int32(*hcPort), Path: *hcPath, Method: *hcMethod, Host: *hcHost}
			if *hcCodes != "" {
				codes, err := parseInt32CSV(*hcCodes)
				if err != nil {
					return err
				}
				httpHC.ExpectedCodes = codes
			}
			hc.Http = httpHC
		case "tcp", "tls-hello":
			if *hcPort <= 0 {
				return fmt.Errorf("--hc-port is required for TCP/TLS health checks")
			}
			hc.Tcp = &pb.TCPHealthCheckConfig{Port: int32(*hcPort)}
		case "ping":
		default:
			return fmt.Errorf("unsupported --hc-type %q", *hcType)
		}
		vip.HealthCheck = hc
	}
	resp, err := client.UpsertVirtualIP(ctx, &pb.UpsertVirtualIPRequest{Vip: vip})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdVIPDelete(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("vip delete", flag.ContinueOnError)
	namespace := fs.String("namespace", "default", "VirtualIP namespace")
	name := fs.String("name", "", "VirtualIP name")
	owner := fs.String("owner", "management", "Resource owner used for cross-owner protection")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("--name is required")
	}
	resp, err := client.DeleteVirtualIP(ctx, &pb.DeleteVirtualIPRequest{Namespace: *namespace, Name: *name, Owner: *owner})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdVIPList(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("vip list", flag.ContinueOnError)
	cluster := fs.String("cluster", "", "Optional LBCluster filter")
	status := fs.Bool("status", false, "Include desired/applied revisions and NACK reasons per VirtualIP")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*status {
		resp, err := client.ListVirtualIPs(ctx, &pb.ListVirtualIPsRequest{ClusterRef: *cluster})
		if err != nil {
			return err
		}
		return printProto(resp)
	}
	state, err := loadControllerState(ctx, client, *cluster)
	if err != nil {
		return err
	}
	for clusterName, err := range state.clusterErrs {
		if clusterHasVIPs(state.vips, clusterName) {
			return fmt.Errorf("load snapshot for cluster %s: %w", clusterName, err)
		}
	}
	vips := buildDoctorVIPs(state)
	data, err := json.MarshalIndent(map[string]any{"vips": vips}, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

func cmdSnapshotGet(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("snapshot get", flag.ContinueOnError)
	cluster := fs.String("cluster", "", "LBCluster name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *cluster == "" {
		return fmt.Errorf("--cluster is required")
	}
	resp, err := client.GetSnapshot(ctx, &pb.GetSnapshotRequest{ClusterRef: *cluster})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdAgentList(ctx context.Context, client pb.ManagementServiceClient) error {
	resp, err := client.ListAgentRegistrations(ctx, &pb.ListAgentRegistrationsRequest{})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdAgentRegister(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("agent register", flag.ContinueOnError)
	uuid := fs.String("uuid", "", "Agent UUID")
	target := fs.String("target", "", "DeploymentTarget name")
	cluster := fs.String("cluster", "", "LBCluster name")
	node := fs.String("node", "", "Node name")
	identity := fs.String("identity", "", "mTLS identity (URI/DNS/CN)")
	version := fs.String("version", "0.20.0", "Agent version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *uuid == "" || *target == "" || *cluster == "" || *node == "" || *identity == "" {
		return fmt.Errorf("--uuid, --target, --cluster, --node and --identity are required")
	}
	resp, err := client.UpsertAgentRegistration(ctx, &pb.UpsertAgentRegistrationRequest{Agent: &pb.AgentRegistration{
		AgentUuid: *uuid, TargetRef: *target, ClusterRef: *cluster, NodeName: *node, AuthIdentity: *identity, Version: *version,
	}})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdAgentRevoke(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("agent revoke", flag.ContinueOnError)
	uuid := fs.String("uuid", "", "Agent UUID")
	reason := fs.String("reason", "", "Revocation reason")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *uuid == "" {
		return fmt.Errorf("--uuid is required")
	}
	resp, err := client.RevokeAgentRegistration(ctx, &pb.RevokeAgentRegistrationRequest{AgentUuid: *uuid, Reason: *reason})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdRestoreReconcile(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("restore reconcile", flag.ContinueOnError)
	minRevision := fs.Int64("min-revision", 0, "Minimum observed running revision to fence")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *minRevision < 0 {
		return fmt.Errorf("--min-revision must be non-negative")
	}
	resp, err := client.ReconcileRestore(ctx, &pb.ReconcileRestoreRequest{MinimumRevision: *minRevision})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func cmdReportGet(ctx context.Context, client pb.ManagementServiceClient, args []string) error {
	fs := flag.NewFlagSet("report get", flag.ContinueOnError)
	uuid := fs.String("uuid", "", "Agent UUID")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *uuid == "" {
		return fmt.Errorf("--uuid is required")
	}
	resp, err := client.GetAgentReport(ctx, &pb.GetAgentReportRequest{AgentUuid: *uuid})
	if err != nil {
		return err
	}
	return printProto(resp)
}

func splitCSV(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func parseBackends(value string) ([]*pb.BackendConfig, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	parts := splitCSV(value)
	out := make([]*pb.BackendConfig, 0, len(parts))
	for _, part := range parts {
		address := part
		weight := 1
		switch {
		case strings.HasPrefix(part, "["):
			end := strings.Index(part, "]")
			if end < 0 {
				return nil, fmt.Errorf("invalid bracketed IPv6 backend %q", part)
			}
			address = part[1:end]
			rest := part[end+1:]
			if rest != "" {
				if !strings.HasPrefix(rest, ":") {
					return nil, fmt.Errorf("invalid backend %q: expected [address]:weight", part)
				}
				parsed, err := strconv.Atoi(strings.TrimPrefix(rest, ":"))
				if err != nil {
					return nil, fmt.Errorf("invalid backend weight in %q", part)
				}
				weight = parsed
			}
		case strings.Count(part, ":") == 1:
			pieces := strings.SplitN(part, ":", 2)
			address = pieces[0]
			parsed, err := strconv.Atoi(pieces[1])
			if err != nil {
				return nil, fmt.Errorf("invalid backend weight in %q", part)
			}
			weight = parsed
		}
		if _, err := netip.ParseAddr(address); err != nil {
			return nil, fmt.Errorf("invalid backend address %q", address)
		}
		if weight < 1 || weight > 100 {
			return nil, fmt.Errorf("backend weight for %q must be 1-100", part)
		}
		out = append(out, &pb.BackendConfig{Address: address, Weight: int32(weight)})
	}
	return out, nil
}

func parseInt32CSV(value string) ([]int32, error) {
	parts := splitCSV(value)
	out := make([]int32, 0, len(parts))
	for _, part := range parts {
		parsed, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("invalid integer %q", part)
		}
		out = append(out, int32(parsed))
	}
	return out, nil
}
