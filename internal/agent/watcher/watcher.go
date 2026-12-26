// Package watcher provides a Kubernetes informer-based watcher
// for VirtualIP CRDs. It replaces the gRPC-based config sync.
package watcher

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	k8scache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// EventType distinguishes watch event types.
type EventType int

const (
	EventAdd EventType = iota
	EventUpdate
	EventDelete
)

// Event represents a VirtualIP change observed by the watcher.
type Event struct {
	Type EventType
	VIP  *v1alpha1.VirtualIP
}

// Handler processes VirtualIP events.
type Handler interface {
	OnVIPUpdate(vip *v1alpha1.VirtualIP)
	OnVIPDelete(vip *v1alpha1.VirtualIP)
}

// ClusterHandler optionally processes LBCluster membership/policy events.
type ClusterHandler interface {
	OnLBClusterUpdate(cluster *v1alpha1.LBCluster)
	OnLBClusterDelete(cluster *v1alpha1.LBCluster)
}

// Config configures the K8s watcher.
type Config struct {
	// Kubeconfig path. Empty uses in-cluster config.
	Kubeconfig string
	// Namespace to watch. Empty watches all namespaces.
	Namespace string
	// ResyncInterval is how often the informer re-lists.
	ResyncInterval time.Duration
	// QPS and Burst configure the client-side rate limit. Zero uses client-go defaults.
	QPS   float32
	Burst int
}

// Watcher watches VirtualIP CRDs via K8s informers.
type Watcher struct {
	config  Config
	handler Handler
	logger  *slog.Logger
	cache   cache.Cache
	scheme  *runtime.Scheme
}

// InitialSyncHandler runs after the informer cache has synced and receives the
// VirtualIPs and LBClusters from that synced cache.
type InitialSyncHandler func(context.Context, []v1alpha1.VirtualIP, []v1alpha1.LBCluster) error

// New creates a new CRD watcher.
func New(cfg Config, handler Handler, logger *slog.Logger) (*Watcher, error) {
	if cfg.ResyncInterval == 0 {
		cfg.ResyncInterval = 30 * time.Second
	}

	scheme, err := newScheme()
	if err != nil {
		return nil, fmt.Errorf("failed to add scheme: %w", err)
	}

	return &Watcher{
		config:  cfg,
		handler: handler,
		logger:  logger.With("component", "watcher"),
		scheme:  scheme,
	}, nil
}

// ListCurrent returns the VirtualIP resources currently present in Kubernetes.
func ListCurrent(ctx context.Context, cfg Config) ([]v1alpha1.VirtualIP, error) {
	k8sClient, err := newReadClient(cfg)
	if err != nil {
		return nil, err
	}
	return listCurrent(ctx, k8sClient, cfg.Namespace)
}

// ListCurrentClusters returns the LBCluster resources currently present.
func ListCurrentClusters(ctx context.Context, cfg Config) ([]v1alpha1.LBCluster, error) {
	k8sClient, err := newReadClient(cfg)
	if err != nil {
		return nil, err
	}
	return listCurrentClusters(ctx, k8sClient)
}

func newReadClient(cfg Config) (client.Client, error) {
	restCfg, err := buildRESTConfig(cfg.Kubeconfig, cfg.QPS, cfg.Burst)
	if err != nil {
		return nil, fmt.Errorf("failed to build REST config: %w", err)
	}
	scheme, err := newScheme()
	if err != nil {
		return nil, fmt.Errorf("failed to add scheme: %w", err)
	}
	k8sClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}
	return k8sClient, nil
}

func listCurrentClusters(ctx context.Context, reader client.Reader) ([]v1alpha1.LBCluster, error) {
	var list v1alpha1.LBClusterList
	if err := reader.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("failed to list LBClusters: %w", err)
	}
	return list.Items, nil
}

func listCurrent(ctx context.Context, reader client.Reader, namespace string) ([]v1alpha1.VirtualIP, error) {
	var list v1alpha1.VirtualIPList
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := reader.List(ctx, &list, opts...); err != nil {
		return nil, fmt.Errorf("failed to list VirtualIPs: %w", err)
	}
	return list.Items, nil
}

// Start starts watching VirtualIP CRDs. Blocks until ctx is cancelled.
func (w *Watcher) Start(ctx context.Context) error {
	return w.StartWithInitialSync(ctx, nil)
}

