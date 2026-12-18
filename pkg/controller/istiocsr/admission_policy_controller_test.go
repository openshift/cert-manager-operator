package istiocsr

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/controller/common/fakes"
)

var (
	policyResource  = schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicies"}
	bindingResource = schema.GroupResource{Group: "admissionregistration.k8s.io", Resource: "validatingadmissionpolicybindings"}
)

// writePolicyFakeState holds the live IstioCSR write policy and binding, and policy objects
// with other names. The cache view (Exists) returns only objects with the managed-resource
// label, as the operator cache does; direct reads return every object.
type writePolicyFakeState struct {
	policy  *admissionregistrationv1.ValidatingAdmissionPolicy
	binding *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	// others holds policies and bindings with other names, keyed by policyObjectKey.
	others map[string]client.Object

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
	// deletePreconditions holds the preconditions of each Delete call, in order.
	deletePreconditions []metav1.Preconditions
}

func policyObjectKey(obj client.Object, name string) string {
	return fmt.Sprintf("%T/%s", obj, name)
}

func (s *writePolicyFakeState) lookup(obj client.Object, name string) client.Object {
	if name != IstioCSRWritePolicyName {
		return s.others[policyObjectKey(obj, name)]
	}
	switch obj.(type) {
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		if s.policy != nil {
			return s.policy
		}
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		if s.binding != nil {
			return s.binding
		}
	}
	return nil
}

func (s *writePolicyFakeState) store(obj client.Object) {
	if obj.GetName() != IstioCSRWritePolicyName {
		if s.others == nil {
			s.others = map[string]client.Object{}
		}
		stored, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			panic(fmt.Sprintf("unsupported object type %T", obj))
		}
		s.others[policyObjectKey(obj, obj.GetName())] = stored
		return
	}
	switch o := obj.(type) {
	case *admissionregistrationv1.ValidatingAdmissionPolicy:
		s.policy = o.DeepCopy()
	case *admissionregistrationv1.ValidatingAdmissionPolicyBinding:
		s.binding = o.DeepCopy()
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
		live := s.lookup(obj, key.Name)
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
		if s.lookup(obj, obj.GetName()) != nil {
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
	m.DeleteCalls(func(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
		s.deleted = append(s.deleted, obj)
		deleteOptions := &client.DeleteOptions{}
		deleteOptions.ApplyOptions(opts)
		if deleteOptions.Preconditions != nil {
			s.deletePreconditions = append(s.deletePreconditions, *deleteOptions.Preconditions)
		} else {
			s.deletePreconditions = append(s.deletePreconditions, metav1.Preconditions{})
		}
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
		live := s.lookup(obj, key.Name)
		if live == nil {
			return notFoundFor(obj, key.Name)
		}
		copyInto(live, obj)
		return nil
	})
}

// testAdmissionPolicyReconciler returns a reconciler with the opt-outs from config, for a
// cluster that serves the admission policy API.
func testAdmissionPolicyReconciler(t *testing.T, m *fakes.FakeCtrlClient, reader objectReader, config AdmissionPolicyConfig) *AdmissionPolicyReconciler {
	t.Helper()
	config.APIAvailable = true
	config.OperatorUsername = testOperatorUsername
	return &AdmissionPolicyReconciler{
		CtrlClient: m,
		log:        testr.New(t),
		apiReader:  reader,
		config:     config,
	}
}

func desiredWritePolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	return istioCSRWritePolicyObject(testOperatorUsername)
}

// manualPlacementPolicy returns a synthetic policy with the IstioCSR write policy name, as a
// cluster administrator might create by hand: it has none of the operator labels, limits
// IstioCSR to one hardcoded namespace and uses settings the operator does not set.
func manualPlacementPolicy() *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            IstioCSRWritePolicyName,
			UID:             "manual-policy-uid",
			ResourceVersion: "11",
			Labels:          map[string]string{"example.com/team": "platform"},
			Annotations:     map[string]string{"example.com/note": "created by hand"},
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Ignore),
			ParamKind:     &admissionregistrationv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"},
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{
					namedRule([]admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						"operator.openshift.io", "istiocsrs", admissionregistrationv1.NamespacedScope),
				},
			},
			Validations: []admissionregistrationv1.Validation{{Expression: "object.metadata.namespace == 'istio-system'"}},
		},
	}
}

