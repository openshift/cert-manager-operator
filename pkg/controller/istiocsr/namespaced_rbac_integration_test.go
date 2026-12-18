package istiocsr

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
)

// directCtrlClient adapts a controller-runtime client that reads directly from the API server
// to common.CtrlClient for integration tests.
type directCtrlClient struct {
	client.Client
}

func (c directCtrlClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object) error {
	return c.Client.Get(ctx, key, obj)
}

func (c directCtrlClient) StatusUpdate(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return c.Status().Update(ctx, obj, opts...)
}

// UpdateWithRetry updates obj with the live resourceVersion, like the operator client.
func (c directCtrlClient) UpdateWithRetry(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := newObjectLike(obj)
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
			return err
		}
		obj.SetResourceVersion(current.GetResourceVersion())
		return c.Update(ctx, obj, opts...)
	})
}

func (c directCtrlClient) Exists(ctx context.Context, key client.ObjectKey, obj client.Object) (bool, error) {
	return readDirect(ctx, c.Client, key, obj)
}

// TestNamespacedConfigMapRBACOptOutIntegration reconciles the operand RBAC as the operator
// identity against a real API server while namespace-scoped ConfigMap RBAC is enabled, then
// disabled, then enabled again. It checks the effective operand permissions at each step, that
// the opt-out restores the ClusterRole from its manifest in place before removing the grants,
// and that a same-named Role without the managed label is never changed. Subtests share one
// envtest instance and run in order.
func TestNamespacedConfigMapRBACOptOutIntegration(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run namespace-scoped configmap rbac integration tests")
	}
	config, scheme, admin := startAdmissionEnvironment(t)
	ctx := t.Context()

	// The operand's own Roles are created in the istiod namespace from the IstioCSR spec.
	for _, name := range []string{integrationIstioCSRNamespace, testIstiodNamespace} {
		require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: integrationSelectedNamespace, Labels: map[string]string{testSelectorLabel: "enabled"},
	}}))
	require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: integrationOtherNamespace}}))

	operatorUsername := bindOperatorRoles(t, admin)
	operator := impersonate(t, config, scheme, operatorUsername, serviceAccountGroups(integrationOperatorNamespace)...)

	// A Role with the grant name that the operator does not manage.
	foreign := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: NamespacedConfigMapRBACName, Namespace: integrationOtherNamespace, Labels: map[string]string{"owner": "someone-else"}},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}},
	}
	require.NoError(t, admin.Create(ctx, foreign))
	foreignVersion := foreign.ResourceVersion

	istiocsr := integrationIstioCSR(integrationIstioCSRNamespace)
	istiocsr.Spec.IstioCSRConfig.IstioDataPlaneNamespaceSelector = testSelectorLabel + "=enabled"
	require.NoError(t, admin.Create(ctx, istiocsr))

	r := &Reconciler{
		CtrlClient:    directCtrlClient{Client: operator},
		ctx:           ctx,
		eventRecorder: record.NewFakeRecorder(1000),
		log:           testr.New(t),
		apiReader:     operator,
	}
	reconcile := func(t *testing.T, disabled bool) {
		t.Helper()
		r.namespacedConfigMapRBAC = NamespacedConfigMapRBACConfig{Disabled: disabled}
		current := &v1alpha1.IstioCSR{}
		require.NoError(t, admin.Get(ctx, client.ObjectKeyFromObject(istiocsr), current))
		require.NoError(t, r.createOrApplyRBACResource(current, controllerDefaultResourceLabels, false))
	}
	operandClusterRole := func(t *testing.T) *rbacv1.ClusterRole {
		t.Helper()
		current := &v1alpha1.IstioCSR{}
		require.NoError(t, admin.Get(ctx, client.ObjectKeyFromObject(istiocsr), current))
		require.NotEmpty(t, current.Status.ClusterRole)
		clusterRole := &rbacv1.ClusterRole{}
		require.NoError(t, admin.Get(ctx, client.ObjectKey{Name: current.Status.ClusterRole}, clusterRole))
		return clusterRole
	}
	grantPresent := func(t *testing.T, namespace string) (bool, bool) {
		t.Helper()
		key := client.ObjectKey{Namespace: namespace, Name: NamespacedConfigMapRBACName}
		roleErr := admin.Get(ctx, key, &rbacv1.Role{})
		bindingErr := admin.Get(ctx, key, &rbacv1.RoleBinding{})
		require.True(t, roleErr == nil || apierrors.IsNotFound(roleErr), "%v", roleErr)
		require.True(t, bindingErr == nil || apierrors.IsNotFound(bindingErr), "%v", bindingErr)
		return roleErr == nil, bindingErr == nil
	}
	operandUsername := serviceaccount.MakeUsername(integrationIstioCSRNamespace, "cert-manager-istio-csr")
	// canCreateConfigMap reports whether the operand may create ConfigMaps in namespace. It runs
	// inside require.Eventually, so a failed review is reported as not allowed and retried.
	canCreateConfigMap := func(namespace string) bool {
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               operandUsername,
			Groups:             serviceAccountGroups(integrationIstioCSRNamespace),
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "create", Resource: "configmaps"},
		}}
		if err := admin.Create(ctx, review); err != nil {
			return false
		}
		return review.Status.Allowed
	}
	requireAccess := func(t *testing.T, selected, other bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			return canCreateConfigMap(integrationSelectedNamespace) == selected && canCreateConfigMap(integrationOtherNamespace) == other
		}, policyEnforcementTimeout, 250*time.Millisecond, "operand configmap create: want selected=%t other=%t", selected, other)
	}
	requireNamespaceScoped := func(t *testing.T) {
		t.Helper()
		role, binding := grantPresent(t, integrationSelectedNamespace)
		assert.True(t, role && binding, "grant in the selected namespace")
		_, otherBinding := grantPresent(t, integrationOtherNamespace)
		assert.False(t, otherBinding, "no grant outside the selected namespaces")
		assert.Equal(t, clusterRoleRulesForNamespaceScopedConfigMaps(bindataClusterRoleRules(t)), operandClusterRole(t).Rules)
		requireAccess(t, true, false)
	}

	reconcile(t, false)
	requireNamespaceScoped(t)
	clusterRole := operandClusterRole(t)

	t.Run("opt-out restores the manifest clusterrole in place and removes the grants", func(t *testing.T) {
		reconcile(t, true)
		restored := operandClusterRole(t)
		assert.Equal(t, clusterRole.UID, restored.UID, "the ClusterRole is updated in place")
		assert.Equal(t, bindataClusterRoleRules(t), restored.Rules, "the ClusterRole matches its manifest, no broader")
		role, binding := grantPresent(t, integrationSelectedNamespace)
		assert.False(t, role || binding, "operator-managed grants are removed")
		requireAccess(t, true, true)

		settled := restored.ResourceVersion
		reconcile(t, true)
		assert.Equal(t, settled, operandClusterRole(t).ResourceVersion, "a second reconcile changes nothing")
	})

	t.Run("re-enable creates the grants again and narrows the clusterrole", func(t *testing.T) {
		reconcile(t, false)
		assert.Equal(t, clusterRole.UID, operandClusterRole(t).UID)
		requireNamespaceScoped(t)
	})

	current := &rbacv1.Role{}
	require.NoError(t, admin.Get(ctx, client.ObjectKeyFromObject(foreign), current))
	assert.Equal(t, foreignVersion, current.ResourceVersion, "a same-named Role without the managed label is never changed")
}
