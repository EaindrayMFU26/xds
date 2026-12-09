package snapshot

import (
	"context"
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// waitForSnapshot polls the services cache until a non-empty snapshot is
// available, or the deadline expires. Returns the snapshot or fails the test.
func waitForSnapshot(t *testing.T, c cache.SnapshotCache, expectedNames ...string) cache.ResourceSnapshot {
	t.Helper()
	return waitForResources(t, c, resource.ListenerType, expectedNames...)
}

// waitForResources polls c until its snapshot has every expected resource of
// typeURL, or the deadline expires. Returns the snapshot or fails the test.
func waitForResources(t *testing.T, c cache.SnapshotCache, typeURL string, expectedNames ...string) cache.ResourceSnapshot {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := c.GetSnapshot("")
		if err == nil && snap != nil {
			items := snap.GetResources(typeURL)
			missing := false
			for _, name := range expectedNames {
				if _, ok := items[name]; !ok {
					missing = true
					break
				}
			}
			if !missing {
				return snap
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("snapshot did not contain all expected %s resources %v within deadline", typeURL, expectedNames)
	return nil
}

func TestSnapshotter_DualEmission_StoresBothLocalAndXDSTPResources(t *testing.T) {
	kubeSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "grpc", Port: 50051}},
		},
	}
	kubeEp := &corev1.Endpoints{ //nolint:staticcheck // legacy Kube API
		ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "default"},
		Subsets: []corev1.EndpointSubset{{ //nolint:staticcheck
			Addresses: []corev1.EndpointAddress{{IP: "10.0.0.1"}}, //nolint:staticcheck
			Ports: []corev1.EndpointPort{{ //nolint:staticcheck
				Name: "grpc",
				Port: 50051,
			}},
		}},
	}

	client := fake.NewClientset(kubeSvc, kubeEp)
	s := New(client, "alpha", nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = s.Start(ctx) }()

	const localListener = "foo.default:50051"
	const xdstpListener = "xdstp://alpha/envoy.config.listener.v3.Listener/foo.default:50051"

	mux := s.MuxCache()
	require.NotNil(t, mux)

	// Pull the underlying services cache so we can poll for the snapshot.
	servicesCache := s.servicesCache
	snap := waitForSnapshot(t, servicesCache, localListener, xdstpListener)

	listeners := snap.GetResources(resource.ListenerType)
	assert.Contains(t, listeners, localListener)
	assert.Contains(t, listeners, xdstpListener)

	clusters := snap.GetResources(resource.ClusterType)
	assert.Contains(t, clusters, "foo.default:grpc")
	assert.Contains(t, clusters, "xdstp://alpha/envoy.config.cluster.v3.Cluster/foo.default:grpc")

	// Both clusters MUST have ServiceName set so gRPC's xDS client accepts
	// new-style names. Verify the value matches the matching CLA name.
	localCluster := clusters["foo.default:grpc"].(*clusterv3.Cluster)
	xdstpCluster := clusters["xdstp://alpha/envoy.config.cluster.v3.Cluster/foo.default:grpc"].(*clusterv3.Cluster)
	assert.Equal(t, "foo.default:grpc", localCluster.EdsClusterConfig.ServiceName)
	assert.Equal(t, "xdstp://alpha/envoy.config.endpoint.v3.ClusterLoadAssignment/foo.default:grpc", xdstpCluster.EdsClusterConfig.ServiceName)
}

func TestSnapshotter_LocalOnlyMode_StoresOnlyLocalResources(t *testing.T) {
	kubeSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "grpc", Port: 50051}},
		},
	}

	client := fake.NewClientset(kubeSvc)
	s := New(client, "", nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = s.Start(ctx) }()

	const localListener = "foo.default:50051"
	snap := waitForSnapshot(t, s.servicesCache, localListener)

	listeners := snap.GetResources(resource.ListenerType)
	assert.Contains(t, listeners, localListener)
	for name := range listeners {
		assert.NotContains(t, name, "xdstp://", "local-only mode must not emit xdstp resources")
	}
}

// newThreeNamespacesClient returns a fake clientset with the same Service and
// Endpoints in namespaces team-a, team-b and team-c.
func newThreeNamespacesClient() *fake.Clientset {
	return fake.NewClientset(
		makeService("foo", "team-a", "grpc", 50051),
		makeService("foo", "team-b", "grpc", 50051),
		makeService("foo", "team-c", "grpc", 50051),
		makeEndpoints("foo", "team-a", "10.0.0.1", "grpc", 50051),
		makeEndpoints("foo", "team-b", "10.0.0.2", "grpc", 50051),
		makeEndpoints("foo", "team-c", "10.0.0.3", "grpc", 50051),
	)
}

func TestSnapshotter_Namespaces_WatchesOnlyListedNamespaces(t *testing.T) {
	client := newThreeNamespacesClient()
	s := New(client, "", []string{"team-a", "team-b"})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = s.Start(ctx) }()

	services := waitForSnapshot(t, s.servicesCache, "foo.team-a:50051", "foo.team-b:50051")
	assert.NotContains(t, services.GetResources(resource.ListenerType), "foo.team-c:50051")

	endpoints := waitForResources(t, s.endpointsCache, resource.EndpointType, "foo.team-a:grpc", "foo.team-b:grpc")
	assert.NotContains(t, endpoints.GetResources(resource.EndpointType), "foo.team-c:grpc")

	// Every list and watch must be namespaced, so a Role in each listed
	// namespace is enough and no ClusterRole is needed.
	for _, action := range client.Actions() {
		assert.Contains(t, []string{"team-a", "team-b"}, action.GetNamespace(),
			"%s %s must be namespaced", action.GetVerb(), action.GetResource().Resource)
	}
}

func TestSnapshotter_Namespaces_WatchesAllNamespacesByDefault(t *testing.T) {
	client := newThreeNamespacesClient()
	s := New(client, "", nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() { _ = s.Start(ctx) }()

	waitForSnapshot(t, s.servicesCache, "foo.team-a:50051", "foo.team-b:50051", "foo.team-c:50051")
	waitForResources(t, s.endpointsCache, resource.EndpointType, "foo.team-a:grpc", "foo.team-b:grpc", "foo.team-c:grpc")
}
