package snapshot

import (
	"context"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	k8scache "k8s.io/client-go/tools/cache"
)

// listFunc lists objects of one kind in namespace. metav1.NamespaceAll ("")
// means every namespace.
type listFunc func(ctx context.Context, namespace string, options metav1.ListOptions) (runtime.Object, error)

// watchFunc watches objects of one kind in namespace. metav1.NamespaceAll
// ("") means every namespace.
type watchFunc func(ctx context.Context, namespace string, options metav1.ListOptions) (watch.Interface, error)

// namespacedWatch keeps one reflector and one store per watched namespace.
// The stores can't be shared: when a reflector relists, it replaces the whole
// content of its store, which would drop the other namespaces' objects.
type namespacedWatch struct {
	stores     []k8scache.Store
	reflectors []*k8scache.Reflector
}

// newNamespacedWatch watches objects in namespaces, or in every namespace
// when namespaces is empty. onChange runs after any store changes. Calls to
// onChange are serialized, so it never runs concurrently with itself even
// though each namespace has its own reflector goroutine.
func newNamespacedWatch(namespaces []string, expectedType runtime.Object, resyncPeriod time.Duration, list listFunc, watchObjects watchFunc, onChange func()) *namespacedWatch {
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}

	var onChangeLock sync.Mutex
	w := &namespacedWatch{}

	for _, namespace := range namespaces {
		store := k8scache.NewUndeltaStore(func([]interface{}) {
			onChangeLock.Lock()
			defer onChangeLock.Unlock()
			onChange()
		}, k8scache.DeletionHandlingMetaNamespaceKeyFunc)

		reflector := k8scache.NewReflector(&k8scache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				return list(ctx, namespace, options)
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				return watchObjects(ctx, namespace, options)
			},
		}, expectedType, store, resyncPeriod)

		w.stores = append(w.stores, store)
		w.reflectors = append(w.reflectors, reflector)
	}

	return w
}

// List returns the objects of every watched namespace.
func (w *namespacedWatch) List() []interface{} {
	var out []interface{}
	for _, store := range w.stores {
		out = append(out, store.List()...)
	}
	return out
}

// LastSyncResourceVersion returns the resource versions the reflectors last
// synced to, joined by commas. With one reflector it is that reflector's
// version.
func (w *namespacedWatch) LastSyncResourceVersion() string {
	versions := make([]string, len(w.reflectors))
	for i, reflector := range w.reflectors {
		versions[i] = reflector.LastSyncResourceVersion()
	}
	return strings.Join(versions, ",")
}

// Run runs every reflector until stopCh is closed.
func (w *namespacedWatch) Run(stopCh <-chan struct{}) {
	var wg sync.WaitGroup
	for _, reflector := range w.reflectors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reflector.Run(stopCh)
		}()
	}
	wg.Wait()
}