// manualPlacementBinding returns a synthetic binding with the IstioCSR write policy name and
// none of the operator labels, whose spec differs from the operator's in every field.
func manualPlacementBinding() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:            IstioCSRWritePolicyName,
			UID:             "manual-binding-uid",
			ResourceVersion: "12",
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        "example-other-policy",
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn, admissionregistrationv1.Audit},
			ParamRef: &admissionregistrationv1.ParamRef{
				Name:                    "example-params",
				Namespace:               "istio-system",
				ParameterNotFoundAction: ptr.To(admissionregistrationv1.DenyAction),
			},
			MatchResources: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "istio-system"}},
			},
		},
	}
}

// configMapPolicyObjects returns the ConfigMap create policy and binding keyed for
// writePolicyFakeState.others, with the labels the IstioCSR reconcile sets when managed is true
// and without any labels otherwise.
func configMapPolicyObjects(managed bool) map[string]client.Object {
	labels := map[string]string{common.ManagedResourceLabelKey: RequestEnqueueLabelValue, istiocsrNamespaceMappingLabelName: testIstioCSRNamespace}
	if !managed {
		labels = nil
	}
	policy := configMapCreatePolicyObject(serviceaccount.MakeUsername(testIstioCSRNamespace, operandServiceAccountName()), labels)
	binding := configMapCreatePolicyBindingObject(labels)
	return map[string]client.Object{
		policyObjectKey(policy, ConfigMapCreatePolicyName):  policy,
		policyObjectKey(binding, ConfigMapCreatePolicyName): binding,
	}
}

// unrelatedPolicyObjects returns a managed and an unlabeled policy with other names, which the
// reconciler must never change.
func unrelatedPolicyObjects() map[string]client.Object {
	managed := desiredWritePolicy()
	managed.Name = "example-unrelated-managed"
	unlabeled := manualPlacementPolicy()
	unlabeled.Name = "example-unrelated-unlabeled"
	return map[string]client.Object{
		policyObjectKey(managed, managed.Name):     managed,
		policyObjectKey(unlabeled, unlabeled.Name): unlabeled,
	}
}

// withObjects returns the union of the object maps.
func withObjects(objectSets ...map[string]client.Object) map[string]client.Object {
	merged := map[string]client.Object{}
	for _, set := range objectSets {
		maps.Copy(merged, set)
	}
	return merged
}

// objectNames returns the policyObjectKey of each object, in order.
func objectNames(objs []client.Object) []string {
	names := make([]string, 0, len(objs))
	for _, obj := range objs {
		names = append(names, policyObjectKey(obj, obj.GetName()))
	}
	return names
}

func policyID(name string) string {
	return policyObjectKey(&admissionregistrationv1.ValidatingAdmissionPolicy{}, name)
}

func bindingID(name string) string {
	return policyObjectKey(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, name)
}

