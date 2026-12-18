package istiocsr

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"

	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr/fakes"
)

const testOperatorUsername = "system:serviceaccount:cert-manager-operator:cert-manager-operator-controller-manager"

func TestBoolEnvDisabledHelpers(t *testing.T) {
	tests := []struct {
		name         string
		value        *string
		wantDisabled bool
		wantErr      bool
	}{
		{name: "unset keeps the feature enabled"},
		{name: "empty keeps the feature enabled", value: ptr.To("")},
		{name: "true disables the feature", value: ptr.To("true"), wantDisabled: true},
		{name: "TRUE disables the feature", value: ptr.To("TRUE"), wantDisabled: true},
		{name: "1 disables the feature", value: ptr.To("1"), wantDisabled: true},
		{name: "false keeps the feature enabled", value: ptr.To("false")},
		{name: "0 keeps the feature enabled", value: ptr.To("0")},
		{name: "unparsable value keeps the feature enabled and reports an error", value: ptr.To("maybe"), wantErr: true},
	}
	helpers := []struct {
		envName string
		fromEnv func(func(string) (string, bool)) (bool, error)
	}{
		{DisableIstioCSRWritePolicyEnvVarName, WritePolicyDisabledFromEnv},
		{DisableIstioCSRConfigMapCreatePolicyEnvVarName, ConfigMapCreatePolicyDisabledFromEnv},
		{DisableIstioCSRNamespacedRBACEnvVarName, NamespacedRBACDisabledFromEnv},
	}
	for _, helper := range helpers {
		for _, tt := range tests {
			t.Run(helper.envName+"/"+tt.name, func(t *testing.T) {
				lookup := func(key string) (string, bool) {
					if key != helper.envName || tt.value == nil {
						return "", false
					}
					return *tt.value, true
				}
				disabled, err := helper.fromEnv(lookup)
				assert.Equal(t, tt.wantDisabled, disabled)
				if tt.wantErr {
					require.Error(t, err)
					assert.Contains(t, err.Error(), helper.envName)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestIstioCSRWritePolicyObject(t *testing.T) {
	policy := istioCSRWritePolicyObject(testOperatorUsername)

	assert.Equal(t, IstioCSRWritePolicyName, policy.GetName())
	assert.Equal(t, controllerDefaultResourceLabels, policy.GetLabels())
	assert.Equal(t, ptr.To(admissionregistrationv1.Fail), policy.Spec.FailurePolicy)
	assert.Nil(t, policy.Spec.ParamKind)

	require.NotNil(t, policy.Spec.MatchConstraints)
	require.Len(t, policy.Spec.MatchConstraints.ResourceRules, 1)
	rule := policy.Spec.MatchConstraints.ResourceRules[0]
	assert.Equal(t, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}, rule.Operations)
	assert.Equal(t, []string{"operator.openshift.io"}, rule.APIGroups)
	// The status subresource is not matched, so the operator's status updates are unaffected.
	assert.Equal(t, []string{"istiocsrs"}, rule.Resources)

	require.Len(t, policy.Spec.MatchConditions, 2)
	assert.Equal(t, `request.userInfo.username != "`+testOperatorUsername+`"`, policy.Spec.MatchConditions[0].Expression)
	// Updates that leave spec unchanged on an IstioCSR being deleted (finalizer removal) are
	// not matched, so deletion can complete.
	assert.Equal(t, "!(request.operation == 'UPDATE' && has(oldObject.metadata.deletionTimestamp) && object.spec == oldObject.spec)",
		policy.Spec.MatchConditions[1].Expression)

	require.Len(t, policy.Spec.Validations, 1)
	validation := policy.Spec.Validations[0]
	// The check has no namespace, so only cluster-scoped grants of every verb on every
	// resource pass it.
	assert.Equal(t, "authorizer.group('*').resource('*').check('*').allowed()", validation.Expression)
	assert.NotContains(t, validation.Expression, "namespace")
	assert.Equal(t, ptr.To(metav1.StatusReasonForbidden), validation.Reason)
	assert.NotEmpty(t, validation.Message)
	assert.NotContains(t, validation.Message, DisableIstioCSRWritePolicyEnvVarName)
}

func TestIstioCSRWritePolicyBindingObject(t *testing.T) {
	binding := istioCSRWritePolicyBindingObject()

	assert.Equal(t, IstioCSRWritePolicyName, binding.GetName())
	assert.Equal(t, IstioCSRWritePolicyName, binding.Spec.PolicyName)
	assert.Equal(t, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}, binding.Spec.ValidationActions)
	assert.Nil(t, binding.Spec.ParamRef)
	assert.Equal(t, controllerDefaultResourceLabels, binding.GetLabels())
}

func TestConfigMapCreatePolicyObject(t *testing.T) {
	username := "system:serviceaccount:istiocsr-test-ns:cert-manager-istio-csr"
	policy := configMapCreatePolicyObject(username, map[string]string{"app": "cert-manager-istio-csr"})

	assert.Equal(t, ConfigMapCreatePolicyName, policy.GetName())
	assert.Equal(t, ptr.To(admissionregistrationv1.Fail), policy.Spec.FailurePolicy)
	require.Len(t, policy.Spec.MatchConstraints.ResourceRules, 1)
	rule := policy.Spec.MatchConstraints.ResourceRules[0]
	assert.Equal(t, []admissionregistrationv1.OperationType{admissionregistrationv1.Create}, rule.Operations)
	assert.Equal(t, []string{""}, rule.APIGroups)
	assert.Equal(t, []string{"configmaps"}, rule.Resources)

	require.Len(t, policy.Spec.MatchConditions, 1)
	assert.Equal(t, `request.userInfo.username == "`+username+`"`, policy.Spec.MatchConditions[0].Expression)
	require.Len(t, policy.Spec.Validations, 1)
	assert.Equal(t, `object.metadata.name == "istio-ca-root-cert"`, policy.Spec.Validations[0].Expression)
	assert.Equal(t, ptr.To(metav1.StatusReasonForbidden), policy.Spec.Validations[0].Reason)

	binding := configMapCreatePolicyBindingObject(nil)
	assert.Equal(t, ConfigMapCreatePolicyName, binding.Spec.PolicyName)
	assert.Equal(t, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}, binding.Spec.ValidationActions)
}

func TestHasObjectChangedAdmissionPolicies(t *testing.T) {
	desired := istioCSRWritePolicyObject(testOperatorUsername)
	assert.False(t, hasObjectChanged(desired, desired.DeepCopy()))

	changed := desired.DeepCopy()
	changed.Spec.Validations[0].Expression = "true"
	assert.True(t, hasObjectChanged(desired, changed))

	relabeled := desired.DeepCopy()
	relabeled.Labels = map[string]string{"other": "label"}
	assert.True(t, hasObjectChanged(desired, relabeled))

	binding := istioCSRWritePolicyBindingObject()
	assert.False(t, hasObjectChanged(binding, binding.DeepCopy()))
	audited := binding.DeepCopy()
	audited.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit}
	assert.True(t, hasObjectChanged(binding, audited))
}

func TestCreateOrApplyConfigMapCreatePolicy(t *testing.T) {
	istiocsr := testIstioCSR()
	labels := maps.Clone(controllerDefaultResourceLabels)
	wantLabels := maps.Clone(labels)
	wantLabels[istiocsrNamespaceMappingLabelName] = testIstioCSRNamespace
	wantUsername := "system:serviceaccount:" + testIstioCSRNamespace + ":cert-manager-istio-csr"

	tests := []struct {
		name       string
		preReq     func(*fakes.FakeCtrlClient)
		wantErr    string
		postAssert func(*testing.T, *fakes.FakeCtrlClient)
	}{
		{
			name: "creates policy and binding for the processed istiocsr service account",
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 2, m.CreateCallCount())
				_, obj, _ := m.CreateArgsForCall(0)
				policy, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
				require.True(t, ok, "first create must be the policy, got %T", obj)
				assert.Equal(t, `request.userInfo.username == "`+wantUsername+`"`, policy.Spec.MatchConditions[0].Expression)
				assert.Equal(t, wantLabels, policy.GetLabels())
				_, obj, _ = m.CreateArgsForCall(1)
				binding, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				require.True(t, ok, "second create must be the binding, got %T", obj)
				assert.Equal(t, ConfigMapCreatePolicyName, binding.Spec.PolicyName)
				assert.Zero(t, m.UpdateCallCount())
			},
		},
		{
			name: "objects in desired state are left unchanged",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) (bool, error) {
					switch o := obj.(type) {
					case *admissionregistrationv1.ValidatingAdmissionPolicy:
						configMapCreatePolicyObject(wantUsername, wantLabels).DeepCopyInto(o)
					case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
						configMapCreatePolicyBindingObject(wantLabels).DeepCopyInto(o)
					}
					return true, nil
				})
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				assert.Zero(t, m.CreateCallCount())
				assert.Zero(t, m.UpdateCallCount())
			},
		},
		{
			name: "policy for a service account in another namespace is updated",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) (bool, error) {
					otherLabels := maps.Clone(labels)
					otherLabels[istiocsrNamespaceMappingLabelName] = "previous-ns"
					switch o := obj.(type) {
					case *admissionregistrationv1.ValidatingAdmissionPolicy:
						configMapCreatePolicyObject("system:serviceaccount:previous-ns:cert-manager-istio-csr", otherLabels).DeepCopyInto(o)
					case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
						configMapCreatePolicyBindingObject(otherLabels).DeepCopyInto(o)
					}
					return true, nil
				})
			},
			postAssert: func(t *testing.T, m *fakes.FakeCtrlClient) {
				require.Equal(t, 2, m.UpdateCallCount())
				_, obj, _ := m.UpdateArgsForCall(0)
				policy, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
				require.True(t, ok)
				assert.Contains(t, policy.Spec.MatchConditions[0].Expression, wantUsername)
				assert.Equal(t, testIstioCSRNamespace, policy.GetLabels()[istiocsrNamespaceMappingLabelName])
			},
		},
		{
			name: "lookup error is returned",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsReturns(false, errTestClient)
			},
			wantErr: "failed to check cert-manager-istio-csr-configmap-create validatingadmissionpolicy resource already exists: test client error",
		},
		{
			name: "create error is returned",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.CreateReturns(errTestClient)
			},
			wantErr: "failed to create cert-manager-istio-csr-configmap-create validatingadmissionpolicy resource: test client error",
		},
		{
			name: "binding create error is returned after the policy is created",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.CreateCalls(func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
					if _, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding); ok {
						return errTestClient
					}
					return nil
				})
			},
			wantErr: "failed to create cert-manager-istio-csr-configmap-create validatingadmissionpolicybinding resource: test client error",
		},
		{
			name: "binding update error is returned",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) (bool, error) {
					switch o := obj.(type) {
					case *admissionregistrationv1.ValidatingAdmissionPolicy:
						configMapCreatePolicyObject(wantUsername, wantLabels).DeepCopyInto(o)
					case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
						audited := configMapCreatePolicyBindingObject(wantLabels)
						audited.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit}
						audited.DeepCopyInto(o)
					}
					return true, nil
				})
				m.UpdateReturns(errTestClient)
			},
			wantErr: "failed to update cert-manager-istio-csr-configmap-create validatingadmissionpolicybinding resource: test client error",
		},
		{
			name: "update error is returned",
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) (bool, error) {
					if o, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
						configMapCreatePolicyObject("system:serviceaccount:previous-ns:cert-manager-istio-csr", labels).DeepCopyInto(o)
					}
					return true, nil
				})
				m.UpdateReturns(errTestClient)
			},
			wantErr: "failed to update cert-manager-istio-csr-configmap-create validatingadmissionpolicy resource: test client error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconciler(t)
			mock := &fakes.FakeCtrlClient{}
			if tt.preReq != nil {
				tt.preReq(mock)
			}
			r.ctrlClient = mock
			err := r.createOrApplyConfigMapCreatePolicy(istiocsr.DeepCopy(), labels)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.True(t, strings.Contains(err.Error(), tt.wantErr), "got %q, want %q", err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.postAssert != nil {
				tt.postAssert(t, mock)
			}
		})
	}
}

