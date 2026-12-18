package istiocsr

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/controller/common/fakes"
	"github.com/openshift/cert-manager-operator/pkg/operator/assets"
)

const testSelectorLabel = "cert-manager.io/test-ca-injection"

// rbacFakeState backs a FakeCtrlClient with synthetic namespaces and namespaced RBAC objects,
// and records create, update and delete calls in order.
type rbacFakeState struct {
	namespaces   []corev1.Namespace
	roles        []rbacv1.Role
	roleBindings []rbacv1.RoleBinding
	// existing maps "<kind>:<namespace>/<name>" to the object Exists reports.
	existing map[string]client.Object
	listErr  error
	// createErrs, updateErrs and deleteErrs map "<kind>:<namespace>/<name>" to the error
	// returned for it.
	createErrs map[string]error
	updateErrs map[string]error
	deleteErrs map[string]error

	calls   []string
	created map[string]client.Object
	updated map[string]client.Object
}

func objectKind(obj client.Object) string {
	switch obj.(type) {
	case *rbacv1.Role:
		return "Role"
	case *rbacv1.RoleBinding:
		return "RoleBinding"
	case *rbacv1.ClusterRole:
		return "ClusterRole"
	case *rbacv1.ClusterRoleBinding:
		return "ClusterRoleBinding"
	default:
		return fmt.Sprintf("%T", obj)
	}
}

func objectRef(obj client.Object) string {
	name := obj.GetName()
	if name == "" {
		name = obj.GetGenerateName()
	}
	return fmt.Sprintf("%s:%s/%s", objectKind(obj), obj.GetNamespace(), name)
}

func (s *rbacFakeState) install(m *fakes.FakeCtrlClient) {
	s.created = map[string]client.Object{}
	s.updated = map[string]client.Object{}
	m.ListCalls(func(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
		listOptions := &client.ListOptions{}
		listOptions.ApplyOptions(opts)
		matches := func(obj client.Object) bool {
			return listOptions.LabelSelector == nil || listOptions.LabelSelector.Matches(labels.Set(obj.GetLabels()))
		}
		switch l := list.(type) {
		case *corev1.NamespaceList:
			if s.listErr != nil {
				return s.listErr
			}
			l.Items = slices.Clone(s.namespaces)
		case *rbacv1.RoleList:
			for i := range s.roles {
				if matches(&s.roles[i]) {
					l.Items = append(l.Items, s.roles[i])
				}
			}
		case *rbacv1.RoleBindingList:
			for i := range s.roleBindings {
				if matches(&s.roleBindings[i]) {
					l.Items = append(l.Items, s.roleBindings[i])
				}
			}
		}
		return nil
	})
	m.ExistsCalls(func(_ context.Context, key types.NamespacedName, obj client.Object) (bool, error) {
		found, ok := s.existing[fmt.Sprintf("%s:%s/%s", objectKind(obj), key.Namespace, key.Name)]
		if !ok {
			return false, nil
		}
		switch o := obj.(type) {
		case *rbacv1.Role:
			found.(*rbacv1.Role).DeepCopyInto(o)
		case *rbacv1.RoleBinding:
			found.(*rbacv1.RoleBinding).DeepCopyInto(o)
		case *rbacv1.ClusterRole:
			found.(*rbacv1.ClusterRole).DeepCopyInto(o)
		}
		return true, nil
	})
	m.CreateCalls(func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
		ref := objectRef(obj)
		if err := s.createErrs[ref]; err != nil {
			return err
		}
		// Like the API server, assign a name to objects created with generateName. Calls are
		// recorded under the generateName key so ordering assertions stay stable.
		if obj.GetName() == "" && obj.GetGenerateName() != "" {
			obj.SetName(obj.GetGenerateName() + strings.ToLower(objectKind(obj)))
		}
		s.calls = append(s.calls, "create "+ref)
		s.created[ref] = obj
		return nil
	})
	recordUpdate := func(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
		if err := s.updateErrs[objectRef(obj)]; err != nil {
			return err
		}
		s.calls = append(s.calls, "update "+objectRef(obj))
		s.updated[objectRef(obj)] = obj
		return nil
	}
	// The ClusterRole path updates with UpdateWithRetry; managed namespaced objects are updated
	// with Update after a direct read.
	m.UpdateWithRetryCalls(recordUpdate)
	m.UpdateCalls(recordUpdate)
	m.DeleteCalls(func(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
		if err := s.deleteErrs[objectRef(obj)]; err != nil {
			return err
		}
		s.calls = append(s.calls, "delete "+objectRef(obj))
		return nil
	})
}

func (s *rbacFakeState) callIndex(t *testing.T, call string) int {
	t.Helper()
	i := slices.Index(s.calls, call)
	require.GreaterOrEqual(t, i, 0, "expected call %q in %v", call, s.calls)
	return i
}