// StartWithInitialSync starts watching VirtualIP CRDs, waits for the informer
// cache to sync, runs afterSync with the cache-backed current list, then blocks
// until ctx is cancelled.
func (w *Watcher) StartWithInitialSync(ctx context.Context, afterSync InitialSyncHandler) error {
	restCfg, err := w.buildRESTConfig()
	if err != nil {
		return fmt.Errorf("failed to build REST config: %w", err)
	}

	httpClient, err := rest.HTTPClientFor(restCfg)
	if err != nil {
		return fmt.Errorf("failed to create HTTP client: %w", err)
	}

	mapper, err := apiutil.NewDynamicRESTMapper(restCfg, httpClient)
	if err != nil {
		return fmt.Errorf("failed to create REST mapper: %w", err)
	}

	opts := cache.Options{
		Scheme:     w.scheme,
		Mapper:     mapper,
		SyncPeriod: &w.config.ResyncInterval,
	}
	if w.config.Namespace != "" {
		opts.DefaultNamespaces = map[string]cache.Config{
			w.config.Namespace: {},
		}
	}

	c, err := cache.New(restCfg, opts)
	if err != nil {
		return fmt.Errorf("failed to create cache: %w", err)
	}
	w.cache = c

	// Get the informer for VirtualIP and register event handler
	informer, err := c.GetInformer(ctx, &v1alpha1.VirtualIP{})
	if err != nil {
		return fmt.Errorf("failed to get informer: %w", err)
	}

	vipHandler := k8scache.ResourceEventHandler(&eventHandler{
		handler: w.handler,
		logger:  w.logger,
	})
	var initialSyncGate *initialSyncEventGate
	if afterSync != nil {
		initialSyncGate = newInitialSyncEventGate(vipHandler)
		vipHandler = initialSyncGate
	}

	reg, err := informer.AddEventHandler(vipHandler)
	if err != nil {
		return fmt.Errorf("failed to add event handler: %w", err)
	}
	defer func() {
		if err := informer.RemoveEventHandler(reg); err != nil {
			w.logger.Warn("failed to remove event handler", "error", err)
		}
	}()

	clusterInformer, err := c.GetInformer(ctx, &v1alpha1.LBCluster{})
	if err != nil {
		return fmt.Errorf("failed to get LBCluster informer: %w", err)
	}
	clusterHandler := k8scache.ResourceEventHandler(&clusterEventHandler{
		handler: w.handler,
		logger:  w.logger,
	})
	var clusterGate *initialSyncClusterGate
	if afterSync != nil {
		clusterGate = newInitialSyncClusterGate(clusterHandler)
		clusterHandler = clusterGate
	}
	clusterReg, err := clusterInformer.AddEventHandler(clusterHandler)
	if err != nil {
		return fmt.Errorf("failed to add LBCluster event handler: %w", err)
	}
	defer func() {
		if err := clusterInformer.RemoveEventHandler(clusterReg); err != nil {
			w.logger.Warn("failed to remove LBCluster event handler", "error", err)
		}
	}()

	w.logger.Info("starting VirtualIP watcher", "namespace", w.config.Namespace)

	cacheCtx, cancelCache := context.WithCancel(ctx)
	defer cancelCache()

	cacheErrCh := make(chan error, 1)
	go func() {
		cacheErrCh <- c.Start(cacheCtx)
	}()

	if afterSync != nil {
		if !c.WaitForCacheSync(cacheCtx) {
			cancelCache()
			select {
			case err := <-cacheErrCh:
				if err != nil {
					return err
				}
			default:
			}
			if err := cacheCtx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("VirtualIP watcher cache did not sync")
		}

		currentVIPs, err := listCurrent(cacheCtx, c, w.config.Namespace)
		if err != nil {
			cancelCache()
			if cacheErr := <-cacheErrCh; cacheErr != nil {
				return fmt.Errorf("%w (cache error: %v)", err, cacheErr)
			}
			return err
		}
		currentClusters, err := listCurrentClusters(cacheCtx, c)
		if err != nil {
			cancelCache()
			if cacheErr := <-cacheErrCh; cacheErr != nil {
				return fmt.Errorf("%w (cache error: %v)", err, cacheErr)
			}
			return err
		}
		if err := afterSync(cacheCtx, currentVIPs, currentClusters); err != nil {
			cancelCache()
			if cacheErr := <-cacheErrCh; cacheErr != nil {
				return fmt.Errorf("%w (cache error: %v)", err, cacheErr)
			}
			return err
		}
		initialSyncGate.Release()
		clusterGate.Release()
	}

	return <-cacheErrCh
}

// GetClient returns a read-only client for querying VirtualIP resources.
func (w *Watcher) GetClient() (client.Reader, error) {
	if w.cache == nil {
		return nil, fmt.Errorf("watcher not started")
	}
	return w.cache, nil
}

