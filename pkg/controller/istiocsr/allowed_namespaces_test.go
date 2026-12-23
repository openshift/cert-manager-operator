package istiocsr

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr/fakes"
)

func TestAllowedNamespacesFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want []string
	}{
		{
			name: "absent means no allowed namespaces",
			env:  nil,
			want: nil,
		},
		{
			name: "empty means no allowed namespaces",
			env:  map[string]string{IstioCSRAllowedNamespacesEnvVarName: ""},
			want: nil,
		},
		{
			name: "single namespace",
			env:  map[string]string{IstioCSRAllowedNamespacesEnvVarName: "istio-system"},
			want: []string{"istio-system"},
		},
		{
			name: "multiple namespaces with whitespace",
			env:  map[string]string{IstioCSRAllowedNamespacesEnvVarName: " istio-system , mesh-ns , "},
			want: []string{"istio-system", "mesh-ns"},
		},
		{
			name: "only commas and spaces yields empty",
			env:  map[string]string{IstioCSRAllowedNamespacesEnvVarName: " , , "},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lookup := func(key string) (string, bool) {
				if tt.env == nil {
					return "", false
				}
				value, ok := tt.env[key]
				return value, ok
			}
			assert.Equal(t, tt.want, AllowedNamespacesFromEnv(lookup))
		})
	}
}

func TestIsNamespaceAllowed(t *testing.T) {
	assert.False(t, isNamespaceAllowed("istio-system", nil))
	assert.False(t, isNamespaceAllowed("istio-system", []string{}))
	assert.False(t, isNamespaceAllowed("other", []string{"istio-system"}))
	assert.True(t, isNamespaceAllowed("istio-system", []string{"istio-system", "mesh-ns"}))
}

func TestReconcileAllowedNamespacesGate(t *testing.T) {
	t.Setenv("RELATED_IMAGE_CERT_MANAGER_ISTIOCSR", "registry.redhat.io/cert-manager/cert-manager-istio-csr-rhel9:latest")

	tests := []struct {
		name                string
		allowedNamespaces   []string
		seedStatus          func(*v1alpha1.IstioCSR)
		wantReadyFalse      bool
		wantReadyMessage    string
		wantFinalizerUpdate bool
		wantReconcileCreate bool
	}{
		{
			name:              "unprocessed with empty allowlist is rejected without finalizer",
			allowedNamespaces: nil,
			wantReadyFalse:    true,
			wantReadyMessage:  "namespace istiocsr-test-ns is not in ISTIOCSR_ALLOWED_NAMESPACES: ; istiocsr istiocsr-test-ns/istiocsr-test-resource will not be processed",
		},
		{
			name:              "unprocessed outside allowlist is rejected without finalizer",
			allowedNamespaces: []string{"istio-system"},
			wantReadyFalse:    true,
			wantReadyMessage:  "namespace istiocsr-test-ns is not in ISTIOCSR_ALLOWED_NAMESPACES: istio-system; istiocsr istiocsr-test-ns/istiocsr-test-resource will not be processed",
		},
		{
			name:                "unprocessed in allowlist proceeds to reconcile",
			allowedNamespaces:   []string{testIstioCSRNamespace},
			wantFinalizerUpdate: true,
			wantReconcileCreate: true,
		},
		{
			name:              "processed outside allowlist still reconciles",
			allowedNamespaces: []string{"istio-system"},
			seedStatus: func(istiocsr *v1alpha1.IstioCSR) {
				istiocsr.Status.IstioCSRImage = "registry.redhat.io/cert-manager/cert-manager-istio-csr-rhel9:latest"
			},
			wantFinalizerUpdate: true,
			wantReconcileCreate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconciler(t)
			r.admissionPolicy.AllowedNamespaces = tt.allowedNamespaces

			seed := func() *v1alpha1.IstioCSR {
				istiocsr := testIstioCSR()
				if tt.seedStatus != nil {
					tt.seedStatus(istiocsr)
				}
				return istiocsr
			}

			var statusUpdated *v1alpha1.IstioCSR
			var finalizerUpdates, creates int
			mock := &fakes.FakeCtrlClient{}
			mock.GetCalls(func(ctx context.Context, ns types.NamespacedName, obj client.Object) error {
				switch o := obj.(type) {
				case *v1alpha1.IstioCSR:
					seed().DeepCopyInto(o)
				case *appsv1.Deployment:
					deployment := testDeployment()
					deployment.DeepCopyInto(o)
				}
				return nil
			})
			mock.UpdateWithRetryCalls(func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
				if _, ok := obj.(*v1alpha1.IstioCSR); ok {
					finalizerUpdates++
				}
				return nil
			})
			mock.StatusUpdateCalls(func(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if o, ok := obj.(*v1alpha1.IstioCSR); ok {
					statusUpdated = o.DeepCopy()
				}
				return nil
			})
			mock.ExistsCalls(func(ctx context.Context, ns types.NamespacedName, obj client.Object) (bool, error) {
				switch o := obj.(type) {
				case *appsv1.Deployment:
					deployment := testDeployment()
					deployment.DeepCopyInto(o)
				}
				return true, nil
			})
			mock.CreateCalls(func(ctx context.Context, obj client.Object, option ...client.CreateOption) error {
				creates++
				switch o := obj.(type) {
				case *rbacv1.ClusterRoleBinding:
					roleBinding := testClusterRoleBinding()
					roleBinding.DeepCopyInto(o)
				}
				return nil
			})
			mock.ListCalls(func(ctx context.Context, list client.ObjectList, option ...client.ListOption) error {
				if l, ok := list.(*v1alpha1.IstioCSRList); ok {
					l.Items = []v1alpha1.IstioCSR{*seed()}
				}
				return nil
			})
			r.ctrlClient = mock

			istiocsr := testIstioCSR()
			_, err := r.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: istiocsr.GetName(), Namespace: istiocsr.GetNamespace()},
			})
			require.NoError(t, err)

			if tt.wantReadyFalse {
				require.NotNil(t, statusUpdated)
				cond := statusUpdated.Status.GetCondition(v1alpha1.Ready)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, v1alpha1.ReasonFailed, cond.Reason)
				assert.Equal(t, tt.wantReadyMessage, cond.Message)
				assert.Empty(t, statusUpdated.Status.IstioCSRImage)
				assert.Equal(t, 0, finalizerUpdates)
				assert.Equal(t, 0, creates)
				return
			}

			if tt.wantFinalizerUpdate {
				assert.Greater(t, finalizerUpdates, 0)
			}
			if tt.wantReconcileCreate {
				require.NotNil(t, statusUpdated)
				cond := statusUpdated.Status.GetCondition(v1alpha1.Ready)
				require.NotNil(t, cond)
				assert.Equal(t, metav1.ConditionTrue, cond.Status)
				assert.NotEmpty(t, statusUpdated.Status.IstioCSRImage)
			}
		})
	}
}

func TestHasReconciledOperandImage(t *testing.T) {
	assert.False(t, hasReconciledOperandImage(testIstioCSR()))

	withImage := testIstioCSR()
	withImage.Status.IstioCSRImage = "registry.example/istiocsr:latest"
	assert.True(t, hasReconciledOperandImage(withImage))

	// Annotation alone does not set status.istioCSRImage (forgeable).
	withAnnotation := testIstioCSR()
	withAnnotation.Annotations = map[string]string{controllerProcessedAnnotation: "true"}
	assert.False(t, hasReconciledOperandImage(withAnnotation))
}
