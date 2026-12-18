package istiocsr

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/controller/common/fakes"
)

var roleResource = schema.GroupResource{Group: rbacv1.GroupName, Resource: "roles"}

// managedObjectFakeState holds live objects by "<kind>:<namespace>/<name>". The cache view
// (Exists) returns only objects with the managed-resource label; direct reads return all of them.
type managedObjectFakeState struct {
	live map[string]client.Object
	// notCached lists live objects the cache has not observed yet.
	notCached map[string]bool
	// conflicts is the number of Update calls that fail with a conflict before succeeding.
	conflicts int
	// createdConcurrently is stored when Create is called, so the create fails with AlreadyExists.
	createdConcurrently client.Object

	// readErr is returned by direct reads when set.
	readErr error

	directReads    int
	createAttempts int
	created        []client.Object
	updated        []client.Object
	deleted        []client.Object
	deleteOpts     [][]client.DeleteOption
}

func liveKey(obj client.Object, key client.ObjectKey) string {
	return fmt.Sprintf("%s:%s/%s", objectKind(obj), key.Namespace, key.Name)
}

func copyObject(src, dst client.Object) {
	switch d := dst.(type) {
	case *rbacv1.Role:
		src.(*rbacv1.Role).DeepCopyInto(d)
	case *rbacv1.RoleBinding:
		src.(*rbacv1.RoleBinding).DeepCopyInto(d)
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		src.(*admissionregistrationv1.ValidatingAdmissionPolicy).DeepCopyInto(d)
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		src.(*admissionregistrationv1.ValidatingAdmissionPolicyBinding).DeepCopyInto(d)
	default:
		panic(fmt.Sprintf("unsupported type %T", dst))
	}
}

func (s *managedObjectFakeState) put(obj client.Object) {
	stored := newObjectLike(obj)
	copyObject(obj, stored)
	s.live[liveKey(obj, client.ObjectKeyFromObject(obj))] = stored
}

func (s *managedObjectFakeState) install(r *Reconciler, m *fakes.FakeCtrlClient) {
	if s.live == nil {
		s.live = map[string]client.Object{}
	}
	m.ExistsCalls(func(_ context.Context, key types.NamespacedName, obj client.Object) (bool, error) {
		found, ok := s.live[liveKey(obj, key)]
		if !ok || !isOperatorManaged(found) || s.notCached[liveKey(obj, key)] {
			return false, nil
		}
		copyObject(found, obj)
		return true, nil
	})
	m.CreateCalls(func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
		s.createAttempts++
		if s.createdConcurrently != nil {
			s.put(s.createdConcurrently)
			s.createdConcurrently = nil
		}
		if _, ok := s.live[liveKey(obj, client.ObjectKeyFromObject(obj))]; ok {
			return apierrors.NewAlreadyExists(roleResource, obj.GetName())
		}
		s.created = append(s.created, obj)
		s.put(obj)
		return nil
	})
	m.UpdateCalls(func(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
		if s.conflicts > 0 {
			s.conflicts--
			return apierrors.NewConflict(roleResource, obj.GetName(), fmt.Errorf("the object has been modified"))
		}
		s.updated = append(s.updated, obj)
		s.put(obj)
		return nil
	})
	m.DeleteCalls(func(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
		s.deleted = append(s.deleted, obj)
		s.deleteOpts = append(s.deleteOpts, opts)
		delete(s.live, liveKey(obj, client.ObjectKeyFromObject(obj)))
		return nil
	})
	r.apiReader = readerFunc(func(_ context.Context, key client.ObjectKey, obj client.Object) error {
		s.directReads++
		if s.readErr != nil {
			return s.readErr
		}
		found, ok := s.live[liveKey(obj, key)]
		if !ok {
			return apierrors.NewNotFound(roleResource, key.Name)
		}
		copyObject(found, obj)
		return nil
	})
	r.CtrlClient = m
}

func desiredGrantRole() *rbacv1.Role {
	role, _ := testNamespacedGrants("ns-a", testIstioCSRNamespace)
	return &role
}

func desiredGrantBinding() *rbacv1.RoleBinding {
	_, binding := testNamespacedGrants("ns-a", testIstioCSRNamespace)
	return &binding
}

