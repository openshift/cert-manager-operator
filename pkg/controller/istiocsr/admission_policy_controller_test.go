package istiocsr

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/controller/common/fakes"
)

var (
	policyResource  = schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}
	bindingResource = schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicybindings"}
)

// writePolicyFakeState holds live admission policy objects. The cache view (Exists) returns
// only objects with the managed-resource label, as the operator cache does; direct reads
// return every object. Objects are keyed by name so write-policy and ConfigMap-create policy
// can coexist in one fixture.
type writePolicyFakeState struct {
	policy  *admissionregistrationv1.ValidatingAdmissionPolicy
	binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	// cmPolicy and cmBinding are the ConfigMap create policy objects when set.
	cmPolicy  *admissionregistrationv1.ValidatingAdmissionPolicy
	cmBinding *admissionregistrationv1.ValidatingAdmissionPolicyBinding

	// conflicts is the number of Update calls that fail with a conflict before succeeding.
	conflicts int
	// createdConcurrently is installed when Create is called, making the create fail with
	// AlreadyExists as if another writer created the object first.
	createdConcurrently client.Object

	// readErr is returned by direct reads when set; deleteErr is returned by Delete for the
	// kinds deleteErrFor selects (all kinds when nil).
	readErr      error
	deleteErr    error
	deleteErrFor func(client.Object) bool

	directReads    int
	createAttempts int
	created        []client.Object
	updated        []client.Object
	deleted        []client.Object
}

func (s *writePolicyFakeState) lookup(name string, obj client.Object) client.Object {
	switch obj.(type) {
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		switch name {
		case "", IstioCSRWritePolicyName:
			if s.policy != nil {
				return s.policy
			}
		case ConfigMapCreatePolicyName:
			if s.cmPolicy != nil {
				return s.cmPolicy
			}
		}
		if s.policy != nil && s.policy.GetName() == name {
			return s.policy
		}
		if s.cmPolicy != nil && s.cmPolicy.GetName() == name {
			return s.cmPolicy
		}
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		switch name {
		case "", IstioCSRWritePolicyName:
			if s.binding != nil {
				return s.binding
			}
		case ConfigMapCreatePolicyName:
			if s.cmBinding != nil {
				return s.cmBinding
			}
		}
		if s.binding != nil && s.binding.GetName() == name {
			return s.binding
		}
		if s.cmBinding != nil && s.cmBinding.GetName() == name {
			return s.cmBinding
		}
	}
	return nil
}

func (s *writePolicyFakeState) store(obj client.Object) {
	switch o := obj.(type) {
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		switch o.GetName() {
		case ConfigMapCreatePolicyName:
			s.cmPolicy = o.DeepCopy()
		default:
			s.policy = o.DeepCopy()
		}
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		switch o.GetName() {
		case ConfigMapCreatePolicyName:
			s.cmBinding = o.DeepCopy()
		default:
			s.binding = o.DeepCopy()
		}
	}
}

func copyInto(src, dst client.Object) {
	switch d := dst.(type) {
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		src.(*admissionregistrationv1.ValidatingAdmissionPolicy).DeepCopyInto(d)
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		src.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding).DeepCopyInto(d)
	}
}

func notFoundFor(obj client.Object, name string) error {
	if _, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding); ok {
		return apierrors.NewNotFound(bindingResource, name)
	}
	return apierrors.NewNotFound(policyResource, name)
}

func (s *writePolicyFakeState) install(m *fakes.FakeCtrlClient) {
	m.ExistsCalls(func(_ context.Context, key types.NamespacedName, obj client.Object) (bool, error) {
		live := s.lookup(key.Name, obj)
		if live == nil || !isOperatorManaged(live) {
			return false, nil
		}
		copyInto(live, obj)
		return true, nil
	})
	m.CreateCalls(func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
		s.createAttempts++
		if s.createdConcurrently != nil {
			s.store(s.createdConcurrently)
			s.createdConcurrently = nil
		}
		if s.lookup(obj.GetName(), obj) != nil {
			return apierrors.NewAlreadyExists(policyResource, obj.GetName())
		}
		s.created = append(s.created, obj)
		s.store(obj)
		return nil
	})
	m.UpdateCalls(func(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
		if s.conflicts > 0 {
			s.conflicts--
			return apierrors.NewConflict(policyResource, obj.GetName(), fmt.Errorf("the object has been modified"))
		}
		s.updated = append(s.updated, obj)
		s.store(obj)
		return nil
	})
	m.DeleteCalls(func(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
		s.deleted = append(s.deleted, obj)
		if s.deleteErr != nil && (s.deleteErrFor == nil || s.deleteErrFor(obj)) {
			return s.deleteErr
		}
		return nil
	})
}

