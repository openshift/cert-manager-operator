package istiocsr

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openshift/cert-manager-operator/pkg/testutil"
)

// recordingCache is a cache.Cache that records the kinds a controller requests informers for
// and serves informers that never deliver events. Only the methods used to start watches are
// implemented; the embedded nil Cache panics on anything else.
type recordingCache struct {
	cache.Cache

	scheme *runtime.Scheme
	mu     sync.Mutex
	kinds  sets.Set[string]
}

func (c *recordingCache) GetInformer(_ context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	gvk, err := apiutil.GVKForObject(obj, c.scheme)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kinds.Insert(gvk.Kind)
	return idleInformer{}, nil
}

func (c *recordingCache) Start(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func (c *recordingCache) WaitForCacheSync(context.Context) bool {
	return true
}

func (c *recordingCache) requested() sets.Set[string] {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kinds.Clone()
}

// idleInformer is a synced informer without objects.
type idleInformer struct {
	cache.Informer
}

func (idleInformer) AddEventHandlerWithOptions(toolscache.ResourceEventHandler, toolscache.HandlerOptions) (toolscache.ResourceEventHandlerRegistration, error) {
	return syncedRegistration{}, nil
}

func (idleInformer) HasSynced() bool {
	return true
}

type syncedRegistration struct {
	toolscache.ResourceEventHandlerRegistration
}

func (syncedRegistration) HasSynced() bool {
	return true
}

// TestSetupWithManagerWatches starts the IstioCSR controller with a recording cache and checks
// which kinds it watches: namespaces only for namespace-scoped ConfigMap RBAC, admission
// policies only when the API is served, and every other watch whatever the opt-outs.
func TestSetupWithManagerWatches(t *testing.T) {
	alwaysWatched := []string{
		"IstioCSR", "Certificate", "Deployment", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding",
		"Service", "ServiceAccount", "ConfigMap", "Secret", "NetworkPolicy", "Issuer", "ClusterIssuer",
	}
	tests := []struct {
		name                    string
		admissionPolicy         AdmissionPolicyConfig
		namespacedConfigMapRBAC NamespacedConfigMapRBACConfig
		alsoWatched             []string
	}{
		{
			name:            "defaults watch namespaces and admission policies",
			admissionPolicy: AdmissionPolicyConfig{APIAvailable: true},
			alsoWatched:     []string{"Namespace", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"},
		},
		{
			name:                    "namespace-scoped configmap rbac opt-out does not watch namespaces",
			admissionPolicy:         AdmissionPolicyConfig{APIAvailable: true},
			namespacedConfigMapRBAC: NamespacedConfigMapRBACConfig{Disabled: true},
			alsoWatched:             []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"},
		},
		{
			name:                    "namespace-scoped configmap rbac opt-out without the admission policy api",
			namespacedConfigMapRBAC: NamespacedConfigMapRBACConfig{Disabled: true},
		},
		{
			name:            "admission policy opt-outs keep every watch",
			admissionPolicy: AdmissionPolicyConfig{APIAvailable: true, WritePolicyDisabled: true, ConfigMapPolicyDisabled: true},
			alsoWatched:     []string{"Namespace", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := &recordingCache{scheme: testutil.Scheme, kinds: sets.New[string]()}
			// No request reaches this address: the recording cache serves every informer.
			mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{
				Scheme:                 testutil.Scheme,
				Logger:                 testr.New(t),
				Metrics:                metricsserver.Options{BindAddress: "0"},
				HealthProbeBindAddress: "0",
				Controller:             controllerconfig.Controller{SkipNameValidation: ptr.To(true)},
				NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
					return recorder, nil
				},
			})
			require.NoError(t, err)
			r, err := New(mgr, TLSConfig{}, tt.admissionPolicy, tt.namespacedConfigMapRBAC)
			require.NoError(t, err)
			require.NoError(t, r.SetupWithManager(mgr))

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- mgr.Start(ctx) }()
			t.Cleanup(func() {
				cancel()
				require.NoError(t, <-done)
			})

			want := sets.New(append(alwaysWatched, tt.alsoWatched...)...)
			require.Eventually(t, func() bool { return recorder.requested().Equal(want) }, 10*time.Second, 20*time.Millisecond,
				"watched kinds: got %v, want %v", sets.List(recorder.requested()), sets.List(want))
			// Watches start concurrently; an unexpected one must not show up late either.
			require.Never(t, func() bool { return !recorder.requested().Equal(want) }, 500*time.Millisecond, 20*time.Millisecond,
				"watched kinds changed: got %v, want %v", sets.List(recorder.requested()), sets.List(want))
		})
	}
}