func (w *Watcher) buildRESTConfig() (*rest.Config, error) {
	return buildRESTConfig(w.config.Kubeconfig, w.config.QPS, w.config.Burst)
}

func buildRESTConfig(kubeconfig string, qps float32, burst int) (*rest.Config, error) {
	var (
		cfg *rest.Config
		err error
	)
	if kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	if qps > 0 {
		cfg.QPS = qps
	}
	if burst > 0 {
		cfg.Burst = burst
	}
	return cfg, nil
}

func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return scheme, nil
}

// --- event handler ---

type eventHandler struct {
	handler Handler
	logger  *slog.Logger
}

type initialSyncEventGate struct {
	handler k8scache.ResourceEventHandler

	mu             sync.Mutex
	released       bool
	releasing      bool
	pendingOrder   []string
	pendingByKey   map[string]pendingSyncEvent
	pendingUnkeyed []pendingSyncEvent
}

func newInitialSyncEventGate(handler k8scache.ResourceEventHandler) *initialSyncEventGate {
	return &initialSyncEventGate{
		handler:      handler,
		pendingByKey: make(map[string]pendingSyncEvent),
	}
}

func (h *initialSyncEventGate) Release() {
	h.mu.Lock()
	if h.released || h.releasing {
		h.mu.Unlock()
		return
	}
	h.releasing = true
	events := h.takePendingLocked()
	h.mu.Unlock()

	for {
		for _, event := range events {
			event.deliver(h.handler)
		}

		h.mu.Lock()
		events = h.takePendingLocked()
		if len(events) == 0 {
			h.released = true
			h.releasing = false
			h.pendingOrder = nil
			h.pendingByKey = nil
			h.pendingUnkeyed = nil
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
	}
}

func (h *initialSyncEventGate) enqueue(event pendingSyncEvent) {
	h.mu.Lock()

	if h.released {
		h.mu.Unlock()
		event.deliver(h.handler)
		return
	}
	if event.key == "" {
		h.pendingUnkeyed = append(h.pendingUnkeyed, event)
		h.mu.Unlock()
		return
	}
	if _, ok := h.pendingByKey[event.key]; !ok {
		h.pendingOrder = append(h.pendingOrder, event.key)
	}
	h.pendingByKey[event.key] = coalescePendingEvent(h.pendingByKey[event.key], event)
	h.mu.Unlock()
}

func (h *initialSyncEventGate) takePendingLocked() []pendingSyncEvent {
	events := make([]pendingSyncEvent, 0, len(h.pendingOrder)+len(h.pendingUnkeyed))
	for _, key := range h.pendingOrder {
		event, ok := h.pendingByKey[key]
		if !ok {
			continue
		}
		events = append(events, event)
	}
	events = append(events, h.pendingUnkeyed...)
	h.pendingOrder = nil
	h.pendingByKey = make(map[string]pendingSyncEvent)
	h.pendingUnkeyed = nil
	return events
}

func (h *initialSyncEventGate) OnAdd(obj interface{}, isInInitialList bool) {
	h.enqueue(newPendingAdd(obj, isInInitialList))
}

func (h *initialSyncEventGate) OnUpdate(oldObj, newObj interface{}) {
	h.enqueue(newPendingUpdate(oldObj, newObj))
}

func (h *initialSyncEventGate) OnDelete(obj interface{}) {
	h.enqueue(newPendingDelete(obj))
}

type pendingEventType int

const (
	pendingEventAdd pendingEventType = iota
	pendingEventUpdate
	pendingEventDelete
)

type pendingSyncEvent struct {
	key             string
	eventType       pendingEventType
	obj             interface{}
	oldObj          interface{}
	isInInitialList bool
}

func newPendingAdd(obj interface{}, isInInitialList bool) pendingSyncEvent {
	key, _ := virtualIPEventKey(obj)
	return pendingSyncEvent{
		key:             key,
		eventType:       pendingEventAdd,
		obj:             obj,
		isInInitialList: isInInitialList,
	}
}

func newPendingUpdate(oldObj, newObj interface{}) pendingSyncEvent {
	key, _ := virtualIPEventKey(newObj)
	return pendingSyncEvent{
		key:       key,
		eventType: pendingEventUpdate,
		obj:       newObj,
		oldObj:    oldObj,
	}
}

func newPendingDelete(obj interface{}) pendingSyncEvent {
	key, _ := virtualIPEventKey(obj)
	return pendingSyncEvent{
		key:       key,
		eventType: pendingEventDelete,
		obj:       obj,
	}
}

func coalescePendingEvent(existing, next pendingSyncEvent) pendingSyncEvent {
	if existing.key == "" {
		return next
	}
	if existing.eventType == pendingEventAdd && next.eventType == pendingEventUpdate {
		existing.obj = next.obj
		return existing
	}
	if existing.eventType == pendingEventUpdate && next.eventType == pendingEventUpdate {
		existing.obj = next.obj
		return existing
	}
	return next
}

func (e pendingSyncEvent) deliver(handler k8scache.ResourceEventHandler) {
	switch e.eventType {
	case pendingEventAdd:
		handler.OnAdd(e.obj, e.isInInitialList)
	case pendingEventUpdate:
		handler.OnUpdate(e.oldObj, e.obj)
	case pendingEventDelete:
		handler.OnDelete(e.obj)
	}
}

func virtualIPEventKey(obj interface{}) (string, bool) {
	vip, ok := obj.(*v1alpha1.VirtualIP)
	if !ok {
		tombstone, ok := obj.(k8scache.DeletedFinalStateUnknown)
		if !ok {
			return "", false
		}
		vip, ok = tombstone.Obj.(*v1alpha1.VirtualIP)
		if !ok {
			return "", false
		}
	}
	if vip == nil || vip.Namespace == "" || vip.Name == "" {
		return "", false
	}
	return vip.Namespace + "/" + vip.Name, true
}

func (h *eventHandler) OnAdd(obj interface{}, _ bool) {
	vip, ok := obj.(*v1alpha1.VirtualIP)
	if !ok {
		return
	}
	if !vip.DeletionTimestamp.IsZero() {
		h.logger.Debug("VirtualIP deletion timestamp observed on add", "name", vip.Name, "namespace", vip.Namespace)
		h.handler.OnVIPDelete(vip)
		return
	}
	h.logger.Debug("VirtualIP added", "name", vip.Name, "namespace", vip.Namespace)
	h.handler.OnVIPUpdate(vip)
}

func (h *eventHandler) OnUpdate(oldObj, newObj interface{}) {
	vip, ok := newObj.(*v1alpha1.VirtualIP)
	if !ok {
		return
	}
	if !vip.DeletionTimestamp.IsZero() {
		h.logger.Debug("VirtualIP deletion timestamp observed on update", "name", vip.Name, "namespace", vip.Namespace)
		h.handler.OnVIPDelete(vip)
		return
	}
	if oldVIP, ok := oldObj.(*v1alpha1.VirtualIP); ok && sameObservedSpec(oldVIP, vip) {
		h.logger.Debug("VirtualIP status-only update ignored", "name", vip.Name, "namespace", vip.Namespace)
		return
	}
	h.logger.Debug("VirtualIP updated", "name", vip.Name, "namespace", vip.Namespace)
	h.handler.OnVIPUpdate(vip)
}

func sameObservedSpec(oldVIP, newVIP *v1alpha1.VirtualIP) bool {
	if oldVIP == nil || newVIP == nil {
		return false
	}
	return oldVIP.Generation == newVIP.Generation &&
		equality.Semantic.DeepEqual(oldVIP.Spec, newVIP.Spec)
}

func (h *eventHandler) OnDelete(obj interface{}) {
	vip, ok := obj.(*v1alpha1.VirtualIP)
	if !ok {
		tombstone, ok := obj.(k8scache.DeletedFinalStateUnknown)
		if !ok {
			h.logger.Warn("received unexpected delete event object", "type", fmt.Sprintf("%T", obj))
			return
		}

		vip, ok = tombstone.Obj.(*v1alpha1.VirtualIP)
		if !ok {
			h.logger.Warn("received unexpected delete tombstone object", "type", fmt.Sprintf("%T", tombstone.Obj))
			return
		}
	}
	h.logger.Debug("VirtualIP deleted", "name", vip.Name, "namespace", vip.Namespace)
	h.handler.OnVIPDelete(vip)
}

// --- LBCluster event handling ---

type clusterEventHandler struct {
	handler Handler
	logger  *slog.Logger
}

func (h *clusterEventHandler) notify() ClusterHandler {
	ch, _ := h.handler.(ClusterHandler)
	return ch
}

func (h *clusterEventHandler) OnAdd(obj interface{}, _ bool) {
	cluster, ok := obj.(*v1alpha1.LBCluster)
	if !ok || cluster == nil {
		return
	}
	ch := h.notify()
	if ch == nil {
		return
	}
	ch.OnLBClusterUpdate(cluster)
}

func (h *clusterEventHandler) OnUpdate(_, newObj interface{}) {
	cluster, ok := newObj.(*v1alpha1.LBCluster)
	if !ok || cluster == nil {
		return
	}
	ch := h.notify()
	if ch == nil {
		return
	}
	ch.OnLBClusterUpdate(cluster)
}

func (h *clusterEventHandler) OnDelete(obj interface{}) {
	cluster, ok := obj.(*v1alpha1.LBCluster)
	if !ok {
		tombstone, ok := obj.(k8scache.DeletedFinalStateUnknown)
		if !ok {
			return
		}
		cluster, ok = tombstone.Obj.(*v1alpha1.LBCluster)
		if !ok || cluster == nil {
			return
		}
	}
	if ch := h.notify(); ch != nil {
		ch.OnLBClusterDelete(cluster)
	}
}

type initialSyncClusterGate struct {
	handler k8scache.ResourceEventHandler

	mu           sync.Mutex
	released     bool
	releasing    bool
	pendingOrder []string
	pendingByKey map[string]pendingClusterEvent
}

type pendingClusterEvent struct {
	key       string
	eventType pendingEventType
	obj       interface{}
	oldObj    interface{}
}

func newInitialSyncClusterGate(handler k8scache.ResourceEventHandler) *initialSyncClusterGate {
	return &initialSyncClusterGate{handler: handler, pendingByKey: make(map[string]pendingClusterEvent)}
}

func (h *initialSyncClusterGate) Release() {
	h.mu.Lock()
	if h.released || h.releasing {
		h.mu.Unlock()
		return
	}
	h.releasing = true
	events := h.takePendingLocked()
	h.mu.Unlock()
	for {
		for _, event := range events {
			switch event.eventType {
			case pendingEventAdd:
				h.handler.OnAdd(event.obj, false)
			case pendingEventUpdate:
				h.handler.OnUpdate(event.oldObj, event.obj)
			case pendingEventDelete:
				h.handler.OnDelete(event.obj)
			}
		}
		h.mu.Lock()
		events = h.takePendingLocked()
		if len(events) == 0 {
			h.released = true
			h.releasing = false
			h.pendingOrder = nil
			h.pendingByKey = nil
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
	}
}

func (h *initialSyncClusterGate) enqueue(event pendingClusterEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		switch event.eventType {
		case pendingEventAdd:
			h.handler.OnAdd(event.obj, false)
		case pendingEventUpdate:
			h.handler.OnUpdate(event.oldObj, event.obj)
		case pendingEventDelete:
			h.handler.OnDelete(event.obj)
		}
		return
	}
	if event.key == "" {
		return
	}
	if _, ok := h.pendingByKey[event.key]; !ok {
		h.pendingOrder = append(h.pendingOrder, event.key)
	}
	existing := h.pendingByKey[event.key]
	if existing.key != "" && existing.eventType == pendingEventAdd && event.eventType == pendingEventUpdate {
		existing.obj = event.obj
		h.pendingByKey[event.key] = existing
		return
	}
	if existing.key != "" && existing.eventType == pendingEventUpdate && event.eventType == pendingEventUpdate {
		existing.obj = event.obj
		h.pendingByKey[event.key] = existing
		return
	}
	h.pendingByKey[event.key] = event
}

func (h *initialSyncClusterGate) takePendingLocked() []pendingClusterEvent {
	events := make([]pendingClusterEvent, 0, len(h.pendingOrder))
	for _, key := range h.pendingOrder {
		if event, ok := h.pendingByKey[key]; ok {
			events = append(events, event)
		}
	}
	h.pendingOrder = nil
	h.pendingByKey = make(map[string]pendingClusterEvent)
	return events
}

func (h *initialSyncClusterGate) OnAdd(obj interface{}, _ bool) {
	cluster, _ := obj.(*v1alpha1.LBCluster)
	key := ""
	if cluster != nil {
		key = cluster.Name
	}
	h.enqueue(pendingClusterEvent{key: key, eventType: pendingEventAdd, obj: obj})
}

func (h *initialSyncClusterGate) OnUpdate(oldObj, newObj interface{}) {
	cluster, _ := newObj.(*v1alpha1.LBCluster)
	key := ""
	if cluster != nil {
		key = cluster.Name
	}
	h.enqueue(pendingClusterEvent{key: key, eventType: pendingEventUpdate, obj: newObj, oldObj: oldObj})
}

func (h *initialSyncClusterGate) OnDelete(obj interface{}) {
	cluster, _ := obj.(*v1alpha1.LBCluster)
	key := ""
	if cluster != nil {
		key = cluster.Name
	}
	h.enqueue(pendingClusterEvent{key: key, eventType: pendingEventDelete, obj: obj})
}