func testNamespace(name string, labels map[string]string) corev1.Namespace {
	return corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func testNamespacedGrants(namespace, istiocsrNamespace string) (rbacv1.Role, rbacv1.RoleBinding) {
	r := &Reconciler{}
	role := r.getNamespacedConfigMapRoleObject(istiocsrNamespace, namespace, controllerDefaultResourceLabels)
	binding := r.getNamespacedConfigMapRoleBindingObject(istiocsrNamespace, namespace, "cert-manager-istio-csr", controllerDefaultResourceLabels)
	return *role, *binding
}

const testExistingClusterRoleName = "cert-manager-istio-csr-existing"

// namespaceTerminatingError is the API server response to a create in a terminating namespace.
func namespaceTerminatingError() error {
	err := apierrors.NewForbidden(schema.GroupResource{Group: rbacv1.GroupName, Resource: "roles"}, NamespacedConfigMapRBACName, fmt.Errorf("namespace is being terminated"))
	err.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause}}
	return err
}

func existingClusterRole(rules []rbacv1.PolicyRule) *rbacv1.ClusterRole {
	r := &Reconciler{}
	clusterRole := r.getClusterRoleObject(testIstioCSRNamespace, controllerDefaultResourceLabels, false)
	clusterRole.SetName(testExistingClusterRoleName)
	clusterRole.SetGenerateName("")
	clusterRole.Rules = rules
	return clusterRole
}

func bindataClusterRoleRules(t *testing.T) []rbacv1.PolicyRule {
	t.Helper()
	return common.DecodeObjBytes[*rbacv1.ClusterRole](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(clusterRoleAssetName)).Rules
}

func drainEvents(recorder record.EventRecorder) []string {
	fake, ok := recorder.(*record.FakeRecorder)
	if !ok {
		return nil
	}
	var events []string
	for {
		select {
		case e := <-fake.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

func TestClusterRoleRulesForNamespaceScopedConfigMaps(t *testing.T) {
	bindataRules := bindataClusterRoleRules(t)
	scoped := clusterRoleRulesForNamespaceScopedConfigMaps(bindataRules)

	require.NotEmpty(t, scoped)
	assert.Equal(t, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"list", "watch"}}, scoped[0])
	for _, rule := range scoped[1:] {
		assert.NotContains(t, rule.Resources, "configmaps", "only the list/watch rule may grant configmaps: %+v", rule)
	}
	// Every non-ConfigMap rule from the generated ClusterRole is kept unchanged.
	for _, rule := range bindataRules {
		if slices.Contains(rule.Resources, "configmaps") {
			continue
		}
		assert.Contains(t, scoped, rule)
	}
}

func TestClusterRoleRulesForNamespaceScopedConfigMapsSharedRule(t *testing.T) {
	shared := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps", "secrets"}, Verbs: []string{"get"}}}
	scoped := clusterRoleRulesForNamespaceScopedConfigMaps(shared)
	assert.Equal(t, []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
	}, scoped)
	assert.Equal(t, []string{"configmaps", "secrets"}, shared[0].Resources, "the input rules must not be modified")
}

func TestNamespaceSelectorValidation(t *testing.T) {
	tests := []struct {
		name           string
		selector       string
		wantConfigured bool
		wantErr        string
	}{
		{name: "unset selector selects every namespace"},
		{name: "blank selector selects every namespace, like an unset one", selector: "   "},
		{name: "equality selector", selector: "maistra.io/member-of=istio-system", wantConfigured: true},
		{name: "padded selector is parsed", selector: "  env=prod  ", wantConfigured: true},
		{name: "set-based selector", selector: "env in (prod,stage),!excluded", wantConfigured: true},
		{
			name:           "invalid selector is rejected",
			selector:       "a==b==c",
			wantConfigured: true,
			wantErr:        "spec.istioCSRConfig.istioDataPlaneNamespaceSelector is not a valid label selector",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			istiocsr := testIstioCSR()
			istiocsr.Spec.IstioCSRConfig.IstioDataPlaneNamespaceSelector = tt.selector
			assert.Equal(t, tt.wantConfigured, namespaceSelectorConfigured(istiocsr))

			selector, err := dataPlaneNamespaceSelector(istiocsr)
			validateErr := validateIstioCSRConfig(istiocsr)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				require.Error(t, validateErr)
				assert.Contains(t, validateErr.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, validateErr)
			assert.Equal(t, tt.wantConfigured, selector != nil)
		})
	}
}

