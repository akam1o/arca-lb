package stateless

import (
	"fmt"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	vipvalidation "github.com/akam1o/arca-lb/internal/virtualip/validation"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SnapshotToVirtualIPs converts a Controller snapshot into validated VirtualIPs.
func SnapshotToVirtualIPs(snapshot *pb.ConfigSnapshot) ([]*v1alpha1.VirtualIP, error) {
	if snapshot == nil {
		return nil, fmt.Errorf("snapshot is required")
	}
	out := make([]*v1alpha1.VirtualIP, 0, len(snapshot.GetVips()))
	seen := make(map[string]struct{}, len(snapshot.GetVips()))
	for _, raw := range snapshot.GetVips() {
		vip, err := protoToVirtualIP(raw, snapshot.GetRevision())
		if err != nil {
			return nil, err
		}
		key := vip.Namespace + "/" + vip.Name
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("snapshot contains duplicate VirtualIP %s", key)
		}
		seen[key] = struct{}{}
		out = append(out, vip)
	}
	return out, nil
}

func protoToVirtualIP(raw *pb.VirtualIPConfig, revision int64) (*v1alpha1.VirtualIP, error) {
	if raw == nil {
		return nil, fmt.Errorf("snapshot contains nil VirtualIP")
	}
	if raw.GetName() == "" {
		return nil, fmt.Errorf("snapshot VirtualIP has empty name")
	}
	namespace := raw.GetNamespace()
	if namespace == "" {
		namespace = "default"
	}
	clusterRef := raw.GetClusterRef()
	if clusterRef == "" {
		clusterRef = v1alpha1.DefaultLBClusterName
	}
	spec := v1alpha1.VirtualIPSpec{
		ClusterRef: clusterRef,
		Address:    raw.GetAddress(),
		Port:       int(raw.GetPort()),
		Protocol:   v1alpha1.Protocol(raw.GetProtocol()),
		EncapType:  v1alpha1.EncapType(raw.GetEncapType()),
	}
	if raw.Dscp != nil {
		dscp := uint8(raw.GetDscp())
		spec.DSCP = &dscp
	}
	for _, be := range raw.GetBackends() {
		spec.Backends = append(spec.Backends, v1alpha1.BackendSpec{
			Address:        be.GetAddress(),
			MonitorAddress: be.GetMonitorAddress(),
			Weight:         int(be.GetWeight()),
		})
	}
	if hc := raw.GetHealthCheck(); hc != nil {
		spec.HealthCheck = &v1alpha1.HealthCheckSpec{
			Type:            v1alpha1.HCType(hc.GetType()),
			IntervalSeconds: int(hc.GetIntervalSeconds()),
			TimeoutSeconds:  int(hc.GetTimeoutSeconds()),
			RiseCount:       int(hc.GetRiseCount()),
			FallCount:       int(hc.GetFallCount()),
		}
		if httpHC := hc.GetHttp(); httpHC != nil {
			spec.HealthCheck.HTTP = &v1alpha1.HTTPHealthCheck{
				Port:          int(httpHC.GetPort()),
				Path:          httpHC.GetPath(),
				Method:        httpHC.GetMethod(),
				Host:          httpHC.GetHost(),
				Headers:       httpHC.GetHeaders(),
				ExpectedCodes: intSlice(httpHC.GetExpectedCodes()),
				SkipTLSVerify: httpHC.GetSkipTlsVerify(),
			}
		}
		if tcpHC := hc.GetTcp(); tcpHC != nil {
			spec.HealthCheck.TCP = &v1alpha1.TCPHealthCheck{
				Port:             int(tcpHC.GetPort()),
				Send:             tcpHC.GetSend(),
				ExpectedResponse: tcpHC.GetExpectedResponse(),
			}
		}
	}
	vip := &v1alpha1.VirtualIP{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  namespace,
			Name:       raw.GetName(),
			Generation: revision,
		},
		Spec: spec,
	}
	if err := vipvalidation.Validate(vip); err != nil {
		return nil, fmt.Errorf("invalid VirtualIP %s/%s in snapshot: %w", namespace, raw.GetName(), err)
	}
	return vip, nil
}

func intSlice(values []int32) []int {
	out := make([]int, 0, len(values))
	for _, value := range values {
		out = append(out, int(value))
	}
	return out
}

// DeltaToChanges converts a Controller delta into validated VirtualIP upserts
// and deletion references.
func DeltaToChanges(delta *pb.ConfigDelta) ([]*v1alpha1.VirtualIP, []VIPRef, error) {
	if delta == nil {
		return nil, nil, fmt.Errorf("delta is required")
	}
	upserts := make([]*v1alpha1.VirtualIP, 0, len(delta.GetUpsertVips()))
	for _, raw := range delta.GetUpsertVips() {
		vip, err := protoToVirtualIP(raw, delta.GetRevision())
		if err != nil {
			return nil, nil, err
		}
		upserts = append(upserts, vip)
	}
	deletes := make([]VIPRef, 0, len(delta.GetDeleteVips()))
	for _, raw := range delta.GetDeleteVips() {
		if raw == nil || raw.GetName() == "" {
			return nil, nil, fmt.Errorf("delta delete reference has empty name")
		}
		namespace := raw.GetNamespace()
		if namespace == "" {
			namespace = "default"
		}
		deletes = append(deletes, VIPRef{Namespace: namespace, Name: raw.GetName()})
	}
	return upserts, deletes, nil
}
