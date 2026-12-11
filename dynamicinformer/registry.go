package dynamicinformer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	kubedynamicinformer "k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// WatchKey uniquely identifies a watch by GVR, namespace, and identity.
// An empty namespace means cluster-scoped.
//
// Identity selects which client the informer is started with (see ClientProvider)
// and is part of the key on purpose: watches under different identities are never
// shared, since they may be authorized differently. The registry treats the value
// as opaque; an empty identity means the registry's default client.
type WatchKey struct {
	GVR       schema.GroupVersionResource
	Namespace string
	Identity  string
}

// WatchRequest pairs a watch key with its callback. Passed as a slice to EnsureWatchSet.
type WatchRequest struct {
	Key      WatchKey
	Callback EventCallback
}

// EventCallback defines handlers for watch events. Callbacks are registered
// once per consumer per key and are NOT updated on subsequent calls.
// Callbacks must not capture call-site-scoped state; instead, derive context
// from the event object and stable references (client, channel, etc.).
type EventCallback struct {
	OnAdd    func(obj *unstructured.Unstructured)
	OnUpdate func(oldObj, newObj *unstructured.Unstructured)
	OnDelete func(obj *unstructured.Unstructured)
}

type handlerRegistration struct {
	registration cache.ResourceEventHandlerRegistration
	released     chan struct{} // closed when this consumer releases the key
}

// WatchEntry tracks an active informer and its per-consumer handler registrations.
type WatchEntry struct {
	cancel   context.CancelFunc
	done     <-chan struct{} // closed once the informer is stopped
	informer cache.SharedIndexInformer
	handlers map[string]*handlerRegistration // keyed by consumerID
	errorRV  *atomic.Pointer[string]         // LastSyncResourceVersion at the last list or watch error, nil if none
}

// recordWatchError returns the informer's watch error handler. It logs like client-go's default and
// stores the informer's resource version in errorRV, except for the errors that default does not log
// as errors (expired, and an unwrapped EOF). r is nil from kcp's forked informer, which runs its own
// reflector, so the version comes from the informer.
func recordWatchError(key WatchKey, informer cache.SharedIndexInformer, errorRV *atomic.Pointer[string]) cache.WatchErrorHandlerWithContext {
	return func(ctx context.Context, r *cache.Reflector, err error) {
		if r != nil {
			cache.DefaultWatchErrorHandler(ctx, r, err)
		}
		// Mirrors cache.DefaultWatchErrorHandler (k8s.io/client-go/tools/cache/reflector.go): what it does
		// not log as an error is not a failure. Its isExpiredError is unexported, so the check is copied.
		// Recheck on a client-go bump.
		routine := apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || err == io.EOF || err == io.ErrUnexpectedEOF
		if r == nil {
			logger := log.FromContext(ctx).WithName("dynamicinformer").WithValues("gvr", key.GVR.String(), "namespace", key.Namespace)
			if routine {
				logger.V(4).Info("Watch closed", "err", err)
			} else {
				logger.Error(err, "Failed to list or watch")
			}
		}
		if routine {
			return
		}
		rv := informer.LastSyncResourceVersion()
		errorRV.Store(&rv)
	}
}

// WatchRegistration is returned to the consumer as a handle for optional cache
// sync and cache reads.
type WatchRegistration struct {
	Key        WatchKey
	ConsumerID string
	HasSynced  cache.InformerSynced
	informer   cache.SharedIndexInformer
	errorRV    *atomic.Pointer[string]
	released   <-chan struct{} // this consumer released the key
	done       <-chan struct{} // the shared watch stopped
}

// IsWatchHealthy reports whether the informer's cache is current. It turns false when a list or watch
// fails and true again once a list, or a streamed list, completes at that error's resource version, or the
// informer passes it: a list with a newer resource version, or a later event or bookmark.
// HasSynced is not affected, so read the cache for decisions only when HasSynced() && IsWatchHealthy().
// Shared by every consumer of the key.
//
// Not seen, client-go retries them without reporting: connection refused and 429 on a watch or a
// streaming list. Errors client-go's default handler does not log as errors are not failures either
// (expired, and an unwrapped EOF). False once the watch stopped for this consumer (see GetIndexer),
// and for a registration not returned by EnsureWatchSet.
func (w *WatchRegistration) IsWatchHealthy() bool {
	if w.errorRV == nil || isClosed(w.released) || isClosed(w.done) {
		return false
	}
	rv := w.errorRV.Load()
	return rv == nil || w.informer.LastSyncResourceVersion() != *rv
}