func TestAdmissionPolicyReconcile(t *testing.T) {
	unlabeled := func(obj client.Object) client.Object {
		obj.SetLabels(nil)
		return obj
	}

	tests := []struct {
		name       string
		config     AdmissionPolicyConfig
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
			name: "same-named policy without the managed label is adopted with an update",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: unlabeled(desiredWritePolicy()).(*admissionregistrationv1.ValidatingAdmissionPolicy)}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Equal(t, []string{bindingID(IstioCSRWritePolicyName)}, objectNames(s.created),
					"the direct read must find the policy, so only the absent binding is created")
				assert.Equal(t, 1, s.createAttempts)
				assert.Empty(t, s.deleted)
				require.Len(t, s.updated, 1, "only the labels differ, so only the policy is updated")
				assert.True(t, isOperatorManaged(s.policy))
				assert.True(t, labelsContain(s.policy.Labels, controllerDefaultResourceLabels))
			},
		},
		{
			name: "unlabeled policy and binding with a different spec are adopted in place",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: manualPlacementPolicy(), binding: manualPlacementBinding()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Zero(t, s.createAttempts, "adopted objects are updated, never created again")
				assert.Empty(t, s.deleted, "adopted objects are updated, never deleted")
				require.Len(t, s.updated, 2)
				_, ok := s.updated[0].(*admissionregistrationv1.ValidatingAdmissionPolicy)
				assert.True(t, ok, "the policy must be updated before the binding, got %T", s.updated[0])

				assert.Equal(t, desiredWritePolicy().Spec, s.policy.Spec, "the hardcoded namespace check is replaced")
				assert.Equal(t, types.UID("manual-policy-uid"), s.policy.UID)
				assert.Equal(t, "11", s.policy.ResourceVersion, "the update must carry the live resourceVersion")
				assert.True(t, labelsContain(s.policy.Labels, controllerDefaultResourceLabels))
				assert.Equal(t, "platform", s.policy.Labels["example.com/team"], "unrelated labels are kept")
				assert.Equal(t, "created by hand", s.policy.Annotations["example.com/note"], "annotations are kept")

				assert.Equal(t, istioCSRWritePolicyBindingObject().Spec, s.binding.Spec)
				assert.Equal(t, IstioCSRWritePolicyName, s.binding.Spec.PolicyName)
				assert.Nil(t, s.binding.Spec.ParamRef)
				assert.Nil(t, s.binding.Spec.MatchResources)
				assert.Equal(t, types.UID("manual-binding-uid"), s.binding.UID)
				assert.Equal(t, "12", s.binding.ResourceVersion)
				assert.True(t, labelsContain(s.binding.Labels, controllerDefaultResourceLabels))
			},
		},
		{
			name: "adoption conflict is retried with a fresh read",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: manualPlacementPolicy(), binding: istioCSRWritePolicyBindingObject(), conflicts: 1}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.updated, 1)
				assert.Equal(t, desiredWritePolicy().Spec, s.policy.Spec)
				assert.True(t, isOperatorManaged(s.policy))
				assert.Equal(t, 3, s.directReads, "the cache miss and each update attempt must read the object directly")
			},
		},
		{
			name: "unlabeled binding is adopted in place while the policy is already managed",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: manualPlacementBinding()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Equal(t, []string{bindingID(IstioCSRWritePolicyName)}, objectNames(s.updated))
				assert.Zero(t, s.createAttempts)
				assert.Empty(t, s.deleted)
				assert.Equal(t, istioCSRWritePolicyBindingObject().Spec, s.binding.Spec)
				assert.Equal(t, types.UID("manual-binding-uid"), s.binding.UID)
				assert.True(t, isOperatorManaged(s.binding))
			},
		},
		{
			name: "objects with other names are never changed",
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{others: withObjects(unrelatedPolicyObjects(), configMapPolicyObjects(false))}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Equal(t, []string{
					policyID(IstioCSRWritePolicyName),
					bindingID(IstioCSRWritePolicyName),
				}, objectNames(s.created))
				assert.Empty(t, s.updated)
				assert.Empty(t, s.deleted)
				assert.Equal(t, withObjects(unrelatedPolicyObjects(), configMapPolicyObjects(false)), s.others)
			},
		},
		{
			name: "managed configmap create policy is left to the istiocsr reconcile while enabled",
			state: func() *writePolicyFakeState {
				drifted := configMapPolicyObjects(true)
				for _, obj := range drifted {
					if policy, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy); ok {
						policy.Spec.Validations[0].Expression = "true"
					}
				}
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(), others: drifted}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.created)
				assert.Empty(t, s.updated)
				assert.Empty(t, s.deleted)
			},
		},
		{
			name:   "configmap policy opt-out removes the managed configmap binding and then policy and keeps the write policy",
			config: AdmissionPolicyConfig{ConfigMapPolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{others: withObjects(configMapPolicyObjects(true), unrelatedPolicyObjects())}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Equal(t, []string{
					bindingID(ConfigMapCreatePolicyName),
					policyID(ConfigMapCreatePolicyName),
				}, objectNames(s.deleted))
				assert.Equal(t, []string{
					policyID(IstioCSRWritePolicyName),
					bindingID(IstioCSRWritePolicyName),
				}, objectNames(s.created), "the istiocsr write policy is installed independently")
			},
		},
		{
			name:   "configmap policy opt-out leaves same-named objects without the managed label in place",
			config: AdmissionPolicyConfig{ConfigMapPolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(), others: configMapPolicyObjects(false)}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.deleted)
				assert.Empty(t, s.updated)
				assert.Equal(t, configMapPolicyObjects(false), s.others)
			},
		},
		{
			name:   "both policy opt-outs remove only the managed objects with the policy names",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true, ConfigMapPolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{
					policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(),
					others: withObjects(configMapPolicyObjects(true), unrelatedPolicyObjects()),
				}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Equal(t, []string{
					bindingID(IstioCSRWritePolicyName),
					policyID(IstioCSRWritePolicyName),
					bindingID(ConfigMapCreatePolicyName),
					policyID(ConfigMapCreatePolicyName),
				}, objectNames(s.deleted))
				assert.Empty(t, s.created)
				assert.Empty(t, s.updated)
			},
		},
		{
			name:   "write policy failure does not stop the configmap policy removal",
			config: AdmissionPolicyConfig{ConfigMapPolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{others: configMapPolicyObjects(true)}
			},
			preReq: func(m *fakes.FakeCtrlClient) {
				m.CreateReturns(errTestClient)
			},
			wantErr: `failed to create validatingadmissionpolicy "cert-manager-istiocsr-placement": test client error`,
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Equal(t, []string{bindingID(ConfigMapCreatePolicyName), policyID(ConfigMapCreatePolicyName)}, objectNames(s.deleted),
					"the configmap binding and policy are removed even though the write policy failed")
			},
		},
		{
			name:   "managed objects are deleted with preconditions from the cached copy",
			config: AdmissionPolicyConfig{ConfigMapPolicyDisabled: true},
			state: func() *writePolicyFakeState {
				objs := configMapPolicyObjects(true)
				for _, obj := range objs {
					obj.SetUID(types.UID("uid-" + fmt.Sprintf("%T", obj)))
					obj.SetResourceVersion("41")
				}
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(), others: objs}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.deletePreconditions, 2)
				for i, obj := range s.deleted {
					assert.Equal(t, metav1.Preconditions{
						UID:             ptr.To(types.UID("uid-" + fmt.Sprintf("%T", obj))),
						ResourceVersion: ptr.To("41"),
					}, s.deletePreconditions[i], "a delete must not remove an object that changed since it was cached")
				}
			},
		},
		{
			name:   "configmap policy removal failure is returned and the write policy is still applied",
			config: AdmissionPolicyConfig{ConfigMapPolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{others: configMapPolicyObjects(true), deleteErr: errTestClient}
			},
			wantErr: `failed to delete validatingadmissionpolicybinding "cert-manager-istio-csr-configmap-create": test client error`,
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Len(t, s.created, 2)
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
			wantErr: `failed to check if validatingadmissionpolicy "cert-manager-istiocsr-placement" exists: test client error`,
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
			wantErr: `failed to create validatingadmissionpolicy "cert-manager-istiocsr-placement": test client error`,
		},
		{
			name:  "lookup error is returned",
			state: func() *writePolicyFakeState { return &writePolicyFakeState{} },
			preReq: func(m *fakes.FakeCtrlClient) {
				m.ExistsReturns(false, errTestClient)
			},
			wantErr: `failed to check if validatingadmissionpolicy "cert-manager-istiocsr-placement" exists: test client error`,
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
			wantErr: `failed to restore validatingadmissionpolicy "cert-manager-istiocsr-placement": test client error`,
		},
		{
			name:   "disabled policy removes managed binding and then policy",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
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
			name:   "disabled policy deletes managed objects with preconditions from the cached copy",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
			state: func() *writePolicyFakeState {
				policy, binding := desiredWritePolicy(), istioCSRWritePolicyBindingObject()
				for _, obj := range []client.Object{policy, binding} {
					obj.SetUID(types.UID("uid-" + fmt.Sprintf("%T", obj)))
					obj.SetResourceVersion("41")
				}
				return &writePolicyFakeState{policy: policy, binding: binding}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				require.Len(t, s.deletePreconditions, 2)
				for i, obj := range s.deleted {
					assert.Equal(t, metav1.Preconditions{
						UID:             ptr.To(types.UID("uid-" + fmt.Sprintf("%T", obj))),
						ResourceVersion: ptr.To("41"),
					}, s.deletePreconditions[i], "a delete must not remove an object that changed since it was cached")
				}
			},
		},
		{
			name:   "disabled policy with nothing installed is a no-op",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
			state:  func() *writePolicyFakeState { return &writePolicyFakeState{} },
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.deleted)
				assert.Empty(t, s.created)
			},
		},
		{
			name:   "disabled policy does not see objects without the managed label",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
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
			name:   "disabled policy neither adopts nor removes a hand-made policy and binding",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: manualPlacementPolicy(), binding: manualPlacementBinding()}
			},
			postAssert: func(t *testing.T, s *writePolicyFakeState) {
				assert.Empty(t, s.deleted)
				assert.Empty(t, s.updated)
				assert.Zero(t, s.createAttempts)
				assert.Equal(t, manualPlacementPolicy(), s.policy)
				assert.Equal(t, manualPlacementBinding(), s.binding)
			},
		},
		{
			name:   "disabled policy tolerates objects deleted concurrently",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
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
			name:   "disabled policy delete error is returned",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(), deleteErr: errTestClient}
			},
			wantErr: `failed to delete validatingadmissionpolicybinding "cert-manager-istiocsr-placement": test client error`,
		},
		{
			name:   "disabled policy delete error is returned after the binding is removed",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
			state: func() *writePolicyFakeState {
				return &writePolicyFakeState{
					policy: desiredWritePolicy(), binding: istioCSRWritePolicyBindingObject(), deleteErr: errTestClient,
					deleteErrFor: func(obj client.Object) bool {
						_, ok := obj.(*admissionregistrationv1.ValidatingAdmissionPolicy)
						return ok
					},
				}
			},
			wantErr: `failed to delete validatingadmissionpolicy "cert-manager-istiocsr-placement": test client error`,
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
			r := testAdmissionPolicyReconciler(t, mock, state.reader(), tt.config)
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

// TestAdmissionPolicyReconcileAdoptionIsIdempotent checks that a hand-made policy and binding
// with the IstioCSR write policy name are updated once and then left alone, and that objects
// with other names are never changed.
func TestAdmissionPolicyReconcileAdoptionIsIdempotent(t *testing.T) {
	mock := &fakes.FakeCtrlClient{}
	state := &writePolicyFakeState{
		policy:  manualPlacementPolicy(),
		binding: manualPlacementBinding(),
		others:  withObjects(unrelatedPolicyObjects(), configMapPolicyObjects(false)),
	}
	state.install(mock)
	r := testAdmissionPolicyReconciler(t, mock, state.reader(), AdmissionPolicyConfig{})
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: IstioCSRWritePolicyName}}

	_, err := r.Reconcile(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, state.updated, 2, "the first reconcile adopts the policy and the binding")

	for range 2 {
		_, err = r.Reconcile(context.Background(), request)
		require.NoError(t, err)
	}
	assert.Len(t, state.updated, 2, "adopted objects in the desired state are not updated again")
	assert.Zero(t, state.createAttempts)
	assert.Empty(t, state.deleted)
	assert.Equal(t, withObjects(unrelatedPolicyObjects(), configMapPolicyObjects(false)), state.others)
}

