package istiocsr

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr/fakes"
)

func TestUpdateStatusRefusesReplacedUID(t *testing.T) {
	const (
		uidA types.UID = "uid-a"
		uidB types.UID = "uid-b"
	)

	t.Run("same UID status write succeeds", func(t *testing.T) {
		r := testReconciler(t)
		changed := testIstioCSR()
		changed.UID = uidA
		changed.Status.IstioCSRImage = image

		var statusWrites int
		var written *v1alpha1.IstioCSR
		mock := &fakes.FakeCtrlClient{}
		mock.GetCalls(func(ctx context.Context, ns types.NamespacedName, obj client.Object) error {
			o := obj.(*v1alpha1.IstioCSR)
			current := testIstioCSR()
			current.UID = uidA
			current.DeepCopyInto(o)
			return nil
		})
		mock.StatusUpdateCalls(func(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			statusWrites++
			written = obj.(*v1alpha1.IstioCSR).DeepCopy()
			return nil
		})
		r.ctrlClient = mock

		require.NoError(t, r.updateStatus(context.Background(), changed))
		assert.Equal(t, 1, statusWrites)
		require.NotNil(t, written)
		assert.Equal(t, uidA, written.UID)
		assert.Equal(t, image, written.Status.IstioCSRImage)
	})

	t.Run("replacement UID refuses status inheritance", func(t *testing.T) {
		r := testReconciler(t)
		changed := testIstioCSR()
		changed.UID = uidA
		changed.Status.IstioCSRImage = image

		var statusWrites int
		mock := &fakes.FakeCtrlClient{}
		mock.GetCalls(func(ctx context.Context, ns types.NamespacedName, obj client.Object) error {
			o := obj.(*v1alpha1.IstioCSR)
			current := testIstioCSR()
			current.UID = uidB
			current.DeepCopyInto(o)
			return nil
		})
		mock.StatusUpdateCalls(func(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			statusWrites++
			return nil
		})
		r.ctrlClient = mock

		err := r.updateStatus(context.Background(), changed)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "was replaced")
		assert.Equal(t, 0, statusWrites)
	})
}

func TestUpdateStatusSameEmptyUIDsStillAllowed(t *testing.T) {
	// Legacy unit fixtures often omit UID on both sides; "" == "" must still work.
	r := testReconciler(t)
	changed := testIstioCSR()
	changed.Status.IstioCSRImage = image

	var statusWrites int
	mock := &fakes.FakeCtrlClient{}
	mock.GetCalls(func(ctx context.Context, ns types.NamespacedName, obj client.Object) error {
		testIstioCSR().DeepCopyInto(obj.(*v1alpha1.IstioCSR))
		return nil
	})
	mock.StatusUpdateCalls(func(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
		statusWrites++
		return nil
	})
	r.ctrlClient = mock

	require.NoError(t, r.updateStatus(context.Background(), changed))
	assert.Equal(t, 1, statusWrites)
}