// ErrWatchStopped is returned by GetIndexer once this consumer released the key
// (ReleaseAll or a later EnsureWatchSet without it), or parentCtx was cancelled.
var ErrWatchStopped = errors.New("watch stopped")

// GetIndexer returns the cache of the informer behind this watch. It is shared
// with every other consumer of the same WatchKey, so treat its objects as read only.
// Keys follow the InformerFunc's key func. Returns ErrWatchStopped if the watch has
// already stopped for this consumer. Keep the registration, not the indexer, and
// call GetIndexer on every read.
func (w *WatchRegistration) GetIndexer() (cache.Indexer, error) {
	if w.informer == nil {
		return nil, errors.New("registration was not returned by EnsureWatchSet")
	}
	if isClosed(w.released) || isClosed(w.done) {
		return nil, ErrWatchStopped
	}
	return w.informer.GetIndexer(), nil
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// newRegistration builds the handle for consumerID, whose handler must already
// be on entry.
func newRegistration(key WatchKey, consumerID string, entry *WatchEntry) *WatchRegistration {
	return &WatchRegistration{
		Key:        key,
		ConsumerID: consumerID,
		HasSynced:  entry.informer.HasSynced,
		informer:   entry.informer,
		errorRV:    entry.errorRV,
		released:   entry.handlers[consumerID].released,
		done:       entry.done,
	}
}

// InformerFunc builds the informer for a watch key on the given client. It must
// return a fresh, unstarted, non nil informer that the registry then owns: it is
// started and stopped with the watch. Set the key func, transform and indexers
// here, before Run. The registry sets the watch error handler, one set here is
// replaced.
//
// List and watch through cli and use it only for this key: IsWatchHealthy watches its
// lists, otherwise health returns only once the error's resource version moves. cli
// wraps the provider's client, so never type assert it to the provider's type.
//
// Wrap the ListWatch with cache.ToListWatcherWithWatchListSemantics(lw, cli), so a
// client that cannot stream lists gets plain ones, otherwise its informer never syncs.
//
// It is called while the registry holds its lock, so it must be quick and must not
// call back into the registry. A returned error or nil informer fails
// EnsureWatchSet for that call and releases the client. A panic propagates after
// the call is rolled back the same way. A typed nil pointer is not detected.
type InformerFunc func(cli dynamic.Interface, key WatchKey, resyncPeriod time.Duration) (cache.SharedIndexInformer, error)

// RegistryOption configures a WatchRegistry.
type RegistryOption func(*WatchRegistry)

// WithInformerFunc replaces the default dynamic informer constructor, for example
// with a cluster aware informer. A nil f keeps the default.
func WithInformerFunc(f InformerFunc) RegistryOption {
	return func(r *WatchRegistry) {
		if f != nil {
			r.newInformer = f
		}
	}
}

// ClientProvider supplies the dynamic client for a given identity. The identity
// string is opaque to the registry — which credentials or cluster it maps to is
// entirely up to the implementation. An empty identity must return the default
// client. Implementations must never return (nil, nil); the registry rejects a
// nil client defensively.
//
// Implementations must be safe for concurrent use and should cache clients per
// identity, since ClientFor is called every time an informer starts. To learn
// when the registry is done with a client, also implement ClientReleaser.
type ClientProvider interface {
	ClientFor(identity string) (dynamic.Interface, error)
}

// ClientReleaser is an optional interface a ClientProvider may implement to be
// told when the registry no longer uses a client it obtained from ClientFor.
//
// The registry pairs the calls one to one: for every ClientFor call that
// returned a client, Release is called exactly once with the same identity,
// when the registry drops the informer started with that client, or right
// away if building that informer fails. A provider that caches clients per
// identity can therefore keep a reference count per identity and evict the
// client when the count reaches zero.
//
// Like ClientFor, Release runs while the registry holds its own lock, so it
// must not call back into the registry. Cancelling the parent context stops
// informers without dropping them, so their Release comes later, when the key
// is next released or pruned. Providers that do not implement this interface
// are never notified.
type ClientReleaser interface {
	Release(identity string)
}

// singleClientProvider serves one fixed client for the empty identity only.
// It backs NewWatchRegistry for callers that predate identities.
type singleClientProvider struct {
	client dynamic.Interface
}

func (p singleClientProvider) ClientFor(identity string) (dynamic.Interface, error) {
	if identity != "" {
		return nil, fmt.Errorf("identity %q is not supported: this registry serves only the default identity (use NewWatchRegistryWithProvider for per-identity clients)", identity)
	}
	if p.client == nil {
		return nil, fmt.Errorf("registry was created with a nil dynamic client")
	}
	return p.client, nil
}

// WatchRegistry manages dynamic informers for arbitrary GroupVersionResource types
// at runtime. Each consumer registers callbacks per watch key. The registry deduplicates
// informers, manages handler lifecycle, and cleans up stale watches automatically.
//
// Safe for concurrent use.
type WatchRegistry struct {
	mu           sync.Mutex
	watches      map[WatchKey]*WatchEntry
	consumerKeys map[string]map[WatchKey]struct{} // consumerID → set of WatchKeys
	clients      ClientProvider
	releaser     ClientReleaser // nil unless clients implements it
	resyncPeriod time.Duration
	newInformer  InformerFunc
}

// NewWatchRegistry creates a new registry backed by the given dynamic client.
// All watch keys must use the empty identity. Use NewWatchRegistryWithProvider
// to serve watches under multiple identities.
// The resyncPeriod controls how often each informer relists from the API server.
// A non-zero value is required to recover from dropped events (30s is typical).
func NewWatchRegistry(dynamicClient dynamic.Interface, resyncPeriod time.Duration, opts ...RegistryOption) *WatchRegistry {
	return NewWatchRegistryWithProvider(singleClientProvider{client: dynamicClient}, resyncPeriod, opts...)
}

// NewWatchRegistryWithProvider creates a registry that resolves the client for
// each watch from the provider, keyed by WatchKey.Identity.
func NewWatchRegistryWithProvider(provider ClientProvider, resyncPeriod time.Duration, opts ...RegistryOption) *WatchRegistry {
	releaser, _ := provider.(ClientReleaser)
	r := &WatchRegistry{
		watches:      make(map[WatchKey]*WatchEntry),
		consumerKeys: make(map[string]map[WatchKey]struct{}),
		clients:      provider,
		releaser:     releaser,
		resyncPeriod: resyncPeriod,
		newInformer:  newDynamicInformer,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// newDynamicInformer builds the informer for a watch key on the given client.
func newDynamicInformer(cli dynamic.Interface, key WatchKey, resyncPeriod time.Duration) (cache.SharedIndexInformer, error) {
	factory := kubedynamicinformer.NewFilteredDynamicSharedInformerFactory(
		cli,
		resyncPeriod,
		key.Namespace,
		nil,
	)
	return factory.ForResource(key.GVR).Informer(), nil
}

// extractObject unwraps an object from the informer event, handling tombstones.
func extractObject(obj interface{}) *unstructured.Unstructured {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return u
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if u, ok := tombstone.Obj.(*unstructured.Unstructured); ok {
			return u
		}
	}
	return nil
}

// callbackToHandler adapts an EventCallback to a cache.ResourceEventHandler.
// Only registers closures for non-nil callback fields.
func callbackToHandler(cb EventCallback) cache.ResourceEventHandler {
	h := cache.ResourceEventHandlerFuncs{}

	if cb.OnAdd != nil {
		h.AddFunc = func(obj interface{}) {
			if u := extractObject(obj); u != nil {
				cb.OnAdd(u)
			}
		}
	}

	if cb.OnUpdate != nil {
		h.UpdateFunc = func(oldObj, newObj interface{}) {
			oldU := extractObject(oldObj)
			newU := extractObject(newObj)
			if oldU != nil && newU != nil {
				cb.OnUpdate(oldU, newU)
			}
		}
	}

	if cb.OnDelete != nil {
		h.DeleteFunc = func(obj interface{}) {
			if u := extractObject(obj); u != nil {
				cb.OnDelete(u)
			}
		}
	}

	return h
}

// EnsureWatchSet takes the complete set of watches a consumer currently needs and
// reconciles the registry to match. Watches that are no longer in the set are released
// automatically. New watches start informers as needed. Existing watches are returned as-is.
//
// parentCtx must outlive the consumer's individual operations (typically the manager context).
//
// Callbacks in each WatchRequest must not capture call-site-scoped state. See EventCallback.
//
// Calling with an empty or nil slice is equivalent to ReleaseAll.
func (r *WatchRegistry) EnsureWatchSet(
	parentCtx context.Context,
	consumerID string,
	watches []WatchRequest,
) ([]*WatchRegistration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Empty set = release everything for this consumer
	if len(watches) == 0 {
		return nil, r.releaseAllLocked(consumerID)
	}

	// Build desired set
	desired := make(map[WatchKey]struct{}, len(watches))
	for _, w := range watches {
		desired[w.Key] = struct{}{}
	}

	// Collect stale keys before making changes. Stale removal is deferred
	// until after all new handlers succeed, so that on error the consumer
	// retains its previous watch set instead of ending up partially reconciled.
	var stale []WatchKey
	if current, ok := r.consumerKeys[consumerID]; ok {
		for key := range current {
			if _, want := desired[key]; !want {
				stale = append(stale, key)
			}
		}
	}

	// Ensure desired watches — add new handlers first
	var regs []*WatchRegistration
	var newlyAdded []WatchKey // keys where AddEventHandler was called (for rollback)
	newCurrent := make(map[WatchKey]struct{}, len(watches))

	// A panic in the InformerFunc would skip the rollback below and leave keys
	// added earlier in this call running untracked. Roll them back, then re-panic.
	defer func() {
		if p := recover(); p != nil {
			_ = r.rollbackNewlyAddedLocked(consumerID, newlyAdded, nil)
			panic(p)
		}
	}()

	for _, w := range watches {
		key := w.Key
		newCurrent[key] = struct{}{}

		entry, exists := r.watches[key]
		if !exists {
			var err error
			if entry, err = r.startWatchLocked(parentCtx, key); err != nil {
				return nil, r.rollbackNewlyAddedLocked(consumerID, newlyAdded, err)
			}
		}

		// Deduplicate: already registered for this consumer
		if _, ok := entry.handlers[consumerID]; ok {
			regs = append(regs, newRegistration(key, consumerID, entry))
			continue
		}

		reg, err := entry.informer.AddEventHandler(callbackToHandler(w.Callback))
		if err != nil {
			// An informer started in this iteration has no handler yet, so the
			// rollback below would not find it; stop it here or it lingers.
			if len(entry.handlers) == 0 {
				r.stopWatchLocked(key, entry)
			}
			return nil, r.rollbackNewlyAddedLocked(consumerID, newlyAdded,
				fmt.Errorf("failed to add event handler for %v: %w", key, err))
		}

		entry.handlers[consumerID] = &handlerRegistration{
			registration: reg,
			released:     make(chan struct{}),
		}
		newlyAdded = append(newlyAdded, key)

		regs = append(regs, newRegistration(key, consumerID, entry))
	}

	// All new handlers succeeded — now remove stale watches
	var errs []error
	for _, key := range stale {
		if err := r.releaseWatchLocked(key, consumerID); err != nil {
			errs = append(errs, err)
		}
	}

	r.consumerKeys[consumerID] = newCurrent

	return regs, errors.Join(errs...)
}

// startWatchLocked gets a client, builds the informer for key and starts it. If
// the InformerFunc fails, returns nil or panics, the client is released and
// nothing is stored, so the caller only has to roll back. Caller must hold r.mu.
func (r *WatchRegistry) startWatchLocked(parentCtx context.Context, key WatchKey) (*WatchEntry, error) {
	cli, err := r.clients.ClientFor(key.Identity)
	if err == nil && cli == nil {
		// The provider is caller supplied; guard against (nil, nil) so the
		// failure surfaces here instead of a panic inside the informer.
		err = fmt.Errorf("ClientFor returned a nil client")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get client for %v: %w", key, err)
	}

	// Deferred so the client is also released when the InformerFunc panics.
	started := false
	defer func() {
		if !started && r.releaser != nil {
			r.releaser.Release(key.Identity)
		}
	}()

	errorRV := &atomic.Pointer[string]{}
	informer, err := r.newInformer(listTrackingClient{cli, errorRV}, key, r.resyncPeriod)
	if err == nil && informer == nil {
		err = errors.New("InformerFunc returned a nil informer")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to build informer for %v: %w", key, err)
	}

	if err := informer.SetWatchErrorHandlerWithContext(recordWatchError(key, informer, errorRV)); err != nil {
		return nil, fmt.Errorf("failed to set watch error handler for %v: %w", key, err)
	}

	ctx, cancel := context.WithCancel(parentCtx)
	entry := &WatchEntry{
		cancel:   cancel,
		done:     ctx.Done(),
		informer: informer,
		handlers: make(map[string]*handlerRegistration),
		errorRV:  errorRV,
	}
	r.watches[key] = entry
	go informer.RunWithContext(ctx)
	started = true
	return entry, nil
}

// rollbackNewlyAddedLocked releases the watches added earlier in the same
// EnsureWatchSet call and joins any release errors onto cause. Deduped
// (pre-existing) handlers are untouched, so the consumer keeps its previous
// watch set on failure. Caller must hold r.mu.
func (r *WatchRegistry) rollbackNewlyAddedLocked(consumerID string, newlyAdded []WatchKey, cause error) error {
	errs := []error{cause}
	for _, key := range newlyAdded {
		if rErr := r.releaseWatchLocked(key, consumerID); rErr != nil {
			errs = append(errs, rErr)
		}
	}
	return errors.Join(errs...)
}

// ReleaseAll releases all registrations for a given consumer across all watch keys.
// Equivalent to calling EnsureWatchSet with an empty slice.
// Idempotent - calling on an unknown or already-released consumer returns nil.
func (r *WatchRegistry) ReleaseAll(consumerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.releaseAllLocked(consumerID)
}

func (r *WatchRegistry) releaseAllLocked(consumerID string) error {
	keys, ok := r.consumerKeys[consumerID]
	if !ok {
		return nil // already clean - idempotent
	}

	// Copy keys - releaseWatchLocked mutates consumerKeys
	toRelease := make([]WatchKey, 0, len(keys))
	for key := range keys {
		toRelease = append(toRelease, key)
	}

	var errs []error
	for _, key := range toRelease {
		if err := r.releaseWatchLocked(key, consumerID); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// releaseWatchLocked removes a single consumer's handler from a watch.
// If the watch has no remaining handlers, the informer is stopped and the watch is removed.
// Missing entries are treated as no-ops (returns nil) since this method is called from
// rollback and cleanup paths where partial state is expected.
// Callers that iterate consumerKeys must copy the key set first, since this method mutates it.
func (r *WatchRegistry) releaseWatchLocked(key WatchKey, consumerID string) error {
	entry, ok := r.watches[key]
	if !ok {
		return nil
	}

	hr, ok := entry.handlers[consumerID]
	if !ok {
		return nil
	}

	delete(entry.handlers, consumerID)
	close(hr.released)

	// Keep consumerKeys in sync
	if keys, ok := r.consumerKeys[consumerID]; ok {
		delete(keys, key)
		if len(keys) == 0 {
			delete(r.consumerKeys, consumerID)
		}
	}

	var removeErr error
	if err := entry.informer.RemoveEventHandler(hr.registration); err != nil {
		removeErr = fmt.Errorf("failed to remove event handler (cleaned up anyway): %w", err)
	}

	if len(entry.handlers) == 0 {
		r.stopWatchLocked(key, entry)
	}

	return removeErr
}

// stopWatchLocked stops the informer behind key, forgets it, and gives its
// client back to a provider that implements ClientReleaser. It is the only
// place a started informer is dropped, so each Release pairs with the ClientFor
// that started the informer. Caller must hold r.mu.
func (r *WatchRegistry) stopWatchLocked(key WatchKey, entry *WatchEntry) {
	entry.cancel()
	delete(r.watches, key)
	if r.releaser != nil {
		r.releaser.Release(key.Identity)
	}
}