func (s *writePolicyFakeState) reader() objectReader {
	return readerFunc(func(_ context.Context, key client.ObjectKey, obj client.Object) error {
		s.directReads++
		if s.readErr != nil {
			return s.readErr
		}
		live := s.lookup(key.Name, obj)
		if live == nil {
			return notFoundFor(obj, key.Name)
		}
		copyInto(live, obj)
		return nil
	})
}

func testAdmissionPolicyReconciler(t *testing.T, m *fakes.FakeCtrlClient, reader objectReader, writeDisabled, cmDisabled bool) *AdmissionPolicyReconciler {
	t.Helper()
	return &AdmissionPolicyReconciler{
		CtrlClient: m,
		log:        testr.New(t),
		apiReader:  reader,
		config: AdmissionPolicyConfig{
			APIAvailable:                  true,
			WritePolicyDisabled:           writeDisabled,
			ConfigMapCreatePolicyDisabled: cmDisabled,
			OperatorUsername:              testOperatorUsername,
		},
	}
}

func desiredConfigMapCreatePolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	return configMapCreatePolicyObject("system:serviceaccount:"+testIstioCSRNamespace+":cert-manager-istio-csr", controllerDefaultResourceLabels)
}

func desiredWritePolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	return istioCSRWritePolicyObject(testOperatorUsername)
}