func TestCreateOrUpdateObject(t *testing.T) {
	tests := []struct {
		name        string
		desired     func() client.Object
		state       func() *managedObjectFakeState
		wantChanged bool
		wantErr     string
		// wantNonCollision marks errors that are not collision reports.
		wantNonCollision bool
		postAssert       func(*testing.T, *managedObjectFakeState)
	}{
		{
			name:        "absent object is created",
			desired:     func() client.Object { return desiredGrantRole() },
			state:       func() *managedObjectFakeState { return &managedObjectFakeState{} },
			wantChanged: true,
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Len(t, s.created, 1)
				assert.Empty(t, s.updated)
			},
		},
		{
			name:    "managed object not yet cached and in desired state is left unchanged",
			desired: func() client.Object { return desiredGrantRole() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}, notCached: map[string]bool{}}
				s.put(desiredGrantRole())
				s.notCached[liveKey(&rbacv1.Role{}, client.ObjectKey{Namespace: "ns-a", Name: NamespacedConfigMapRBACName})] = true
				return s
			},
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Zero(t, s.createAttempts, "the direct read must find the object before any create")
				assert.Empty(t, s.updated)
				assert.Equal(t, 1, s.directReads, "the cache miss must be confirmed with a direct read")
			},
		},
		{
			name:    "same-named role without the managed label is reported and left unchanged",
			desired: func() client.Object { return desiredGrantRole() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}}
				s.put(desiredGrantRole())
				s.live[liveKey(&rbacv1.Role{}, client.ObjectKey{Namespace: "ns-a", Name: NamespacedConfigMapRBACName})].SetLabels(nil)
				return s
			},
			wantErr: "not changing role ns-a/cert-manager-istio-csr-configmap that is not managed by the operator",
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Zero(t, s.createAttempts, "an unmanaged object found by the direct read must not be created over")
				assert.Empty(t, s.updated)
				assert.Empty(t, s.deleted)
				assert.Equal(t, 1, s.directReads)
			},
		},
		{
			name:    "managed object visible only to a direct read is updated, not created",
			desired: func() client.Object { return desiredGrantRole() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}, notCached: map[string]bool{}}
				drifted := desiredGrantRole()
				drifted.Rules = append(drifted.Rules, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"delete"}})
				s.put(drifted)
				// The managed label is present, but the cache has not observed the object yet.
				s.notCached[liveKey(&rbacv1.Role{}, client.ObjectKey{Namespace: "ns-a", Name: NamespacedConfigMapRBACName})] = true
				return s
			},
			wantChanged: true,
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Zero(t, s.createAttempts, "the direct read must find the object before any create")
				require.Len(t, s.updated, 1)
				assert.Equal(t, namespacedConfigMapRules(), s.updated[0].(*rbacv1.Role).Rules)
			},
		},
		{
			name:    "object created concurrently is reconciled after AlreadyExists",
			desired: func() client.Object { return desiredGrantRole() },
			state: func() *managedObjectFakeState {
				drifted := desiredGrantRole()
				drifted.Rules = nil
				return &managedObjectFakeState{createdConcurrently: drifted}
			},
			wantChanged: true,
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Empty(t, s.created)
				require.Len(t, s.updated, 1)
				assert.Equal(t, namespacedConfigMapRules(), s.updated[0].(*rbacv1.Role).Rules)
			},
		},
		{
			name:    "unmanaged object created concurrently is reported and left unchanged",
			desired: func() client.Object { return desiredGrantRole() },
			state: func() *managedObjectFakeState {
				foreign := desiredGrantRole()
				foreign.Labels = map[string]string{"owner": "someone-else"}
				return &managedObjectFakeState{createdConcurrently: foreign}
			},
			wantErr: "not changing role ns-a/cert-manager-istio-csr-configmap that is not managed by the operator",
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Empty(t, s.updated)
			},
		},
		{
			name:    "update conflict is retried with a fresh read",
			desired: func() client.Object { return desiredGrantRole() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}, conflicts: 1}
				drifted := desiredGrantRole()
				drifted.Rules = nil
				drifted.ResourceVersion = "3"
				s.put(drifted)
				return s
			},
			wantChanged: true,
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				require.Len(t, s.updated, 1)
				assert.Equal(t, "3", s.updated[0].GetResourceVersion())
				assert.Equal(t, 2, s.directReads, "each update attempt must read the object directly")
			},
		},
		{
			name:    "rolebinding with a different roleRef is deleted with preconditions and created again",
			desired: func() client.Object { return desiredGrantBinding() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}}
				old := desiredGrantBinding()
				old.RoleRef.Name = "something-else"
				old.UID = "uid-1"
				old.ResourceVersion = "5"
				s.put(old)
				return s
			},
			wantChanged: true,
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				require.Len(t, s.deleted, 1)
				require.Len(t, s.deleteOpts[0], 1)
				preconditions, ok := s.deleteOpts[0][0].(client.Preconditions)
				require.True(t, ok, "delete must carry preconditions, got %T", s.deleteOpts[0][0])
				assert.Equal(t, "uid-1", string(*preconditions.UID))
				assert.Equal(t, "5", *preconditions.ResourceVersion)
				require.Len(t, s.created, 1)
				assert.Equal(t, NamespacedConfigMapRBACName, s.created[0].(*rbacv1.RoleBinding).RoleRef.Name)
			},
		},
		{
			name: "configmap policy missed by the cache without the managed label is reported",
			desired: func() client.Object {
				return configMapCreatePolicyObject("system:serviceaccount:istiocsr-test-ns:cert-manager-istio-csr", controllerDefaultResourceLabels)
			},
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}}
				foreign := configMapCreatePolicyObject("system:serviceaccount:other:cert-manager-istio-csr", nil)
				s.put(foreign)
				return s
			},
			wantErr: "not changing validatingadmissionpolicy cert-manager-istio-csr-configmap-create that is not managed by the operator",
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Zero(t, s.createAttempts)
				assert.Empty(t, s.updated)
			},
		},
		{
			name:    "rolebinding without the managed label and a different roleRef is never deleted",
			desired: func() client.Object { return desiredGrantBinding() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}}
				foreign := desiredGrantBinding()
				foreign.Labels = nil
				foreign.RoleRef.Name = "something-else"
				s.put(foreign)
				return s
			},
			wantErr: "not changing rolebinding ns-a/cert-manager-istio-csr-configmap that is not managed by the operator",
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Empty(t, s.deleted)
				assert.Zero(t, s.createAttempts)
			},
		},
		{
			name:    "managed rolebinding not yet cached with a different roleRef is replaced",
			desired: func() client.Object { return desiredGrantBinding() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}, notCached: map[string]bool{}}
				old := desiredGrantBinding()
				old.RoleRef.Name = "something-else"
				s.put(old)
				s.notCached[liveKey(&rbacv1.RoleBinding{}, client.ObjectKey{Namespace: "ns-a", Name: NamespacedConfigMapRBACName})] = true
				return s
			},
			wantChanged: true,
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				require.Len(t, s.deleted, 1)
				require.Len(t, s.created, 1)
				assert.Empty(t, s.updated)
			},
		},
		{
			name:    "rolebinding recreated with a different roleRef after the delete is retried later",
			desired: func() client.Object { return desiredGrantBinding() },
			state: func() *managedObjectFakeState {
				s := &managedObjectFakeState{live: map[string]client.Object{}}
				old := desiredGrantBinding()
				old.RoleRef.Name = "something-else"
				s.put(old)
				s.createdConcurrently = old.DeepCopy()
				return s
			},
			wantErr: "waiting to reconcile rolebinding ns-a/cert-manager-istio-csr-configmap",
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Empty(t, s.updated, "an immutable roleRef must not be updated")
			},
		},
		{
			name:    "direct read error is returned",
			desired: func() client.Object { return desiredGrantRole() },
			state: func() *managedObjectFakeState {
				return &managedObjectFakeState{readErr: errTestClient}
			},
			wantErr:          "failed to check ns-a/cert-manager-istio-csr-configmap role resource already exists: test client error",
			wantNonCollision: true,
			postAssert: func(t *testing.T, s *managedObjectFakeState) {
				assert.Zero(t, s.createAttempts)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconciler(t)
			state := tt.state()
			state.install(r, &fakes.FakeCtrlClient{})
			desired := tt.desired()
			changed, err := r.createOrUpdateObject(desired, newObjectLike(desired), objectKindName(desired))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				if !tt.wantNonCollision {
					assert.True(t, common.IsRetryRequiredError(err), "a collision must be retried, got %v", err)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantChanged, changed)
			}
			if tt.postAssert != nil {
				tt.postAssert(t, state)
			}
		})
	}
}

