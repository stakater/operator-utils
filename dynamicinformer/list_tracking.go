package dynamicinformer

import (
	"context"
	"sync"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/watchlist"
)

// listTrackingClient is the client an InformerFunc gets. It clears errorRV when a list, or a
// streamed list, completes at the resource version stored at the last error: nothing changed
// since, so the cache is already current. A relist at the same version moves nothing else, so
// without this a quiet resource stayed unhealthy until an unrelated write. A newer version is
// left to IsWatchHealthy's version check, which passes only once the reflector replaced the store.
type listTrackingClient struct {
	dynamic.Interface
	errorRV *atomic.Pointer[string]
}

func (c listTrackingClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return trackedResource{c.Interface.Resource(gvr), c.errorRV}
}

// IsWatchListSemanticsUnSupported forwards the wrapped client's answer, which
// cache.ToListWatcherWithWatchListSemantics reads from the client it is given.
func (c listTrackingClient) IsWatchListSemanticsUnSupported() bool {
	return watchlist.DoesClientNotSupportWatchListSemantics(c.Interface)
}

type trackedResource struct {
	dynamic.NamespaceableResourceInterface
	errorRV *atomic.Pointer[string]
}

func (r trackedResource) Namespace(namespace string) dynamic.ResourceInterface {
	return trackedNamespacedResource{r.NamespaceableResourceInterface.Namespace(namespace), r.errorRV}
}

func (r trackedResource) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	list, err := r.NamespaceableResourceInterface.List(ctx, opts)
	return trackList(r.errorRV, list, err)
}

func (r trackedResource) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	w, err := r.NamespaceableResourceInterface.Watch(ctx, opts)
	return trackWatch(r.errorRV, opts, w, err)
}

type trackedNamespacedResource struct {
	dynamic.ResourceInterface
	errorRV *atomic.Pointer[string]
}

func (r trackedNamespacedResource) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	list, err := r.ResourceInterface.List(ctx, opts)
	return trackList(r.errorRV, list, err)
}

func (r trackedNamespacedResource) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	w, err := r.ResourceInterface.Watch(ctx, opts)
	return trackWatch(r.errorRV, opts, w, err)
}

// trackList clears on the last page only, a list that fails on a later page is not complete.
func trackList(errorRV *atomic.Pointer[string], list *unstructured.UnstructuredList, err error) (*unstructured.UnstructuredList, error) {
	if err == nil && list != nil && list.GetContinue() == "" {
		clearIfSameRV(errorRV, list.GetResourceVersion())
	}
	return list, err
}

// trackWatch watches a streamed list for its initial-events-end bookmark. A plain watch is returned as is.
func trackWatch(errorRV *atomic.Pointer[string], opts metav1.ListOptions, w watch.Interface, err error) (watch.Interface, error) {
	if err != nil || w == nil || opts.SendInitialEvents == nil || !*opts.SendInitialEvents {
		return w, err
	}
	tw := &trackedWatch{incoming: w, result: make(chan watch.Event), stopped: make(chan struct{})}
	go tw.loop(errorRV)
	return tw, nil
}

// trackedWatch forwards every event. Unlike watch.Filter, it gives up once stopped, also when the
// wrapped watch does not close its channel, so its goroutine never outlives a reflector that stopped reading.
type trackedWatch struct {
	incoming watch.Interface
	result   chan watch.Event
	stopped  chan struct{}
	stopOnce sync.Once
}

func (w *trackedWatch) ResultChan() <-chan watch.Event { return w.result }

func (w *trackedWatch) Stop() {
	w.stopOnce.Do(func() { close(w.stopped) })
	w.incoming.Stop()
}

// loop clears only once the reflector took the bookmark, a reflector that stopped before never uses it.
func (w *trackedWatch) loop(errorRV *atomic.Pointer[string]) {
	defer close(w.result)
	for {
		var event watch.Event
		var ok bool
		select {
		case event, ok = <-w.incoming.ResultChan():
			if !ok {
				return
			}
		case <-w.stopped:
			return
		}
		select {
		case w.result <- event:
		case <-w.stopped:
			return
		}
		if event.Type == watch.Bookmark {
			if m, err := meta.Accessor(event.Object); err == nil && m.GetAnnotations()[metav1.InitialEventsAnnotationKey] == "true" {
				clearIfSameRV(errorRV, m.GetResourceVersion())
			}
		}
	}
}

// clearIfSameRV clears errorRV when rv is the version stored at the error. An empty rv says nothing.
func clearIfSameRV(errorRV *atomic.Pointer[string], rv string) {
	if old := errorRV.Load(); old != nil && rv != "" && *old == rv {
		errorRV.CompareAndSwap(old, nil)
	}
}