func TestAdmissionPolicyReconcilerWatchedObjects(t *testing.T) {
	object := func(name string) client.Object {
		return &admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	tests := []struct {
		name   string
		config AdmissionPolicyConfig
		want   map[string]bool
	}{
		{
			name: "defaults watch only the istiocsr write policy",
			want: map[string]bool{IstioCSRWritePolicyName: true, ConfigMapCreatePolicyName: false, "example-unrelated": false},
		},
		{
			name:   "write policy opt-out still watches the write policy so managed objects are removed",
			config: AdmissionPolicyConfig{WritePolicyDisabled: true},
			want:   map[string]bool{IstioCSRWritePolicyName: true, ConfigMapCreatePolicyName: false, "example-unrelated": false},
		},
		{
			name:   "configmap policy opt-out also watches the configmap create policy",
			config: AdmissionPolicyConfig{ConfigMapPolicyDisabled: true},
			want:   map[string]bool{IstioCSRWritePolicyName: true, ConfigMapCreatePolicyName: true, "example-unrelated": false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testAdmissionPolicyReconciler(t, &fakes.FakeCtrlClient{}, nil, tt.config)
			for name, want := range tt.want {
				assert.Equal(t, want, r.watchedObject(object(name)), name)
			}
		})
	}
}

// TestEnsureWritePolicyObjectAdoptsOnlyTheReservedName checks that an object without the
// managed-resource label is adopted only under the IstioCSR write policy name.
func TestEnsureWritePolicyObjectAdoptsOnlyTheReservedName(t *testing.T) {
	const otherName = "example-other-name"
	unlabeledPolicy := manualPlacementPolicy()
	unlabeledPolicy.Name = otherName
	mock := &fakes.FakeCtrlClient{}
	state := &writePolicyFakeState{others: map[string]client.Object{policyID(otherName): unlabeledPolicy}}
	state.install(mock)
	r := testAdmissionPolicyReconciler(t, mock, state.reader(), AdmissionPolicyConfig{})

	desired := desiredWritePolicy()
	desired.Name = otherName
	err := ensureWritePolicyObject(context.Background(), r, desired,
		func() *admissionregistrationv1.ValidatingAdmissionPolicy {
			return &admissionregistrationv1.ValidatingAdmissionPolicy{}
		},
		validatingAdmissionPolicyKind, admissionPolicySpecModified,
		func(dst, src *admissionregistrationv1.ValidatingAdmissionPolicy) { dst.Spec = *src.Spec.DeepCopy() })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not changing validatingadmissionpolicy example-other-name that is not managed by the operator")
	assert.True(t, common.IsRetryRequiredError(err))
	assert.Empty(t, state.updated)
	assert.Zero(t, state.createAttempts)
	assert.Equal(t, unlabeledPolicy, state.others[policyID(otherName)])
}