func TestReconcileIstioCSRDeploymentConfigMapCreatePolicy(t *testing.T) {
	t.Setenv("RELATED_IMAGE_CERT_MANAGER_ISTIOCSR", image)

	tests := []struct {
		name           string
		apiAvailable   bool
		policyDisabled bool
		wantCreates    []string
		wantDeletes    []string
	}{
		{name: "api unavailable creates nothing"},
		{
			name:         "api available creates policy and binding",
			apiAvailable: true,
			wantCreates: []string{
				"*v1.ValidatingAdmissionPolicy/" + ConfigMapCreatePolicyName,
				"*v1.ValidatingAdmissionPolicyBinding/" + ConfigMapCreatePolicyName,
			},
		},
		{
			name:           "opt-out removes existing policy and binding",
			apiAvailable:   true,
			policyDisabled: true,
			wantDeletes: []string{
				"*v1.ValidatingAdmissionPolicyBinding/" + ConfigMapCreatePolicyName,
				"*v1.ValidatingAdmissionPolicy/" + ConfigMapCreatePolicyName,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconciler(t)
			r.admissionPolicy = AdmissionPolicyConfig{
				APIAvailable:                  tt.apiAvailable,
				ConfigMapCreatePolicyDisabled: tt.policyDisabled,
				OperatorUsername:              testOperatorUsername,
			}
			mock := &fakes.FakeCtrlClient{}
			mock.GetCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) error {
				switch o := obj.(type) {
				case *certmanagerv1.Issuer:
					testIssuer().DeepCopyInto(o)
				case *corev1.Secret:
					o.Data = map[string][]byte{istiocsrCAKeyName: []byte("testCAData")}
				}
				return nil
			})
			if tt.policyDisabled {
				mock.ExistsCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) (bool, error) {
					switch o := obj.(type) {
					case *admissionregistrationv1.ValidatingAdmissionPolicy:
						configMapCreatePolicyObject("system:serviceaccount:"+testIstioCSRNamespace+":cert-manager-istio-csr", controllerDefaultResourceLabels).DeepCopyInto(o)
						return true, nil
					case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
						configMapCreatePolicyBindingObject(controllerDefaultResourceLabels).DeepCopyInto(o)
						return true, nil
					}
					return false, nil
				})
			}
			var policyCreates, policyDeletes []string
			mock.CreateCalls(func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
				switch obj.(type) {
				case *admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
					policyCreates = append(policyCreates, fmt.Sprintf("%T/%s", obj, obj.GetName()))
				}
				return nil
			})
			mock.DeleteCalls(func(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
				switch obj.(type) {
				case *admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
					policyDeletes = append(policyDeletes, fmt.Sprintf("%T/%s", obj, obj.GetName()))
				}
				return nil
			})
			r.ctrlClient = mock

			require.NoError(t, r.reconcileIstioCSRDeployment(testIstioCSR(), true))
			assert.Equal(t, tt.wantCreates, policyCreates)
			assert.Equal(t, tt.wantDeletes, policyDeletes)
		})
	}
}