func TestCreateOrApplyRBACResourceNamespaceScopedConfigMaps(t *testing.T) {
	grantRole := func(ns string) string { return "Role:" + ns + "/" + NamespacedConfigMapRBACName }
	grantBinding := func(ns string) string { return "RoleBinding:" + ns + "/" + NamespacedConfigMapRBACName }
	clusterRole := "ClusterRole:/cert-manager-istio-csr-"
	clusterRoleBinding := "ClusterRoleBinding:/cert-manager-istio-csr-"

	terminating := testNamespace("ns-terminating", map[string]string{testSelectorLabel: "enabled"})
	terminating.Status.Phase = corev1.NamespaceTerminating
	defaultNamespaces := []corev1.Namespace{
		testNamespace("ns-enabled", map[string]string{testSelectorLabel: "enabled"}),
		testNamespace("ns-disabled", map[string]string{testSelectorLabel: "disabled"}),
		testNamespace("ns-unlabeled", nil),
		terminating,
	}

	tests := []struct {
		name              string
		selector          string
		rbacDisabled      bool
		clusterRole       *rbacv1.ClusterRole
		state             func() *rbacFakeState
		wantErr           string
		wantErrAlso       string
		wantIrrecoverable bool
		postAssert        func(*testing.T, *rbacFakeState, []string)
	}{
		{
			name:     "selector grants configmap access only in matching active namespaces before the clusterrole is narrowed",
			selector: testSelectorLabel + "=enabled",
			state:    func() *rbacFakeState { return &rbacFakeState{namespaces: defaultNamespaces} },
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				roleCreate := s.callIndex(t, "create "+grantRole("ns-enabled"))
				bindingCreate := s.callIndex(t, "create "+grantBinding("ns-enabled"))
				clusterRoleCreate := s.callIndex(t, "create "+clusterRole)
				assert.Less(t, roleCreate, clusterRoleCreate)
				assert.Less(t, bindingCreate, clusterRoleCreate)
				for _, ns := range []string{"ns-disabled", "ns-unlabeled", "ns-terminating"} {
					assert.NotContains(t, s.calls, "create "+grantRole(ns))
					assert.NotContains(t, s.calls, "create "+grantBinding(ns))
				}

				role := s.created[grantRole("ns-enabled")].(*rbacv1.Role)
				assert.Equal(t, namespacedConfigMapRules(), role.Rules)
				assert.Equal(t, testIstioCSRNamespace, role.GetLabels()[istiocsrNamespaceMappingLabelName])
				assert.Equal(t, RequestEnqueueLabelValue, role.GetLabels()[common.ManagedResourceLabelKey])

				binding := s.created[grantBinding("ns-enabled")].(*rbacv1.RoleBinding)
				assert.Equal(t, rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: NamespacedConfigMapRBACName}, binding.RoleRef)
				assert.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Name: "cert-manager-istio-csr", Namespace: testIstioCSRNamespace}}, binding.Subjects)

				narrowed := s.created[clusterRole].(*rbacv1.ClusterRole)
				assert.Equal(t, clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t)), narrowed.Rules)
			},
		},
		{
			name:     "set-based selector matches like the operand's label selector parser",
			selector: "env in (prod,stage),!excluded",
			state: func() *rbacFakeState {
				return &rbacFakeState{namespaces: []corev1.Namespace{
					testNamespace("ns-prod", map[string]string{"env": "prod"}),
					testNamespace("ns-stage", map[string]string{"env": "stage"}),
					testNamespace("ns-dev", map[string]string{"env": "dev"}),
					testNamespace("ns-prod-excluded", map[string]string{"env": "prod", "excluded": "true"}),
				}}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.Contains(t, s.calls, "create "+grantRole("ns-prod"))
				assert.Contains(t, s.calls, "create "+grantRole("ns-stage"))
				assert.NotContains(t, s.calls, "create "+grantRole("ns-dev"))
				assert.NotContains(t, s.calls, "create "+grantRole("ns-prod-excluded"))
			},
		},
		{
			name:     "selector matching no namespace records an event and grants nothing",
			selector: testSelectorLabel + "=none",
			state:    func() *rbacFakeState { return &rbacFakeState{namespaces: defaultNamespaces} },
			postAssert: func(t *testing.T, s *rbacFakeState, events []string) {
				for _, call := range s.calls {
					assert.NotContains(t, call, NamespacedConfigMapRBACName)
				}
				narrowed := s.created[clusterRole].(*rbacv1.ClusterRole)
				assert.Equal(t, clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t)), narrowed.Rules)
				assert.True(t, slices.ContainsFunc(events, func(e string) bool {
					return strings.HasPrefix(e, corev1.EventTypeNormal+" "+noNamespacesSelectedReason)
				}), "expected a Normal %s event, got %v", noNamespacesSelectedReason, events)
			},
		},
		{
			name:     "grants in namespaces that are no longer selected are removed",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				keptRole, keptBinding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				staleRole, staleBinding := testNamespacedGrants("ns-disabled", testIstioCSRNamespace)
				movedRole, movedBinding := testNamespacedGrants("ns-unlabeled", "previous-ns")
				istioRole := *testRole()
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{keptRole, staleRole, movedRole, istioRole},
					roleBindings: []rbacv1.RoleBinding{keptBinding, staleBinding, movedBinding},
					existing: map[string]client.Object{
						grantRole("ns-enabled"):    &keptRole,
						grantBinding("ns-enabled"): &keptBinding,
					},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				for _, ns := range []string{"ns-disabled", "ns-unlabeled"} {
					bindingDelete := s.callIndex(t, "delete "+grantBinding(ns))
					roleDelete := s.callIndex(t, "delete "+grantRole(ns))
					assert.Less(t, bindingDelete, roleDelete, "rolebinding must be deleted before role")
				}
				assert.NotContains(t, s.calls, "delete "+grantRole("ns-enabled"))
				assert.NotContains(t, s.calls, "create "+grantRole("ns-enabled"))
				assert.NotContains(t, s.calls, "update "+grantRole("ns-enabled"))
				for _, call := range s.calls {
					assert.False(t, strings.HasPrefix(call, "delete Role:"+testIstiodNamespace+"/cert-manager-istio-csr"), "the istio namespace role must not be deleted: %v", s.calls)
				}
			},
		},
		{
			name:     "grant in a selected namespace for a previous istiocsr namespace is updated to the current service account",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", "previous-ns")
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role},
					roleBindings: []rbacv1.RoleBinding{binding},
					existing: map[string]client.Object{
						grantRole("ns-enabled"):    &role,
						grantBinding("ns-enabled"): &binding,
					},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				updated := s.updated[grantBinding("ns-enabled")].(*rbacv1.RoleBinding)
				assert.Equal(t, testIstioCSRNamespace, updated.Subjects[0].Namespace)
				assert.Contains(t, s.calls, "update "+grantRole("ns-enabled"))
				assert.NotContains(t, s.calls, "delete "+grantBinding("ns-enabled"))
			},
		},
		{
			name:     "drifted role rules are reconciled back",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				role.Rules = append(role.Rules, rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"delete"}})
				return &rbacFakeState{
					namespaces: defaultNamespaces,
					existing: map[string]client.Object{
						grantRole("ns-enabled"):    &role,
						grantBinding("ns-enabled"): &binding,
					},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				updated := s.updated[grantRole("ns-enabled")].(*rbacv1.Role)
				assert.Equal(t, namespacedConfigMapRules(), updated.Rules)
				assert.NotContains(t, s.calls, "update "+grantBinding("ns-enabled"))
			},
		},
		{
			name:     "rolebinding with a different roleRef is recreated",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				binding.RoleRef.Name = "something-else"
				return &rbacFakeState{
					namespaces: defaultNamespaces,
					existing: map[string]client.Object{
						grantRole("ns-enabled"):    &role,
						grantBinding("ns-enabled"): &binding,
					},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				deleteCall := s.callIndex(t, "delete "+grantBinding("ns-enabled"))
				createCall := s.callIndex(t, "create "+grantBinding("ns-enabled"))
				assert.Less(t, deleteCall, createCall)
			},
		},
		{
			name: "unset selector restores the generated clusterrole before removing namespace-scoped grants",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role, *testRole()},
					roleBindings: []rbacv1.RoleBinding{binding, *testRoleBinding()},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				clusterRoleCreate := s.callIndex(t, "create "+clusterRole)
				clusterRoleBindingCreate := s.callIndex(t, "create "+clusterRoleBinding)
				bindingDelete := s.callIndex(t, "delete "+grantBinding("ns-enabled"))
				roleDelete := s.callIndex(t, "delete "+grantRole("ns-enabled"))
				assert.Less(t, clusterRoleCreate, bindingDelete)
				assert.Less(t, clusterRoleBindingCreate, bindingDelete, "the cluster-wide binding must exist before the namespaced grant is removed")
				assert.Less(t, bindingDelete, roleDelete)
				createdRole := s.created[clusterRole].(*rbacv1.ClusterRole)
				assert.Equal(t, bindataClusterRoleRules(t), createdRole.Rules)
				require.NotEmpty(t, createdRole.GetName())
				assert.Equal(t, createdRole.GetName(), s.created[clusterRoleBinding].(*rbacv1.ClusterRoleBinding).RoleRef.Name,
					"the cluster-wide binding must reference the generated ClusterRole name")
				for _, call := range s.calls {
					if strings.HasPrefix(call, "delete ") {
						assert.Contains(t, call, NamespacedConfigMapRBACName, "only namespace-scoped configmap grants may be deleted")
					}
				}
			},
		},
		{
			name: "unset selector without leftover grants keeps the existing clusterrole path",
			state: func() *rbacFakeState {
				return &rbacFakeState{namespaces: defaultNamespaces}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.Equal(t, bindataClusterRoleRules(t), s.created[clusterRole].(*rbacv1.ClusterRole).Rules)
				for _, call := range s.calls {
					assert.NotContains(t, call, NamespacedConfigMapRBACName)
				}
			},
		},
		{
			name:     "namespace list error is returned before the clusterrole is changed",
			selector: testSelectorLabel + "=enabled",
			state:    func() *rbacFakeState { return &rbacFakeState{listErr: errTestClient} },
			wantErr:  "failed to list namespaces for istioDataPlaneNamespaceSelector: test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.Empty(t, s.calls)
			},
		},
		{
			name:              "invalid selector is irrecoverable and changes nothing",
			selector:          "a==b==c",
			state:             func() *rbacFakeState { return &rbacFakeState{namespaces: defaultNamespaces} },
			wantErr:           "configuration validation failed",
			wantIrrecoverable: true,
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.Empty(t, s.calls)
			},
		},
		{
			name:        "adding a selector narrows the existing clusterrole after the grants are created",
			selector:    testSelectorLabel + "=enabled",
			clusterRole: existingClusterRole(bindataClusterRoleRules(t)),
			state: func() *rbacFakeState {
				return &rbacFakeState{
					namespaces: defaultNamespaces,
					existing:   map[string]client.Object{"ClusterRole:/" + testExistingClusterRoleName: existingClusterRole(bindataClusterRoleRules(t))},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				clusterRoleUpdate := s.callIndex(t, "update ClusterRole:/"+testExistingClusterRoleName)
				assert.Less(t, s.callIndex(t, "create "+grantRole("ns-enabled")), clusterRoleUpdate)
				assert.Less(t, s.callIndex(t, "create "+grantBinding("ns-enabled")), clusterRoleUpdate)
				updated := s.updated["ClusterRole:/"+testExistingClusterRoleName].(*rbacv1.ClusterRole)
				assert.Equal(t, clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t)), updated.Rules)
			},
		},
		{
			name:        "removing the selector restores the existing clusterrole before the grants are deleted",
			clusterRole: existingClusterRole(clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t))),
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role},
					roleBindings: []rbacv1.RoleBinding{binding},
					existing: map[string]client.Object{
						"ClusterRole:/" + testExistingClusterRoleName: existingClusterRole(clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t))),
					},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				clusterRoleUpdate := s.callIndex(t, "update ClusterRole:/"+testExistingClusterRoleName)
				bindingDelete := s.callIndex(t, "delete "+grantBinding("ns-enabled"))
				assert.Less(t, clusterRoleUpdate, bindingDelete)
				assert.Less(t, clusterRoleUpdate, s.callIndex(t, "delete "+grantRole("ns-enabled")))
				assert.Less(t, s.callIndex(t, "create "+clusterRoleBinding), bindingDelete,
					"the cluster-wide binding must exist before the namespaced grant is removed")
				assert.Equal(t, bindataClusterRoleRules(t), s.updated["ClusterRole:/"+testExistingClusterRoleName].(*rbacv1.ClusterRole).Rules)
				assert.Equal(t, testExistingClusterRoleName, s.created[clusterRoleBinding].(*rbacv1.ClusterRoleBinding).RoleRef.Name)
			},
		},
		{
			name:         "rbac opt-out keeps the manifest clusterrole rules with a selector and reads no namespaces",
			selector:     testSelectorLabel + "=enabled",
			rbacDisabled: true,
			// A namespace list would fail, so success shows the namespaces are not read.
			state: func() *rbacFakeState { return &rbacFakeState{namespaces: defaultNamespaces, listErr: errTestClient} },
			postAssert: func(t *testing.T, s *rbacFakeState, events []string) {
				assert.Equal(t, bindataClusterRoleRules(t), s.created[clusterRole].(*rbacv1.ClusterRole).Rules,
					"the ClusterRole must match its manifest, the access granted without namespace-scoped RBAC")
				s.callIndex(t, "create "+clusterRoleBinding)
				for _, call := range s.calls {
					assert.NotContains(t, call, NamespacedConfigMapRBACName, "no namespace-scoped grant may be written")
				}
				for _, e := range events {
					assert.NotContains(t, e, noNamespacesSelectedReason)
				}
			},
		},
		{
			name:         "rbac opt-out restores the narrowed clusterrole and its binding before removing operator-managed grants",
			selector:     testSelectorLabel + "=enabled",
			rbacDisabled: true,
			clusterRole:  existingClusterRole(clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t))),
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				foreignRole, foreignBinding := testNamespacedGrants("ns-unlabeled", testIstioCSRNamespace)
				foreignRole.Labels = map[string]string{"owner": "someone-else"}
				foreignBinding.Labels = map[string]string{"owner": "someone-else"}
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					listErr:      errTestClient,
					roles:        []rbacv1.Role{role, foreignRole, *testRole()},
					roleBindings: []rbacv1.RoleBinding{binding, foreignBinding, *testRoleBinding()},
					existing: map[string]client.Object{
						"ClusterRole:/" + testExistingClusterRoleName: existingClusterRole(clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t))),
					},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				clusterRoleUpdate := s.callIndex(t, "update ClusterRole:/"+testExistingClusterRoleName)
				bindingDelete := s.callIndex(t, "delete "+grantBinding("ns-enabled"))
				roleDelete := s.callIndex(t, "delete "+grantRole("ns-enabled"))
				assert.Less(t, clusterRoleUpdate, bindingDelete, "access must be restored before a grant is removed")
				assert.Less(t, s.callIndex(t, "create "+clusterRoleBinding), bindingDelete,
					"the cluster-wide binding must exist before the namespaced grant is removed")
				assert.Less(t, bindingDelete, roleDelete)
				assert.Equal(t, bindataClusterRoleRules(t), s.updated["ClusterRole:/"+testExistingClusterRoleName].(*rbacv1.ClusterRole).Rules,
					"the restored ClusterRole must match its manifest, no broader")
				assert.NotContains(t, s.calls, "delete "+grantRole("ns-unlabeled"), "objects without the managed label are not removed")
				assert.NotContains(t, s.calls, "delete "+grantBinding("ns-unlabeled"))
				for _, call := range s.calls {
					if strings.HasPrefix(call, "delete ") {
						assert.Contains(t, call, NamespacedConfigMapRBACName, "only namespace-scoped configmap grants may be deleted")
					}
					if strings.HasPrefix(call, "create ") {
						assert.NotContains(t, call, NamespacedConfigMapRBACName, "no namespace-scoped grant may be created")
					}
				}
			},
		},
		{
			name:         "rbac opt-out keeps the grants when the clusterrole cannot be restored",
			selector:     testSelectorLabel + "=enabled",
			rbacDisabled: true,
			clusterRole:  existingClusterRole(clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t))),
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role},
					roleBindings: []rbacv1.RoleBinding{binding},
					existing: map[string]client.Object{
						"ClusterRole:/" + testExistingClusterRoleName: existingClusterRole(clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t))),
					},
					updateErrs: map[string]error{"ClusterRole:/" + testExistingClusterRoleName: errTestClient},
				}
			},
			wantErr: "clusterrole resource: test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				for _, call := range s.calls {
					assert.False(t, strings.HasPrefix(call, "delete "), "grants must stay until access is restored, got %v", s.calls)
				}
			},
		},
		{
			name:         "rbac opt-out keeps the grants when the clusterrolebinding cannot be created",
			selector:     testSelectorLabel + "=enabled",
			rbacDisabled: true,
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role},
					roleBindings: []rbacv1.RoleBinding{binding},
					createErrs:   map[string]error{clusterRoleBinding: errTestClient},
				}
			},
			wantErr: "test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				for _, call := range s.calls {
					assert.False(t, strings.HasPrefix(call, "delete "), "grants must stay until access is restored, got %v", s.calls)
				}
			},
		},
		{
			name:     "stale cleanup ignores same-named objects without the managed label",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-disabled", testIstioCSRNamespace)
				role.Labels = map[string]string{"owner": "someone-else"}
				binding.Labels = map[string]string{"owner": "someone-else"}
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role},
					roleBindings: []rbacv1.RoleBinding{binding},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.NotContains(t, s.calls, "delete "+grantRole("ns-disabled"))
				assert.NotContains(t, s.calls, "delete "+grantBinding("ns-disabled"))
			},
		},
		{
			name:     "role create failure in a selected namespace leaves the clusterrole unchanged",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				return &rbacFakeState{
					namespaces: defaultNamespaces,
					createErrs: map[string]error{grantRole("ns-enabled"): errTestClient},
				}
			},
			wantErr: "failed to create ns-enabled/cert-manager-istio-csr-configmap role resource: test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				for _, call := range s.calls {
					assert.NotContains(t, call, "ClusterRole")
				}
			},
		},
		{
			name:     "namespace that started terminating is skipped",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				return &rbacFakeState{
					namespaces: append(slices.Clone(defaultNamespaces), testNamespace("ns-enabled-2", map[string]string{testSelectorLabel: "enabled"})),
					createErrs: map[string]error{grantRole("ns-enabled"): namespaceTerminatingError()},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.NotContains(t, s.calls, "create "+grantBinding("ns-enabled"))
				assert.Contains(t, s.calls, "create "+grantRole("ns-enabled-2"))
				assert.Contains(t, s.calls, "create "+clusterRole)
			},
		},
		{
			name:     "namespace with a deletion timestamp but no terminating phase is skipped",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				deleting := testNamespace("ns-deleting", map[string]string{testSelectorLabel: "enabled"})
				deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
				return &rbacFakeState{namespaces: []corev1.Namespace{deleting}}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.NotContains(t, s.calls, "create "+grantRole("ns-deleting"))
			},
		},
		{
			name:     "namespace that starts terminating during rolebinding create is skipped and its leftover role removed",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, _ := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces: defaultNamespaces,
					roles:      []rbacv1.Role{role},
					existing:   map[string]client.Object{grantRole("ns-enabled"): &role},
					createErrs: map[string]error{grantBinding("ns-enabled"): namespaceTerminatingError()},
				}
			},
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.Contains(t, s.calls, "delete "+grantRole("ns-enabled"))
				assert.Contains(t, s.calls, "create "+clusterRole)
			},
		},
		{
			name:     "rolebinding create failure leaves the clusterrole unchanged",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				return &rbacFakeState{
					namespaces: defaultNamespaces,
					createErrs: map[string]error{grantBinding("ns-enabled"): errTestClient},
				}
			},
			wantErr: "failed to create ns-enabled/cert-manager-istio-csr-configmap rolebinding resource: test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				for _, call := range s.calls {
					assert.NotContains(t, call, "ClusterRole")
				}
			},
		},
		{
			name:     "rolebinding roleRef replacement delete error is returned",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				binding.RoleRef.Name = "something-else"
				return &rbacFakeState{
					namespaces: defaultNamespaces,
					existing: map[string]client.Object{
						grantRole("ns-enabled"):    &role,
						grantBinding("ns-enabled"): &binding,
					},
					deleteErrs: map[string]error{grantBinding("ns-enabled"): errTestClient},
				}
			},
			wantErr: "failed to delete ns-enabled/cert-manager-istio-csr-configmap rolebinding to replace roleRef: test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.NotContains(t, s.calls, "create "+grantBinding("ns-enabled"))
			},
		},
		{
			name:     "grant failure in a newly selected namespace still removes grants that are no longer selected",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				staleRole, staleBinding := testNamespacedGrants("ns-disabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{staleRole},
					roleBindings: []rbacv1.RoleBinding{staleBinding},
					createErrs:   map[string]error{grantRole("ns-enabled"): errTestClient},
				}
			},
			wantErr: "failed to create ns-enabled/cert-manager-istio-csr-configmap role resource: test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.Less(t, s.callIndex(t, "delete "+grantBinding("ns-disabled")), s.callIndex(t, "delete "+grantRole("ns-disabled")))
				for _, call := range s.calls {
					assert.NotContains(t, call, "ClusterRole", "the ClusterRole must not change while a selected namespace lacks its grant")
				}
			},
		},
		{
			name:     "grant and stale cleanup failures are both reported",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				staleRole, staleBinding := testNamespacedGrants("ns-disabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{staleRole},
					roleBindings: []rbacv1.RoleBinding{staleBinding},
					createErrs:   map[string]error{grantRole("ns-enabled"): errTestClient},
					deleteErrs:   map[string]error{grantBinding("ns-disabled"): fmt.Errorf("delete refused")},
				}
			},
			wantErr:     "failed to create ns-enabled/cert-manager-istio-csr-configmap role resource: test client error",
			wantErrAlso: "failed to delete stale namespace-scoped configmap rolebinding ns-disabled/cert-manager-istio-csr-configmap: delete refused",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				for _, call := range s.calls {
					assert.NotContains(t, call, "ClusterRole")
				}
			},
		},
		{
			name:     "selected namespace whose grant update fails keeps its existing grant",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
				role.Rules = nil
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role},
					roleBindings: []rbacv1.RoleBinding{binding},
					existing: map[string]client.Object{
						grantRole("ns-enabled"):    &role,
						grantBinding("ns-enabled"): &binding,
					},
					updateErrs: map[string]error{grantRole("ns-enabled"): errTestClient},
				}
			},
			wantErr: "failed to update ns-enabled/cert-manager-istio-csr-configmap role resource",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.NotContains(t, s.calls, "delete "+grantRole("ns-enabled"))
				assert.NotContains(t, s.calls, "delete "+grantBinding("ns-enabled"))
				for _, call := range s.calls {
					assert.NotContains(t, call, "ClusterRole")
				}
			},
		},
		{
			name:     "a failed stale delete does not stop cleanup in other namespaces",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				firstRole, firstBinding := testNamespacedGrants("ns-disabled", testIstioCSRNamespace)
				secondRole, secondBinding := testNamespacedGrants("ns-unlabeled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{firstRole, secondRole},
					roleBindings: []rbacv1.RoleBinding{firstBinding, secondBinding},
					deleteErrs:   map[string]error{grantBinding("ns-disabled"): errTestClient},
				}
			},
			wantErr: "failed to delete stale namespace-scoped configmap rolebinding ns-disabled/cert-manager-istio-csr-configmap: test client error",
			postAssert: func(t *testing.T, s *rbacFakeState, _ []string) {
				assert.Less(t, s.callIndex(t, "delete "+grantBinding("ns-unlabeled")), s.callIndex(t, "delete "+grantRole("ns-unlabeled")))
				assert.NotContains(t, s.calls, "delete "+grantRole("ns-disabled"), "a Role is deleted only after its RoleBinding")
				for _, call := range s.calls {
					assert.NotContains(t, call, "ClusterRole")
				}
			},
		},
		{
			name:     "stale grant delete error is returned",
			selector: testSelectorLabel + "=enabled",
			state: func() *rbacFakeState {
				role, binding := testNamespacedGrants("ns-disabled", testIstioCSRNamespace)
				return &rbacFakeState{
					namespaces:   defaultNamespaces,
					roles:        []rbacv1.Role{role},
					roleBindings: []rbacv1.RoleBinding{binding},
					deleteErrs:   map[string]error{grantBinding("ns-disabled"): errTestClient},
				}
			},
			wantErr: "failed to delete stale namespace-scoped configmap rolebinding ns-disabled/cert-manager-istio-csr-configmap: test client error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconciler(t)
			r.namespacedConfigMapRBAC = NamespacedConfigMapRBACConfig{Disabled: tt.rbacDisabled}
			mock := &fakes.FakeCtrlClient{}
			state := tt.state()
			state.install(mock)
			r.CtrlClient = mock
			istiocsr := testIstioCSR()
			istiocsr.Spec.IstioCSRConfig.IstioDataPlaneNamespaceSelector = tt.selector
			if tt.clusterRole != nil {
				istiocsr.Status.ClusterRole = tt.clusterRole.GetName()
			}

			err := r.createOrApplyRBACResource(istiocsr, controllerDefaultResourceLabels, false)
			events := drainEvents(r.eventRecorder)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				if tt.wantErrAlso != "" {
					assert.Contains(t, err.Error(), tt.wantErrAlso)
				}
				assert.Equal(t, tt.wantIrrecoverable, common.IsIrrecoverableError(err))
			} else {
				require.NoError(t, err)
			}
			if tt.postAssert != nil {
				tt.postAssert(t, state, events)
			}
		})
	}
}

