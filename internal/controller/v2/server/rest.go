package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/controller/store"
	"github.com/akam1o/arca-lb/internal/controller/v2/config"
	vipvalidation "github.com/akam1o/arca-lb/internal/virtualip/validation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const restMaxBodyBytes = 1 << 20

// RESTServer serves the authenticated Controller REST API over HTTPS with
// mutual TLS. It shares the Controller store and placement/ownership logic
// with the gRPC ManagementService.
type RESTServer struct {
	server     *Server
	cfg        config.RESTConfig
	logger     *slog.Logger
	httpServer *http.Server
	listener   net.Listener
	tlsConfig  *tls.Config
	allowedIDs map[string]struct{}
}

// NewRESTServer creates the REST server when rest.listenAddress is set.
func NewRESTServer(cfg *config.Config, srv *Server, logger *slog.Logger) (*RESTServer, error) {
	if cfg == nil || srv == nil {
		return nil, fmt.Errorf("config and server are required")
	}
	if strings.TrimSpace(cfg.REST.ListenAddress) == "" {
		return nil, nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	tlsConfig, err := loadServerTLSConfig(cfg.GRPC)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(cfg.REST.AllowedIdentities))
	for _, identity := range cfg.REST.AllowedIdentities {
		if identity = strings.TrimSpace(identity); identity != "" {
			allowed[identity] = struct{}{}
		}
	}
	r := &RESTServer{
		server:     srv,
		cfg:        cfg.REST,
		logger:     logger.With("component", "controller-rest"),
		tlsConfig:  tlsConfig,
		allowedIDs: allowed,
	}
	r.httpServer = &http.Server{
		Handler:           r.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return r, nil
}

// Start listens on the configured REST address and serves HTTPS.
func (r *RESTServer) Start() error {
	listener, err := net.Listen("tcp", r.cfg.ListenAddress)
	if err != nil {
		return fmt.Errorf("failed to listen on REST address %s: %w", r.cfg.ListenAddress, err)
	}
	r.listener = listener
	return r.Serve(listener)
}

// Serve serves the REST API on an existing listener.
func (r *RESTServer) Serve(listener net.Listener) error {
	r.listener = listener
	tlsListener := tls.NewListener(listener, r.tlsConfig)
	err := r.httpServer.Serve(tlsListener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Stop gracefully shuts down the REST server.
func (r *RESTServer) Stop(ctx context.Context) error {
	if r == nil || r.httpServer == nil {
		return nil
	}
	return r.httpServer.Shutdown(ctx)
}

// Addr returns the bound listener address after Start/Serve.
func (r *RESTServer) Addr() string {
	if r == nil || r.listener == nil {
		return ""
	}
	return r.listener.Addr().String()
}

type restIdentityHandler func(w http.ResponseWriter, r *http.Request, identity, owner string)

func (r *RESTServer) authenticate(next restIdentityHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.TLS == nil || len(req.TLS.VerifiedChains) == 0 || len(req.TLS.VerifiedChains[0]) == 0 {
			writeRESTError(w, http.StatusUnauthorized, "client certificate is required")
			return
		}
		identity := certificateIdentity(req.TLS.VerifiedChains[0][0])
		if identity == "" {
			writeRESTError(w, http.StatusUnauthorized, "client certificate has no identity")
			return
		}
		if len(r.allowedIDs) > 0 {
			if _, ok := r.allowedIDs[identity]; !ok {
				writeRESTError(w, http.StatusForbidden, fmt.Sprintf("identity %q is not allowed to use the REST API", identity))
				return
			}
		}
		next(w, req, identity, "rest:"+identity)
	}
}

func (r *RESTServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "healthy"})
	})
	mux.HandleFunc("GET /readyz", r.handleReady)
	mux.HandleFunc("GET /api/v1/revision", r.authenticate(r.handleRevision))
	mux.HandleFunc("GET /api/v1/vips", r.authenticate(r.handleListVIPs))
	mux.HandleFunc("POST /api/v1/vips", r.authenticate(r.handleCreateVIP))
	mux.HandleFunc("GET /api/v1/vips/{namespace}/{name}", r.authenticate(r.handleGetVIP))
	mux.HandleFunc("PUT /api/v1/vips/{namespace}/{name}", r.authenticate(r.handleUpdateVIP))
	mux.HandleFunc("DELETE /api/v1/vips/{namespace}/{name}", r.authenticate(r.handleDeleteVIP))
	mux.HandleFunc("GET /api/v1/vips/{namespace}/{name}/status", r.authenticate(r.handleGetVIPStatus))
	return mux
}

