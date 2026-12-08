package operator

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	configv1 "github.com/openshift/api/config/v1"

	v1alpha1 "github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
)

// TestUnifiedManagerStartsWithoutAPIServerCRD is the MicroShift case: Trust
// Manager and IstioCSR are on (their GA defaults) and apiserver.config.openshift.io
// is not installed. Manager creation and cache sync must succeed by skipping
// that cache entry and watch. Object-not-found (kind served, cluster object
// absent) stays on the NotFound path in tlsprofile and is not this test.
//
// This test sets ControllerConfig.APIServerServed directly. RunOperator
// copies discovery into that field via newOperatorControllerConfig; see
// TestNewOperatorControllerConfigUsesDiscoveryResult.
func TestUnifiedManagerStartsWithoutAPIServerCRD(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run the APIServer-absent manager test")
	}

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			"../../config/crd/bases/operator.openshift.io_trustmanagers.yaml",
			"../../config/crd/bases/operator.openshift.io_certmanagers.yaml",
			"../../config/crd/bases/operator.openshift.io_istiocsrs.yaml",
			"../../config/crd/bases/certificates.cert-manager.io-crd.yaml",
			"../../config/crd/bases/issuers.cert-manager.io-crd.yaml",
			"../../config/crd/bases/clusterissuers.cert-manager.io-crd.yaml",
		},
		ErrorIfCRDPathMissing: true,
	}
	restConfig, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, env.Stop())
	})

	ctrl.SetLogger(klog.NewKlogr())
	mgr, err := newControllerManager(restConfig, ControllerConfig{
		EnableTrustManager: true,
		EnableIstioCSR:     true,
		APIServerServed:    false,
	}, managerOptions{
		metricsBindAddress: "127.0.0.1:" + strconv.Itoa(freeLocalPort(t)),
		webhookPort:        freeLocalPort(t),
	})
	require.NoError(t, err)

	gvk := configv1.GroupVersion.WithKind("APIServer")
	_, err = mgr.manager.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	require.Error(t, err, "envtest must not serve apiserver.config.openshift.io")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- mgr.Start(ctx)
	}()

	select {
	case <-mgr.manager.Elected():
	case startErr := <-errCh:
		require.NoError(t, startErr, "manager exited before becoming ready")
	case <-time.After(20 * time.Second):
		t.Fatal("manager was not elected")
	}

	syncCtx, syncCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer syncCancel()
	require.True(t, mgr.manager.GetCache().WaitForCacheSync(syncCtx),
		"cache sync must succeed when APIServer is not served")

	// A synced TrustManager informer returns NotFound for a missing object.
	// This proves the manager listed its watches instead of dying on APIServer.
	err = mgr.manager.GetClient().Get(context.Background(), types.NamespacedName{Name: "cluster"}, &v1alpha1.TrustManager{})
	require.Truef(t, apierrors.IsNotFound(err), "TrustManager cache must sync without APIServer, got %v", err)

	cancel()
	select {
	case startErr := <-errCh:
		if startErr != nil && !errors.Is(startErr, context.Canceled) {
			require.NoError(t, startErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("manager did not stop after cancel")
	}
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}