func TestNamespaceSelectorWatchPredicate(t *testing.T) {
	p := namespaceSelectorWatchPredicate()
	ns := testNamespace("ns-a", map[string]string{testSelectorLabel: "enabled"})
	relabeled := ns.DeepCopy()
	relabeled.Labels[testSelectorLabel] = "disabled"
	statusOnly := ns.DeepCopy()
	statusOnly.Status.Phase = corev1.NamespaceTerminating

	assert.True(t, p.Create(event.CreateEvent{Object: &ns}))
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: &ns, ObjectNew: relabeled}))
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: &ns, ObjectNew: statusOnly}))
	assert.False(t, p.Delete(event.DeleteEvent{Object: &ns}))
	assert.False(t, p.Generic(event.GenericEvent{Object: &ns}))
}

func TestMapNamespaceToIstioCSR(t *testing.T) {
	withSelector := testIstioCSR()
	withSelector.Namespace = "with-selector"
	withSelector.Spec.IstioCSRConfig.IstioDataPlaneNamespaceSelector = testSelectorLabel + "=enabled"
	withoutSelector := testIstioCSR()
	withoutSelector.Namespace = "without-selector"

	r := testReconciler(t)
	mock := &fakes.FakeCtrlClient{}
	mock.ListCalls(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		if l, ok := list.(*v1alpha1.IstioCSRList); ok {
			l.Items = []v1alpha1.IstioCSR{*withSelector, *withoutSelector}
		}
		return nil
	})
	r.CtrlClient = mock

	ns := testNamespace("ns-a", nil)
	requests := r.mapNamespaceToIstioCSR(context.Background(), &ns)
	require.Len(t, requests, 1)
	assert.Equal(t, types.NamespacedName{Namespace: "with-selector", Name: withSelector.Name}, requests[0].NamespacedName)

	mock.ListReturns(errTestClient)
	mock.ListCalls(nil)
	assert.Empty(t, r.mapNamespaceToIstioCSR(context.Background(), &ns))
}

