package istiocsr

import (
	"context"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr/fakes"
)

func testAdmissionPolicyReconciler(t *testing.T, m *fakes.FakeCtrlClient, disabled bool) *AdmissionPolicyReconciler {
	t.Helper()
	return &AdmissionPolicyReconciler{
		ctrlClient: m,
		log:        testr.New(t),
		config: AdmissionPolicyConfig{
			APIAvailable:        true,
			WritePolicyDisabled: disabled,
			OperatorUsername:    testOperatorUsername,
		},
	}
}

// existingWritePolicyObjects makes Exists report the given policy and binding.
func existingWritePolicyObjects(m *fakes.FakeCtrlClient, policy *admissionregistrationv1.ValidatingAdmissionPolicy, binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	m.ExistsCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) (bool, error) {
		switch o := obj.(type) {
		case *admissionregistrationv1.ValidatingAdmissionPolicy:
			if policy == nil {
				return false, nil
			}
			policy.DeepCopyInto(o)
		case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
			if binding == nil {
				return false, nil
			}
			binding.DeepCopyInto(o)
		}
		return true, nil
	})
}

func TestAdmissionPolicyReconcile(t *testing.T) {
	unmanagedPolicy := istioCSRWritePolicyObject(testOperatorUsername)
	unmanagedPolicy.Labels = nil
	unmanagedBinding := istioCSRWritePolicyBindingObject()
	unmanagedBinding.Labels = nil
	driftedPolicy := istioCSRWritePolicyObject(testOperatorUsername)
	driftedPolicy.Spec.Validations[0].Expression = "true"

	tests := []struct {
		name       string
		disabled   bool
		preReq     func(*fakes.FakeCtrlClient)
		wantErr    string
		postAssert func(*testing.T, *fakes.FakeCtrlClient)
	}{
		{
			name: "enabled policy is applied when absent",
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 2, m.PatchCallCount())
				_, obj, patch, opts := m.PatchArgsForCall(0)
				policy, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
				require.True(t, ok, "policy must be applied before the binding, got %T", obj)
				assert.Equal(t, IstioCSRWritePolicyName, policy.GetName())
				assert.Equal(t, client.Apply, patch)
				assert.Contains(t, opts, client.FieldOwner(admissionPolicyFieldOwner))
				assert.Contains(t, opts, client.ForceOwnership)
				_, obj, _, _ = m.PatchArgsForCall(1)
				_, ok = obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				require.True(t, ok, "second apply must be the binding, got %T", obj)
				assert.Zero(t, m.UpdateWithRetryCallCount())
				assert.Zero(t, m.DeleteCallCount())
			},
		},
		{
			name: "enabled policy in desired state is not applied again",
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), istioCSRWritePolicyBindingObject())
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				assert.Zero(t, m.PatchCallCount())
			},
		},
		{
			name: "drifted policy is reapplied",
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, driftedPolicy, istioCSRWritePolicyBindingObject())
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 1, m.PatchCallCount())
				_, obj, _, _ := m.PatchArgsForCall(0)
				policy, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
				require.True(t, ok)
				assert.Equal(t, "authorizer.group('*').resource('*').check('*').allowed()", policy.Spec.Validations[0].Expression)
			},
		},
		{
			name: "policy with a removed managed label is reapplied",
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, unmanagedPolicy, istioCSRWritePolicyBindingObject())
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 1, m.PatchCallCount())
				_, obj, _, _ := m.PatchArgsForCall(0)
				assert.Equal(t, controllerDefaultResourceLabels, obj.GetLabels())
			},
		},
		{
			name: "binding with changed validation actions is reapplied",
			preReq: func(m *fakes.FakeCtrlClient) {
				audited := istioCSRWritePolicyBindingObject()
				audited.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit}
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), audited)
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 1, m.PatchCallCount())
				_, obj, _, _ := m.PatchArgsForCall(0)
				binding, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				require.True(t, ok, "got %T", obj)
				assert.Equal(t, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}, binding.Spec.ValidationActions)
			},
		},
		{
			name: "deleted binding is reapplied",
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), nil)
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 1, m.PatchCallCount())
				_, obj, _, _ := m.PatchArgsForCall(0)
				_, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				assert.True(t, ok)
			},
		},
		{
			name: "apply error is returned",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.PatchReturns(errTestClient)
			},
			wantErr: `failed to apply validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
		{
			name: "lookup error is returned",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsReturns(false, errTestClient)
			},
			wantErr: `failed to check if validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes" exists: test client error`,
		},
		{
			name: "binding apply error is returned",
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), nil)
				m.PatchReturns(errTestClient)
			},
			wantErr: `failed to apply validatingadmissionpolicybinding "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
		{
			name:     "disabled policy removes managed binding and then policy",
			disabled: true,
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), istioCSRWritePolicyBindingObject())
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 2, m.DeleteCallCount())
				_, obj, _ := m.DeleteArgsForCall(0)
				_, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				assert.True(t, ok, "binding must be deleted first, got %T", obj)
				_, obj, _ = m.DeleteArgsForCall(1)
				_, ok = obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
				assert.True(t, ok, "policy must be deleted second, got %T", obj)
				assert.Zero(t, m.PatchCallCount())
			},
		},
		{
			name:     "disabled policy with nothing installed is a no-op",
			disabled: true,
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				assert.Zero(t, m.DeleteCallCount())
				assert.Zero(t, m.PatchCallCount())
			},
		},
		{
			name:     "disabled policy leaves objects without the managed label",
			disabled: true,
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, unmanagedPolicy, unmanagedBinding)
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				assert.Zero(t, m.DeleteCallCount())
			},
		},
		{
			name:     "disabled policy tolerates objects deleted concurrently",
			disabled: true,
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), istioCSRWritePolicyBindingObject())
				m.DeleteReturns(apierrors.NewNotFound(schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}, IstioCSRWritePolicyName))
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				assert.Equal(t, 2, m.DeleteCallCount())
			},
		},
		{
			name:     "disabled policy delete error is returned",
			disabled: true,
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), istioCSRWritePolicyBindingObject())
				m.DeleteReturns(errTestClient)
			},
			wantErr: `failed to delete validatingadmissionpolicybinding "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
		{
			name:     "disabled policy delete error is returned after the binding is removed",
			disabled: true,
			preReq: func(m *fakes.FakeCtrlClient) {
				existingWritePolicyObjects(m, istioCSRWritePolicyObject(testOperatorUsername), istioCSRWritePolicyBindingObject())
				m.DeleteCalls(func(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
					if _, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
						return errTestClient
					}
					return nil
				})
			},
			wantErr: `failed to delete validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &fakes.FakeCtrlClient{}
			if tt.preReq != nil {
				tt.preReq(mock)
			}
			r := testAdmissionPolicyReconciler(t, mock, tt.disabled)
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: IstioCSRWritePolicyName}})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantErr, err.Error())
				return
			}
			require.NoError(t, err)
			if tt.postAssert != nil {
				tt.postAssert(t, mock)
			}
		})
	}
}