func TestAdmissionPolicyReconcile(t *testing.T) {
	unlabeled := func(obj client.Object) client.Object {
		obj.SetLabels(nil)
		return obj
	}

	tests := []struct {
		name       string
		disabled   bool
		cmDisabled bool
		state      func() *writePolicyFakeState
		preReq     func(*fakes.FakeCtrlClient)
		wantErr    string
		postAssert func(*testing.T, *writePolicyFakeState)
	}{
		{
			name:  "absent policy and binding are created, policy first",
			state: func() *writePolicyFakeState { return &writePolicyFakeState{} },
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.created, 2)
				_, ok := s.created[0].(*admissionregistrationv1.ValidatingAdmissionPolicy)
				assert.True(t, ok, "policy must be created before the binding, got %T", s.created[0])
				_, ok = s.created[1].(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				assert.True(t, ok, "second create must be the binding, got %T", s.created[1])
				assert.Empty(t, s.updated)
			},
		},
		{
			name: "policy and binding in desired state are not written",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.created)
				assert.Empty(t, s.updated)
			},
		},
		{
			name: "changed validation expression is restored in place",
			state: func() *writePolicyFakeState {
				drifted := desiredWritePolicy()
				drifted.Spec.Validations[0].Expression = "true"
				return &writePolicyFakeState{policy: drifted, binding: istioCSRWritePolicyBindingObject()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.updated, 1)
				assert.Equal(t, desiredWritePolicy().Spec, s.policy.Spec)
				assert.Empty(t, s.created)
				assert.Empty(t, s.deleted)
			},
		},
		{
			name: "match condition added by another writer is removed",
			state: func() *writePolicyFakeState {
				drifted := desiredWritePolicy()
				drifted.Spec.MatchConditions = append(drifted.Spec.MatchConditions,
					admissionregistrationv1.MatchCondition{Name: "added-elsewhere", Expression: "true"})
				return &writePolicyFakeState{policy: drifted, binding: istioCSRWritePolicyBindingObject()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.updated, 1)
				assert.Equal(t, desiredWritePolicy().Spec.MatchConditions, s.policy.Spec.MatchConditions)
			},
		},
		{
			name: "match resources added to the binding are removed",
			state: func() *writePolicyFakeState {
				drifted := istioCSRWritePolicyBindingObject()
				drifted.Spec.MatchResources = &admissionregistrationv1.MatchResources{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"example.com/added": "true"}},
				}
				drifted.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit}
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: drifted}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.updated, 1)
				assert.Equal(t, istioCSRWritePolicyBindingObject().Spec, s.binding.Spec)
				assert.Nil(t, s.binding.Spec.MatchResources)
			},
		},
		{
			name: "restore keeps other metadata and adds missing operator labels",
			state: func() *writePolicyFakeState {
				drifted := desiredWritePolicy()
				drifted.Spec.Validations[0].Expression = "true"
				drifted.ResourceVersion = "7"
				drifted.Annotations = map[string]string{"example.com/note": "kept"}
				drifted.Labels = map[string]string{
					common.ManagedResourceLabelKey: RequestEnqueueLabelValue,
					"example.com/extra":            "kept",
				}
				return &writePolicyFakeState{policy: drifted, binding: istioCSRWritePolicyBindingObject()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.updated, 1)
				assert.Equal(t, "7", s.policy.ResourceVersion, "the update must carry the live resourceVersion")
				assert.Equal(t, "kept", s.policy.Annotations["example.com/note"])
				assert.Equal(t, "kept", s.policy.Labels["example.com/extra"])
				assert.True(t, labelsContain(s.policy.Labels, controllerDefaultResourceLabels))
				assert.Equal(t, desiredWritePolicy().Spec, s.policy.Spec)
			},
		},
		{
			name: "update conflict is retried with a fresh read",
			state: func() *writePolicyFakeState {
				drifted := desiredWritePolicy()
				drifted.Spec.Validations[0].Expression = "true"
				return &writePolicyFakeState{policy: drifted, binding: istioCSRWritePolicyBindingObject(), conflicts: 1}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.updated, 1)
				assert.Equal(t, desiredWritePolicy().Spec, s.policy.Spec)
				assert.Equal(t, 2, s.directReads, "each update attempt must read the object directly")
			},
		},
		{
			name: "object created concurrently is reconciled instead of failing",
			state: func() *writePolicyFakeState {
				drifted := desiredWritePolicy()
				drifted.Spec.Validations[0].Expression = "true"
				return &writePolicyFakeState{createdConcurrently: drifted, binding: istioCSRWritePolicyBindingObject()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.created)
				require.Len(t, s.updated, 1)
				assert.Equal(t, desiredWritePolicy().Spec, s.policy.Spec)
			},
		},
		{
			name: "same-named policy without the managed label is reported and left unchanged",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: unlabeled(desiredWritePolicy()).(*admissionregistrationv1.ValidatingAdmissionPolicy)}
			},
			wantErr: "not changing validatingadmissionpolicy cert-manager-istiocsr-cluster-admin-writes that is not managed by the operator",
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Zero(t, s.createAttempts, "the direct read must find the object before any create")
				assert.Empty(t, s.updated)
			},
		},
		{
			name: "missing operator label with an in-sync spec is restored",
			state: func() *writePolicyFakeState {
				relabeled := desiredWritePolicy()
				delete(relabeled.Labels, "app.kubernetes.io/part-of")
				return &writePolicyFakeState{policy: relabeled, binding: istioCSRWritePolicyBindingObject()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.updated, 1)
				assert.True(t, labelsContain(s.policy.Labels, controllerDefaultResourceLabels))
			},
		},
		{
			name: "direct read error is returned",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{readErr: errTestClient}
			},
			wantErr: `failed to check if validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes" exists: test client error`,
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Zero(t, s.createAttempts)
			},
		},
		{
			name:  "create error is returned",
			state: func() *writePolicyFakeState { return &writePolicyFakeState{} },
			preReq: func(m *fakes.FakeCtrlClient) {
				m.CreateReturns(errTestClient)
			},
			wantErr: `failed to create validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
		{
			name:  "lookup error is returned",
			state: func() *writePolicyFakeState { return &writePolicyFakeState{} },
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsReturns(false, errTestClient)
			},
			wantErr: `failed to check if validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes" exists: test client error`,
		},
		{
			name: "update error is returned",
			state: func() *writePolicyFakeState {
				drifted := desiredWritePolicy()
				drifted.Spec.Validations[0].Expression = "true"
				return &writePolicyFakeState{policy: drifted}
			},
			preReq: func(m *fakes.FakeCtrlClient) {
				m.UpdateReturns(errTestClient)
			},
			wantErr: `failed to restore validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
		{
			name:     "disabled policy removes managed binding and then policy",
			disabled: true,
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.deleted, 2)
				_, ok := s.deleted[0].(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				assert.True(t, ok, "binding must be deleted first, got %T", s.deleted[0])
				_, ok = s.deleted[1].(*admissionregistrationv1.ValidatingAdmissionPolicy)
				assert.True(t, ok, "policy must be deleted second, got %T", s.deleted[1])
				assert.Empty(t, s.created)
				assert.Empty(t, s.updated)
			},
		},
		{
			name:     "disabled policy with nothing installed is a no-op",
			disabled: true,
			state:    func() *writePolicyFakeState { return &writePolicyFakeState{} },
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.deleted)
				assert.Empty(t, s.created)
			},
		},
		{
			name:     "disabled policy does not see objects without the managed label",
			disabled: true,
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{
					policy:  unlabeled(desiredWritePolicy()).(*admissionregistrationv1.ValidatingAdmissionPolicy),
					binding: unlabeled(istioCSRWritePolicyBindingObject()).(*admissionregistrationv1.ValidatingAdmissionPolicyBinding),
				}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.deleted)
			},
		},
		{
			name:     "disabled policy tolerates objects deleted concurrently",
			disabled: true,
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{
					policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(),
					deleteErr: apierrors.NewNotFound(policyResource, IstioCSRWritePolicyName),
				}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Len(t, s.deleted, 2, "a binding already gone must not stop the policy delete")
			},
		},
		{
			name:     "disabled policy delete error is returned",
			disabled: true,
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(), deleteErr: errTestClient}
			},
			wantErr: `failed to delete validatingadmissionpolicybinding "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
		{
			name:     "disabled policy delete error is returned after the binding is removed",
			disabled: true,
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{
					policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(), deleteErr: errTestClient,
					deleteErrFor: func(obj client.Object) bool {
						_, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
						return ok
					},
				}
			},
			wantErr: `failed to delete validatingadmissionpolicy "cert-manager-istiocsr-cluster-admin-writes": test client error`,
		},
		{
			name:       "configmap create opt-out removes managed binding and then policy without an istiocsr",
			cmDisabled: true,
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{
					policy:    desiredWritePolicy(),
					binding:   istioCSRWritePolicyBindingObject(),
					cmPolicy:  desiredConfigMapCreatePolicy(),
					cmBinding: configMapCreatePolicyBindingObject(controllerDefaultResourceLabels),
				}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.deleted, 2)
				assert.Equal(t, ConfigMapCreatePolicyName, s.deleted[0].GetName())
				_, ok := s.deleted[0].(*admissionregistrationv1.ValidatingAdmissionPolicyBinding)
				assert.True(t, ok, "configmap binding must be deleted first, got %T", s.deleted[0])
				assert.Equal(t, ConfigMapCreatePolicyName, s.deleted[1].GetName())
				_, ok = s.deleted[1].(*admissionregistrationv1.ValidatingAdmissionPolicy)
				assert.True(t, ok, "configmap policy must be deleted second, got %T", s.deleted[1])
				assert.Empty(t, s.created)
			},
		},
		{
			name:       "configmap create opt-out with nothing installed is a no-op",
			cmDisabled: true,
			state:      func() *writePolicyFakeState { return &writePolicyFakeState{} },
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.deleted)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &fakes.FakeCtrlClient{}
			state := tt.state()
			state.install(mock)
			if tt.preReq != nil {
				tt.preReq(mock)
			}
			r := testAdmissionPolicyReconciler(t, mock, state.reader(), tt.disabled, tt.cmDisabled)
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: IstioCSRWritePolicyName}})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.postAssert != nil {
				tt.postAssert(t, state)
			}
		})
	}
}