func TestReconcileDeletionRetainsNamespacedGrants(t *testing.T) {
	r := testReconciler(t)
	mock := &fakes.FakeCtrlClient{}
	state := &rbacFakeState{namespaces: []corev1.Namespace{testNamespace("ns-enabled", map[string]string{testSelectorLabel: "enabled"})}}
	role, binding := testNamespacedGrants("ns-enabled", testIstioCSRNamespace)
	state.roles = []rbacv1.Role{role}
	state.roleBindings = []rbacv1.RoleBinding{binding}
	state.install(mock)
	mock.GetCalls(func(_ context.Context, _ types.NamespacedName, obj client.Object) error {
		if o, ok := obj.(*v1alpha1.IstioCSR); ok {
			deleting := testIstioCSR()
			deleting.Spec.IstioCSRConfig.IstioDataPlaneNamespaceSelector = testSelectorLabel + "=enabled"
			deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			deleting.Finalizers = []string{finalizer}
			deleting.DeepCopyInto(o)
		}
		return nil
	})
	r.CtrlClient = mock

	istiocsr := testIstioCSR()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: istiocsr.Namespace, Name: istiocsr.Name}})
	require.NoError(t, err)
	for _, call := range state.calls {
		assert.False(t, strings.HasPrefix(call, "delete "), "deleting an IstioCSR must retain its grants, got %v", state.calls)
	}
}