// objectKindName returns the kind name the controllers use in messages for obj.
func objectKindName(obj client.Object) string {
	switch obj.(type) {
	case *rbacv1.Role:
		return roleKind
	case *rbacv1.RoleBinding:
		return roleBindingKind
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		return validatingAdmissionPolicyKind
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		return validatingAdmissionPolicyBindingKind
	default:
		panic(fmt.Sprintf("unsupported type %T", obj))
	}
}

func TestJoinReconcileErrors(t *testing.T) {
	retryErr := common.NewRetryRequiredError(errTestClient, "retry")
	irrecoverableErr := common.NewIrrecoverableError(errTestClient, "irrecoverable")

	assert.NoError(t, joinReconcileErrors(nil, nil))
	assert.Same(t, retryErr, joinReconcileErrors(nil, retryErr))

	both := joinReconcileErrors(irrecoverableErr, retryErr)
	require.Error(t, both)
	assert.True(t, common.IsRetryRequiredError(both), "a retryable error keeps the combined error retryable")
	assert.Contains(t, both.Error(), "irrecoverable")
	assert.Contains(t, both.Error(), "retry")

	allIrrecoverable := joinReconcileErrors(irrecoverableErr, common.NewIrrecoverableError(errTestClient, "second"))
	assert.True(t, common.IsIrrecoverableError(allIrrecoverable))

	many := make([]error, 0, 8)
	for i := range 8 {
		many = append(many, fmt.Errorf("error %d", i))
	}
	capped := joinReconcileErrors(many...)
	assert.Contains(t, capped.Error(), "8 errors occurred")
	assert.Contains(t, capped.Error(), "error 4")
	assert.NotContains(t, capped.Error(), "error 5")
	assert.Contains(t, capped.Error(), "and 3 more errors")
}