func (r *RESTServer) handleReady(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), 3*time.Second)
	defer cancel()
	if _, err := r.server.store.GetRevision(ctx); err != nil {
		writeRESTError(w, http.StatusServiceUnavailable, "storage unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready"})
}

func (r *RESTServer) handleRevision(w http.ResponseWriter, req *http.Request, _, _ string) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	revision, err := r.server.store.GetRevision(ctx)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revision": revision})
}

type restMetadata struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace"`
	Generation      int64             `json:"generation,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
}

type restVIPResponse struct {
	APIVersion string                 `json:"apiVersion"`
	Kind       string                 `json:"kind"`
	Metadata   restMetadata           `json:"metadata"`
	Spec       v1alpha1.VirtualIPSpec `json:"spec"`
	Status     restVIPStatus          `json:"status"`
	Owner      string                 `json:"owner"`
	Revision   int64                  `json:"revision"`
}

type restVIPStatus struct {
	ObservedGeneration int64                    `json:"observedGeneration"`
	HealthyBackends    int                      `json:"healthyBackends"`
	TotalBackends      int                      `json:"totalBackends"`
	Backends           []v1alpha1.BackendStatus `json:"backends,omitempty"`
	Conditions         []metav1.Condition       `json:"conditions,omitempty"`
	Ready              bool                     `json:"ready"`
	Agents             []restAgentStatus        `json:"agents,omitempty"`
}

type restAgentStatus struct {
	AgentUUID        string `json:"agentUuid"`
	TargetRef        string `json:"targetRef"`
	NodeName         string `json:"nodeName"`
	Revision         int64  `json:"revision"`
	Status           string `json:"status"`
	Error            string `json:"error,omitempty"`
	Fresh            bool   `json:"fresh"`
	LastSyncTime     string `json:"lastSyncTime,omitempty"`
	LastHeartbeat    string `json:"lastHeartbeatTime,omitempty"`
	StatusAgeSeconds int64  `json:"statusAgeSeconds"`
}

type restRequestMetadata struct {
	Name            string             `json:"name"`
	Namespace       string             `json:"namespace"`
	ResourceVersion string             `json:"resourceVersion"`
	Annotations     *map[string]string `json:"annotations"`
}

type restVIPRequest struct {
	APIVersion string                  `json:"apiVersion"`
	Kind       string                  `json:"kind"`
	Metadata   *restRequestMetadata    `json:"metadata"`
	Spec       *v1alpha1.VirtualIPSpec `json:"spec"`
}

func decodeRESTVIPRequest(w http.ResponseWriter, req *http.Request) (*restVIPRequest, bool) {
	body := http.MaxBytesReader(w, req.Body, restMaxBodyBytes)
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeRESTError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeRESTError(w, http.StatusBadRequest, "failed to read request body")
		}
		return nil, false
	}
	var parsed restVIPRequest
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&parsed); err != nil {
		writeRESTError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return nil, false
	}
	if parsed.Spec == nil {
		writeRESTError(w, http.StatusBadRequest, "spec is required")
		return nil, false
	}
	return &parsed, true
}

func (r *RESTServer) vipStoreFromRequest(parsed *restVIPRequest, namespace, name, owner string) (store.VirtualIP, error) {
	ns := namespace
	if ns == "" && parsed.Metadata != nil {
		ns = parsed.Metadata.Namespace
	}
	if ns == "" {
		ns = "default"
	}
	if name == "" && parsed.Metadata != nil {
		name = parsed.Metadata.Name
	}
	if name == "" {
		return store.VirtualIP{}, fmt.Errorf("metadata.name is required")
	}
	if parsed.Metadata != nil && parsed.Metadata.Name != "" && name != "" && parsed.Metadata.Name != name {
		return store.VirtualIP{}, fmt.Errorf("metadata.name does not match request path")
	}
	if parsed.Metadata != nil && parsed.Metadata.Namespace != "" && namespace != "" && parsed.Metadata.Namespace != namespace {
		return store.VirtualIP{}, fmt.Errorf("metadata.namespace does not match request path")
	}
	spec := *parsed.Spec.DeepCopy()
	spec.ClusterRef = store.EffectiveClusterRef(spec.ClusterRef)
	vip := store.VirtualIP{
		Namespace:  ns,
		Name:       name,
		ClusterRef: spec.ClusterRef,
		Owner:      owner,
		Spec:       spec,
	}
	if parsed.Metadata != nil && parsed.Metadata.Annotations != nil {
		vip.Annotations = cloneStringMap(*parsed.Metadata.Annotations)
	}
	if err := vipvalidation.ValidateSpec(&vip.Spec); err != nil {
		return store.VirtualIP{}, fmt.Errorf("invalid VirtualIP %s/%s: %w", ns, name, err)
	}
	return vip, nil
}

func (r *RESTServer) vipTargetAllowed(ctx context.Context, identity string, vip store.VirtualIP) (bool, error) {
	if !r.server.targetPolicyEnabled {
		return true, nil
	}
	cluster, err := r.server.store.GetCluster(ctx, store.EffectiveClusterRef(vip.ClusterRef))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return r.server.targetAllowed(identity, cluster.TargetRef), nil
}

func (r *RESTServer) authorizeVIPTarget(ctx context.Context, identity string, vip store.VirtualIP) error {
	if !r.server.targetPolicyEnabled {
		return nil
	}
	cluster, err := r.server.store.GetCluster(ctx, store.EffectiveClusterRef(vip.ClusterRef))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return mapStoreError(err)
	}
	return r.server.authorizeTarget(identity, cluster.TargetRef)
}

func (r *RESTServer) handleListVIPs(w http.ResponseWriter, req *http.Request, identity, _ string) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	vips, err := r.server.store.ListVIPs(ctx)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	revision, err := r.server.store.GetRevision(ctx)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	clusterFilter := strings.TrimSpace(req.URL.Query().Get("cluster_ref"))
	items := make([]restVIPResponse, 0, len(vips))
	for _, vip := range vips {
		if clusterFilter != "" && store.EffectiveClusterRef(vip.ClusterRef) != clusterFilter {
			continue
		}
		allowed, err := r.vipTargetAllowed(ctx, identity, vip)
		if err != nil {
			writeRESTStoreError(w, err)
			return
		}
		if !allowed {
			continue
		}
		resp, err := r.buildVIPResponse(ctx, vip, revision)
		if err != nil {
			writeRESTStoreError(w, err)
			return
		}
		items = append(items, resp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items), "revision": revision})
}

func (r *RESTServer) handleGetVIP(w http.ResponseWriter, req *http.Request, identity, _ string) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	vip, err := r.server.store.GetVIP(ctx, req.PathValue("namespace"), req.PathValue("name"))
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	if err := r.authorizeVIPTarget(ctx, identity, *vip); err != nil {
		writeRESTRPCError(w, err)
		return
	}
	revision, err := r.server.store.GetRevision(ctx)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	resp, err := r.buildVIPResponse(ctx, *vip, revision)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (r *RESTServer) handleGetVIPStatus(w http.ResponseWriter, req *http.Request, identity, _ string) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	vip, err := r.server.store.GetVIP(ctx, req.PathValue("namespace"), req.PathValue("name"))
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	if err := r.authorizeVIPTarget(ctx, identity, *vip); err != nil {
		writeRESTRPCError(w, err)
		return
	}
	revision, err := r.server.store.GetRevision(ctx)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	resp, err := r.buildVIPResponse(ctx, *vip, revision)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"namespace":   vip.Namespace,
		"name":        vip.Name,
		"cluster_ref": store.EffectiveClusterRef(vip.ClusterRef),
		"owner":       vip.Owner,
		"revision":    revision,
		"metadata":    resp.Metadata,
		"status":      resp.Status,
	})
}

func (r *RESTServer) handleCreateVIP(w http.ResponseWriter, req *http.Request, identity, owner string) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	parsed, ok := decodeRESTVIPRequest(w, req)
	if !ok {
		return
	}
	vip, err := r.vipStoreFromRequest(parsed, "", "", owner)
	if err != nil {
		writeRESTError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := r.authorizeVIPTarget(ctx, identity, vip); err != nil {
		writeRESTRPCError(w, err)
		return
	}
	idempotencyKey := strings.TrimSpace(req.Header.Get("Idempotency-Key"))
	var result store.CommitResult
	for attempt := 0; attempt < 8; attempt++ {
		existing, err := r.server.store.GetVIP(ctx, vip.Namespace, vip.Name)
		if err == nil {
			if existing.Owner != "" && existing.Owner != owner {
				writeRESTError(w, http.StatusForbidden, fmt.Sprintf("VirtualIP %s/%s is owned by %q, not %q", vip.Namespace, vip.Name, existing.Owner, owner))
				return
			}
			if store.EffectiveClusterRef(existing.ClusterRef) != store.EffectiveClusterRef(vip.ClusterRef) || !reflect.DeepEqual(existing.Spec, vip.Spec) || !reflect.DeepEqual(existing.Annotations, vip.Annotations) {
				writeRESTError(w, http.StatusConflict, fmt.Sprintf("VirtualIP %s/%s already exists with different configuration", vip.Namespace, vip.Name))
				return
			}
			revision, err := r.server.store.GetRevision(ctx)
			if err != nil {
				writeRESTStoreError(w, err)
				return
			}
			resp, err := r.buildVIPResponse(ctx, *existing, revision)
			if err != nil {
				writeRESTStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			writeRESTStoreError(w, err)
			return
		}
		revision, err := r.server.store.GetRevision(ctx)
		if err != nil {
			writeRESTStoreError(w, err)
			return
		}
		expected := revision
		result, err = r.server.upsertVirtualIPOwned(ctx, identity, vip, &expected, idempotencyKey)
		if err == nil {
			break
		}
		if isRevisionConflict(err) {
			continue
		}
		writeRESTRPCError(w, err)
		return
	}
	if !result.Changed && !result.Idempotent && result.Revision == 0 {
		writeRESTError(w, http.StatusConflict, "conflict: concurrent VirtualIP creation")
		return
	}
	stored, err := r.server.store.GetVIP(ctx, vip.Namespace, vip.Name)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	resp, err := r.buildVIPResponse(ctx, *stored, result.Revision)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	code := http.StatusCreated
	if result.Idempotent || !result.Changed {
		code = http.StatusOK
	}
	writeJSON(w, code, resp)
}

func (r *RESTServer) handleUpdateVIP(w http.ResponseWriter, req *http.Request, identity, owner string) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	parsed, ok := decodeRESTVIPRequest(w, req)
	if !ok {
		return
	}
	namespace := req.PathValue("namespace")
	name := req.PathValue("name")
	vip, err := r.vipStoreFromRequest(parsed, namespace, name, owner)
	if err != nil {
		writeRESTError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, err := r.server.store.GetVIP(ctx, namespace, name)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	if existing.Owner != "" && existing.Owner != owner {
		writeRESTError(w, http.StatusForbidden, fmt.Sprintf("VirtualIP %s/%s is owned by %q, not %q", namespace, name, existing.Owner, owner))
		return
	}
	if err := r.authorizeVIPTarget(ctx, identity, *existing); err != nil {
		writeRESTRPCError(w, err)
		return
	}
	if parsed.Metadata == nil || parsed.Metadata.Annotations == nil {
		vip.Annotations = cloneStringMap(existing.Annotations)
	}
	var expected *int64
	if parsed.Metadata != nil && strings.TrimSpace(parsed.Metadata.ResourceVersion) != "" {
		parsedRev, err := strconv.ParseInt(strings.TrimSpace(parsed.Metadata.ResourceVersion), 10, 64)
		if err != nil || parsedRev < 0 {
			writeRESTError(w, http.StatusBadRequest, "metadata.resourceVersion must be a non-negative integer")
			return
		}
		expected = &parsedRev
	} else if ifMatch := strings.Trim(strings.TrimSpace(req.Header.Get("If-Match")), `"`); ifMatch != "" {
		parsedRev, err := strconv.ParseInt(ifMatch, 10, 64)
		if err != nil || parsedRev < 0 {
			writeRESTError(w, http.StatusBadRequest, "If-Match must be a non-negative revision")
			return
		}
		expected = &parsedRev
	}
	idempotencyKey := strings.TrimSpace(req.Header.Get("Idempotency-Key"))
	result, err := r.server.upsertVirtualIPOwned(ctx, identity, vip, expected, idempotencyKey)
	if err != nil {
		writeRESTRPCError(w, err)
		return
	}
	stored, err := r.server.store.GetVIP(ctx, namespace, name)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	resp, err := r.buildVIPResponse(ctx, *stored, result.Revision)
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (r *RESTServer) handleDeleteVIP(w http.ResponseWriter, req *http.Request, identity, owner string) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	namespace := req.PathValue("namespace")
	name := req.PathValue("name")
	existing, err := r.server.store.GetVIP(ctx, namespace, name)
	if errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeRESTStoreError(w, err)
		return
	}
	if existing.Owner != "" && existing.Owner != owner {
		writeRESTError(w, http.StatusForbidden, fmt.Sprintf("VirtualIP %s/%s is owned by %q, not %q", namespace, name, existing.Owner, owner))
		return
	}
	if err := r.authorizeVIPTarget(ctx, identity, *existing); err != nil {
		writeRESTRPCError(w, err)
		return
	}
	var expected *int64
	if ifMatch := strings.Trim(strings.TrimSpace(req.Header.Get("If-Match")), `"`); ifMatch != "" {
		parsedRev, err := strconv.ParseInt(ifMatch, 10, 64)
		if err != nil || parsedRev < 0 {
			writeRESTError(w, http.StatusBadRequest, "If-Match must be a non-negative revision")
			return
		}
		expected = &parsedRev
	}
	idempotencyKey := strings.TrimSpace(req.Header.Get("Idempotency-Key"))
	if _, err := r.server.deleteVirtualIPOwned(ctx, identity, namespace, name, owner, expected, idempotencyKey); err != nil {
		writeRESTRPCError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (r *RESTServer) buildVIPResponse(ctx context.Context, vip store.VirtualIP, currentRevision int64) (restVIPResponse, error) {
	agents, err := r.server.store.ListAgents(ctx)
	if err != nil {
		return restVIPResponse{}, err
	}
	clusterRef := store.EffectiveClusterRef(vip.ClusterRef)
	type agentObservation struct {
		entry          restAgentStatus
		hasReport      bool
		reportRevision int64
		fresh          bool
		status         string
	}
	observations := make([]agentObservation, 0)
	minReportRevision := int64(-1)
	for _, agent := range agents {
		if agent.ClusterRef != clusterRef {
			continue
		}
		entry := restAgentStatus{
			AgentUUID: agent.AgentUUID,
			TargetRef: agent.TargetRef,
			NodeName:  agent.NodeName,
			Status:    "UNKNOWN",
		}
		observation := agentObservation{entry: entry}
		report, err := r.server.store.GetAgentReport(ctx, agent.AgentUUID)
		if err == nil {
			protoReport := r.server.reportToProto(*report)
			observation.hasReport = true
			observation.reportRevision = protoReport.GetRevision()
			observation.fresh = protoReport.GetFresh()
			observation.status = protoReport.GetStatus().String()
			entry.Revision = observation.reportRevision
			entry.Status = observation.status
			entry.Error = protoReport.GetError()
			entry.Fresh = observation.fresh
			entry.StatusAgeSeconds = protoReport.GetStatusAgeSeconds()
			if protoReport.GetLastSyncUnixNano() > 0 {
				entry.LastSyncTime = time.Unix(0, protoReport.GetLastSyncUnixNano()).UTC().Format(time.RFC3339Nano)
			}
			if protoReport.GetLastHeartbeatUnixNano() > 0 {
				entry.LastHeartbeat = time.Unix(0, protoReport.GetLastHeartbeatUnixNano()).UTC().Format(time.RFC3339Nano)
			}
			if minReportRevision < 0 || observation.reportRevision < minReportRevision {
				minReportRevision = observation.reportRevision
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return restVIPResponse{}, err
		}
		observation.entry = entry
		observations = append(observations, observation)
	}

	haveAgent := len(observations) > 0
	vipRevision := currentRevision
	historyKnown := true
	if haveAgent && minReportRevision >= 0 {
		scanFrom := minReportRevision
		if scanFrom > currentRevision {
			scanFrom = currentRevision
		}
		vipRevision = scanFrom
		if scanFrom < currentRevision {
			records, err := store.ChangesSince(ctx, r.server.store, scanFrom, 200)
			if err != nil {
				if errors.Is(err, store.ErrHistoryLost) {
					historyKnown = false
					vipRevision = currentRevision
				} else {
					return restVIPResponse{}, err
				}
			} else {
				for _, record := range records {
					if changeAffectsVIP(record.Changes, vip.Namespace, vip.Name) {
						vipRevision = record.Revision
					}
				}
			}
		}
	}

	allSynced := haveAgent
	anyFailed := false
	anyStale := false
	observedGeneration := vipRevision
	if !historyKnown {
		observedGeneration = currentRevision
	}
	if !haveAgent {
		observedGeneration = 0
	}
	for i := range observations {
		observation := &observations[i]
		if !observation.hasReport {
			allSynced = false
			observedGeneration = 0
			continue
		}
		applied := observation.status == "APPLY_STATUS_APPLIED"
		covers := !historyKnown || observation.reportRevision >= vipRevision
		if !applied || !observation.fresh || !covers {
			allSynced = false
		}
		if observation.status == "APPLY_STATUS_FAILED" {
			anyFailed = true
		}
		if !observation.fresh {
			anyStale = true
		}
		if historyKnown {
			rev := observation.reportRevision
			if rev > vipRevision {
				rev = vipRevision
			}
			if rev < observedGeneration {
				observedGeneration = rev
			}
		}
	}

	totalBackends := len(vip.Spec.Backends)
	readyStatus := metav1.ConditionTrue
	readyReason := "Configured"
	readyMessage := fmt.Sprintf("%d backends configured", totalBackends)
	if totalBackends == 0 {
		readyStatus = metav1.ConditionFalse
		readyReason = "NoBackends"
		readyMessage = "No backends configured"
	}
	syncStatus := metav1.ConditionTrue
	syncReason := "Synced"
	syncMessage := "all cluster Agents applied the current configuration"
	if !allSynced {
		syncStatus = metav1.ConditionFalse
		switch {
		case !haveAgent:
			syncReason = "NoAgents"
			syncMessage = "no Agents are registered for the cluster"
		case anyFailed:
			syncReason = "ApplyFailed"
			syncMessage = "one or more Agents failed to apply configuration"
		case anyStale:
			syncStatus = metav1.ConditionUnknown
			syncReason = "AgentStatusExpired"
			syncMessage = "one or more Agent reports are stale"
		default:
			syncReason = "Pending"
			syncMessage = "waiting for cluster Agents to apply configuration"
		}
	}
	healthy := 0
	if readyStatus == metav1.ConditionTrue && allSynced {
		healthy = totalBackends
	}
	now := metav1.NewTime(time.Now().UTC())
	conditions := []metav1.Condition{
		{Type: "Ready", Status: readyStatus, Reason: readyReason, Message: readyMessage, ObservedGeneration: vipRevision, LastTransitionTime: now},
		{Type: "Serving", Status: syncStatus, Reason: syncReason, Message: syncMessage, ObservedGeneration: vipRevision, LastTransitionTime: now},
		{Type: "RouteAdvertised", Status: syncStatus, Reason: syncReason, Message: syncMessage, ObservedGeneration: vipRevision, LastTransitionTime: now},
		{Type: "DataPlaneReady", Status: syncStatus, Reason: syncReason, Message: syncMessage, ObservedGeneration: vipRevision, LastTransitionTime: now},
	}
	backends := make([]v1alpha1.BackendStatus, 0, len(vip.Spec.Backends))
	for _, be := range vip.Spec.Backends {
		backends = append(backends, v1alpha1.BackendStatus{Address: be.Address, Healthy: readyStatus == metav1.ConditionTrue && allSynced})
	}
	entries := make([]restAgentStatus, 0, len(observations))
	for i := range observations {
		entries = append(entries, observations[i].entry)
	}
	return restVIPResponse{
		APIVersion: "arca.io/v1alpha1",
		Kind:       "VirtualIP",
		Metadata: restMetadata{
			Name:            vip.Name,
			Namespace:       vip.Namespace,
			Generation:      vipRevision,
			ResourceVersion: strconv.FormatInt(currentRevision, 10),
			Annotations:     cloneStringMap(vip.Annotations),
		},
		Spec:     *vip.Spec.DeepCopy(),
		Owner:    vip.Owner,
		Revision: currentRevision,
		Status: restVIPStatus{
			ObservedGeneration: observedGeneration,
			HealthyBackends:    healthy,
			TotalBackends:      totalBackends,
			Backends:           backends,
			Conditions:         conditions,
			Ready:              readyStatus == metav1.ConditionTrue && allSynced,
			Agents:             entries,
		},
	}, nil
}

func changeAffectsVIP(changes store.ChangeSet, namespace, name string) bool {
	// Target and LBCluster changes force a full snapshot for every cluster.
	if len(changes.TargetsPut) > 0 || len(changes.TargetsDelete) > 0 ||
		len(changes.ClustersPut) > 0 || len(changes.ClustersDelete) > 0 {
		return true
	}
	for _, put := range changes.VIPsPut {
		if put.Namespace == namespace && put.Name == name {
			return true
		}
	}
	for _, key := range changes.VIPsDelete {
		if key.Namespace == namespace && key.Name == name {
			return true
		}
	}
	return false
}
func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func writeRESTError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]any{"error": message})
}

func writeRESTStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeRESTError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrConflict):
		writeRESTError(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeRESTError(w, http.StatusBadRequest, err.Error())
	default:
		writeRESTError(w, http.StatusInternalServerError, err.Error())
	}
}

func writeRESTRPCError(w http.ResponseWriter, err error) {
	st, ok := status.FromError(err)
	if !ok {
		writeRESTStoreError(w, err)
		return
	}
	switch st.Code() {
	case codes.InvalidArgument:
		writeRESTError(w, http.StatusBadRequest, st.Message())
	case codes.PermissionDenied:
		writeRESTError(w, http.StatusForbidden, st.Message())
	case codes.NotFound:
		writeRESTError(w, http.StatusNotFound, st.Message())
	case codes.FailedPrecondition, codes.AlreadyExists:
		writeRESTError(w, http.StatusConflict, st.Message())
	case codes.Unauthenticated:
		writeRESTError(w, http.StatusUnauthorized, st.Message())
	case codes.Unavailable:
		writeRESTError(w, http.StatusServiceUnavailable, st.Message())
	default:
		writeRESTError(w, http.StatusInternalServerError, st.Message())
	}
}
