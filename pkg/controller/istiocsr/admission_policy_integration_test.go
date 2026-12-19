package istiocsr

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
)

const (
	integrationOperatorNamespace      = "cert-manager-operator"
	integrationOperatorServiceAccount = "cert-manager-operator-controller-manager"
	integrationDeletingNamespace      = "team-b"
	integrationIstioCSRNamespace      = "istiocsr-int"
	integrationTeamNamespace          = "team-a"
	integrationSelectedNamespace      = "mesh-a"
	integrationOtherNamespace         = "mesh-b"
	policyEnforcementTimeout          = 30 * time.Second
)

// impersonatedConfig returns a copy of config that sends every request as the given synthetic identity.
func impersonatedConfig(config *rest.Config, username string, groups ...string) *rest.Config {
	impersonated := rest.CopyConfig(config)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: groups}
	return impersonated
}

// impersonate returns a client that sends every request as the given synthetic identity.
func impersonate(t *testing.T, config *rest.Config, scheme *runtime.Scheme, username string, groups ...string) client.Client {
	t.Helper()
	c, err := client.New(impersonatedConfig(config, username, groups...), client.Options{Scheme: scheme})
	require.NoError(t, err)
	return c
}

func serviceAccountGroups(namespace string) []string {
	return []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"}
}

// startAdmissionEnvironment starts envtest with the operator CRDs and returns its config, a
// scheme with the core and operator types, and an admin client.
func startAdmissionEnvironment(t *testing.T) (*rest.Config, *runtime.Scheme, client.Client) {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	config, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	scheme := runtime.NewScheme()
	require.NoError(t, clientscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	admin, err := client.New(config, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return config, scheme, admin
}

// bindOperatorRoles binds the generated operator ClusterRole and the proxy ClusterRole, the
// cluster-scoped roles config/rbac binds to the operator service account, to the operator
// service account identity and returns its user name.
func bindOperatorRoles(t *testing.T, admin client.Client) string {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: integrationOperatorNamespace}}))
	for _, file := range []string{"role.yaml", "auth_proxy_role.yaml"} {
		roleBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "rbac", file))
		require.NoError(t, err)
		decoded, _, err := codecs.UniversalDeserializer().Decode(roleBytes, nil, nil)
		require.NoError(t, err)
		operatorRole, ok := decoded.(*rbacv1.ClusterRole)
		require.True(t, ok, "%s must hold a ClusterRole", file)
		require.NoError(t, admin.Create(ctx, operatorRole))
		require.NoError(t, admin.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "operator-under-test-" + operatorRole.Name},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: operatorRole.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: integrationOperatorServiceAccount, Namespace: integrationOperatorNamespace}},
		}))
	}
	return serviceaccount.MakeUsername(integrationOperatorNamespace, integrationOperatorServiceAccount)
}

func integrationIstioCSR(namespace string) *v1alpha1.IstioCSR {
	istiocsr := testIstioCSR()
	istiocsr.ObjectMeta = metav1.ObjectMeta{Name: istiocsrObjectName, Namespace: namespace}
	return istiocsr
}

func requireDeniedByPolicy(t *testing.T, err error, policyName string) {
	t.Helper()
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "expected Forbidden, got %v", err)
	assert.Contains(t, err.Error(), policyName)
}

// waitForPolicyEnforcement polls until check observes the policy decision. The API server
// enforces a policy only after it has observed both the policy and its binding.
func waitForPolicyEnforcement(t *testing.T, check func() bool) {
	t.Helper()
	require.Eventually(t, check, policyEnforcementTimeout, 250*time.Millisecond)
}

// TestAdmissionPoliciesIntegration checks the admission decisions and RBAC of the rendered
// policies against a real API server (envtest), which evaluates the CEL expressions and runs
// the RBAC authorizer. Requests come from impersonated synthetic identities and use server-side
// dry-run where only the decision matters. Run with KUBEBUILDER_ASSETS pointing at envtest
// binaries (make test-unit sets it). Subtests share one envtest instance and run in order.
func TestAdmissionPoliciesIntegration(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run admission policy integration tests")
	}

	config, scheme, admin := startAdmissionEnvironment(t)
	ctx := t.Context()

	for _, ns := range []string{integrationIstioCSRNamespace, integrationTeamNamespace, integrationDeletingNamespace, integrationSelectedNamespace, integrationOtherNamespace, "other-ns"} {
		require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	}

	operatorUsername := bindOperatorRoles(t, admin)
	operator := impersonate(t, config, scheme, operatorUsername, serviceAccountGroups(integrationOperatorNamespace)...)

	operandUsername := serviceaccount.MakeUsername(integrationIstioCSRNamespace, "cert-manager-istio-csr")
	policyLabels := map[string]string{"app": RequestEnqueueLabelValue, istiocsrNamespaceMappingLabelName: integrationIstioCSRNamespace}
	r := &Reconciler{}

	t.Run("operator role can install the policies and the namespace-scoped grants", func(t *testing.T) {
		require.NoError(t, operator.Create(ctx, istioCSRWritePolicyObject(operatorUsername)))
		require.NoError(t, operator.Create(ctx, istioCSRWritePolicyBindingObject()))
		require.NoError(t, operator.Create(ctx, configMapCreatePolicyObject(operandUsername, policyLabels)))
		require.NoError(t, operator.Create(ctx, configMapCreatePolicyBindingObject(policyLabels)))
		// The reconcilers read and update the policies and bindings by name, which the
		// resourceNames-scoped operator rule must allow.
		for _, name := range []string{IstioCSRWritePolicyName, ConfigMapCreatePolicyName} {
			for _, obj := range []client.Object{&admissionregistrationv1.ValidatingAdmissionPolicy{}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}} {
				require.NoError(t, operator.Get(ctx, client.ObjectKey{Name: name}, obj))
				require.NoError(t, operator.Update(ctx, obj))
			}
		}

		clusterRole := r.getClusterRoleObject(integrationIstioCSRNamespace, controllerDefaultResourceLabels, true)
		require.NoError(t, operator.Create(ctx, clusterRole))
		require.NoError(t, operator.Create(ctx, r.getClusterRoleBindingObject(clusterRole.GetName(), "cert-manager-istio-csr", integrationIstioCSRNamespace, controllerDefaultResourceLabels)))
		require.NoError(t, operator.Create(ctx, r.getNamespacedConfigMapRoleObject(integrationIstioCSRNamespace, integrationSelectedNamespace, controllerDefaultResourceLabels)))
		require.NoError(t, operator.Create(ctx, r.getNamespacedConfigMapRoleBindingObject(integrationIstioCSRNamespace, integrationSelectedNamespace, "cert-manager-istio-csr", controllerDefaultResourceLabels)))
	})

	t.Run("rendered policies read back from the API server without drift", func(t *testing.T) {
		for _, desired := range []*admissionregistrationv1.ValidatingAdmissionPolicy{
			istioCSRWritePolicyObject(operatorUsername), configMapCreatePolicyObject(operandUsername, policyLabels),
		} {
			fetched := &admissionregistrationv1.ValidatingAdmissionPolicy{}
			require.NoError(t, admin.Get(ctx, client.ObjectKeyFromObject(desired), fetched))
			assert.False(t, hasObjectChanged(desired, fetched), "policy %s differs after API server defaulting", desired.GetName())
		}
		for _, desired := range []*admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			istioCSRWritePolicyBindingObject(), configMapCreatePolicyBindingObject(policyLabels),
		} {
			fetched := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
			require.NoError(t, admin.Get(ctx, client.ObjectKeyFromObject(desired), fetched))
			assert.False(t, hasObjectChanged(desired, fetched), "binding %s differs after API server defaulting", desired.GetName())
		}
	})

	// Synthetic RBAC fixtures for the IstioCSR decisions.
	allPermissions := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "test-all-permissions"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}}},
	}
	istiocsrEditor := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "test-istiocsr-editor"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{v1alpha1.SchemeGroupVersion.Group},
			Resources: []string{"istiocsrs"},
			Verbs:     []string{"get", "list", "create", "update", "patch"},
		}},
	}
	fixtures := []client.Object{
		allPermissions,
		istiocsrEditor,
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-admin"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: allPermissions.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "test-cluster-admin"}},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ns-editor", Namespace: integrationTeamNamespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: istiocsrEditor.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "test-ns-editor"}},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ns-editor", Namespace: integrationDeletingNamespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: istiocsrEditor.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "test-ns-editor"}},
		},
		&rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "test-istiocsr-status", Namespace: integrationTeamNamespace},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{v1alpha1.SchemeGroupVersion.Group},
				Resources: []string{"istiocsrs/status"},
				Verbs:     []string{"get", "update"},
			}},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "test-istiocsr-status", Namespace: integrationTeamNamespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "test-istiocsr-status"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "test-ns-editor"}},
		},
		&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "test-ns-all", Namespace: integrationTeamNamespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: allPermissions.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "test-ns-all"}},
		},
	}
	for _, obj := range fixtures {
		require.NoError(t, admin.Create(ctx, obj))
	}

	nsEditor := impersonate(t, config, scheme, "test-ns-editor")
	dryRunCreate := func(c client.Client) error {
		return c.Create(ctx, integrationIstioCSR(integrationTeamNamespace), client.DryRunAll)
	}
	waitForPolicyEnforcement(t, func() bool {
		err := dryRunCreate(nsEditor)
		return err != nil && strings.Contains(err.Error(), IstioCSRWritePolicyName)
	})

	t.Run("namespace-scoped user with istiocsr rbac is denied create", func(t *testing.T) {
		requireDeniedByPolicy(t, dryRunCreate(nsEditor), IstioCSRWritePolicyName)
	})

	t.Run("namespace rolebinding to an all-permissions role is denied", func(t *testing.T) {
		requireDeniedByPolicy(t, dryRunCreate(impersonate(t, config, scheme, "test-ns-all")), IstioCSRWritePolicyName)
	})

	t.Run("cluster-scoped all-permissions binding is allowed", func(t *testing.T) {
		require.NoError(t, dryRunCreate(impersonate(t, config, scheme, "test-cluster-admin")))
	})

	t.Run("system:masters member is allowed", func(t *testing.T) {
		require.NoError(t, dryRunCreate(impersonate(t, config, scheme, "test-masters", "system:masters")))
	})

	existing := integrationIstioCSR(integrationTeamNamespace)
	require.NoError(t, admin.Create(ctx, existing))

	t.Run("namespace-scoped user with istiocsr rbac is denied update", func(t *testing.T) {
		current := &v1alpha1.IstioCSR{}
		require.NoError(t, nsEditor.Get(ctx, client.ObjectKeyFromObject(existing), current))
		current.Spec.IstioCSRConfig.LogLevel = 2
		requireDeniedByPolicy(t, nsEditor.Update(ctx, current, client.DryRunAll), IstioCSRWritePolicyName)
	})

	t.Run("status subresource updates are not matched", func(t *testing.T) {
		current := &v1alpha1.IstioCSR{}
		require.NoError(t, nsEditor.Get(ctx, client.ObjectKeyFromObject(existing), current))
		current.Status.IstioCSRGRPCEndpoint = "synthetic.example.svc:443"
		require.NoError(t, nsEditor.Status().Update(ctx, current))
	})

	t.Run("finalizer removal during deletion is allowed and spec updates stay denied", func(t *testing.T) {
		deleting := integrationIstioCSR(integrationDeletingNamespace)
		deleting.Finalizers = []string{"example.com/synthetic-hold"}
		require.NoError(t, admin.Create(ctx, deleting))
		require.NoError(t, admin.Delete(ctx, deleting))

		current := &v1alpha1.IstioCSR{}
		require.NoError(t, nsEditor.Get(ctx, client.ObjectKeyFromObject(deleting), current))
		require.False(t, current.DeletionTimestamp.IsZero())

		specChange := current.DeepCopy()
		specChange.Spec.IstioCSRConfig.LogLevel = 3
		requireDeniedByPolicy(t, nsEditor.Update(ctx, specChange, client.DryRunAll), IstioCSRWritePolicyName)

		current.Finalizers = nil
		require.NoError(t, nsEditor.Update(ctx, current))
		require.Eventually(t, func() bool {
			return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKeyFromObject(deleting), &v1alpha1.IstioCSR{}))
		}, policyEnforcementTimeout, 250*time.Millisecond)
	})

	t.Run("operator can update istiocsr metadata and status", func(t *testing.T) {
		current := &v1alpha1.IstioCSR{}
		require.NoError(t, operator.Get(ctx, client.ObjectKeyFromObject(existing), current))
		current.Finalizers = append(current.Finalizers, finalizer)
		current.Annotations = map[string]string{controllerProcessedAnnotation: "true"}
		require.NoError(t, operator.Update(ctx, current))
		current.Status.ServiceAccount = "cert-manager-istio-csr"
		require.NoError(t, operator.Status().Update(ctx, current))
	})

	operand := impersonate(t, config, scheme, operandUsername, serviceAccountGroups(integrationIstioCSRNamespace)...)
	dryRunConfigMap := func(c client.Client, namespace, name string) error {
		return c.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}, client.DryRunAll)
	}
	waitForPolicyEnforcement(t, func() bool {
		err := dryRunConfigMap(operand, integrationSelectedNamespace, "not-the-root-cert")
		return err != nil && strings.Contains(err.Error(), ConfigMapCreatePolicyName)
	})

	t.Run("operand service account may create istio-ca-root-cert in a selected namespace", func(t *testing.T) {
		require.NoError(t, dryRunConfigMap(operand, integrationSelectedNamespace, istioCARootCertConfigMapName))
	})

	t.Run("operand service account may not create other configmaps", func(t *testing.T) {
		requireDeniedByPolicy(t, dryRunConfigMap(operand, integrationSelectedNamespace, "not-the-root-cert"), ConfigMapCreatePolicyName)
	})

	t.Run("operand service account has no create access outside selected namespaces", func(t *testing.T) {
		err := dryRunConfigMap(operand, integrationOtherNamespace, istioCARootCertConfigMapName)
		require.Error(t, err)
		assert.True(t, apierrors.IsForbidden(err), "expected an RBAC denial, got %v", err)
		assert.NotContains(t, err.Error(), ConfigMapCreatePolicyName)
	})

	t.Run("same-named service account in another namespace is not matched", func(t *testing.T) {
		require.NoError(t, admin.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "other-configmap-writer", Namespace: integrationSelectedNamespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: allPermissions.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "cert-manager-istio-csr", Namespace: "other-ns"}},
		}))
		other := impersonate(t, config, scheme, serviceaccount.MakeUsername("other-ns", "cert-manager-istio-csr"), serviceAccountGroups("other-ns")...)
		require.NoError(t, dryRunConfigMap(other, integrationSelectedNamespace, "not-the-root-cert"))
	})

	t.Run("operand service account update of istio-ca-root-cert is not matched", func(t *testing.T) {
		require.NoError(t, admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: istioCARootCertConfigMapName, Namespace: integrationSelectedNamespace}}))
		current := &corev1.ConfigMap{}
		require.NoError(t, operand.Get(ctx, client.ObjectKey{Namespace: integrationSelectedNamespace, Name: istioCARootCertConfigMapName}, current))
		current.Data = map[string]string{"root-cert.pem": "synthetic"}
		require.NoError(t, operand.Update(ctx, current, client.DryRunAll))
	})

	t.Run("effective operand permissions follow the namespace scoping", func(t *testing.T) {
		checks := []struct {
			attributes authorizationv1.ResourceAttributes
			allowed    bool
		}{
			{authorizationv1.ResourceAttributes{Namespace: integrationSelectedNamespace, Verb: "create", Resource: "configmaps"}, true},
			{authorizationv1.ResourceAttributes{Namespace: integrationOtherNamespace, Verb: "create", Resource: "configmaps"}, false},
			{authorizationv1.ResourceAttributes{Namespace: integrationSelectedNamespace, Verb: "update", Resource: "configmaps", Name: istioCARootCertConfigMapName}, true},
			{authorizationv1.ResourceAttributes{Namespace: integrationSelectedNamespace, Verb: "update", Resource: "configmaps", Name: "not-the-root-cert"}, false},
			{authorizationv1.ResourceAttributes{Namespace: integrationOtherNamespace, Verb: "get", Resource: "configmaps", Name: istioCARootCertConfigMapName}, false},
			{authorizationv1.ResourceAttributes{Verb: "list", Resource: "configmaps"}, true},
			{authorizationv1.ResourceAttributes{Verb: "watch", Resource: "configmaps"}, true},
		}
		for _, check := range checks {
			review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
				User:               operandUsername,
				Groups:             serviceAccountGroups(integrationIstioCSRNamespace),
				ResourceAttributes: &check.attributes,
			}}
			require.NoError(t, admin.Create(ctx, review))
			assert.Equal(t, check.allowed, review.Status.Allowed, "%+v", check.attributes)
		}
	})

	t.Run("operator can remove the istiocsr write policy and rbac alone decides again", func(t *testing.T) {
		require.NoError(t, operator.Delete(ctx, istioCSRWritePolicyBindingObject()))
		require.NoError(t, operator.Delete(ctx, istioCSRWritePolicyObject(operatorUsername)))
		// An IstioCSR already exists in the namespace, so a dry-run update shows the decision;
		// a create would now fail with AlreadyExists instead.
		waitForPolicyEnforcement(t, func() bool {
			current := &v1alpha1.IstioCSR{}
			if err := nsEditor.Get(ctx, client.ObjectKeyFromObject(existing), current); err != nil {
				return false
			}
			current.Spec.IstioCSRConfig.LogLevel = 2
			return nsEditor.Update(ctx, current, client.DryRunAll) == nil
		})
		// The ConfigMap create policy is independent of the IstioCSR write policy.
		requireDeniedByPolicy(t, dryRunConfigMap(operand, integrationSelectedNamespace, "not-the-root-cert"), ConfigMapCreatePolicyName)
	})
}

// TestAdmissionPolicyReconcilerIntegration runs the IstioCSR write policy reconciler in a
// controller-runtime manager as the operator identity. It checks that the policy is installed
// when the manager starts, without any IstioCSR, and that a deleted or modified object is
// restored.
func TestAdmissionPolicyReconcilerIntegration(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run admission policy integration tests")
	}
	config, scheme, admin := startAdmissionEnvironment(t)
	operatorUsername := bindOperatorRoles(t, admin)

	mgr, err := ctrl.NewManager(impersonatedConfig(config, operatorUsername, serviceAccountGroups(integrationOperatorNamespace)...), ctrl.Options{
		Scheme:                 scheme,
		Logger:                 testr.New(t),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             controllerconfig.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	reconciler, err := NewAdmissionPolicyReconciler(mgr, AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: operatorUsername})
	require.NoError(t, err)
	require.NoError(t, reconciler.SetupWithManager(mgr))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	policyKey := client.ObjectKey{Name: IstioCSRWritePolicyName}
	installed := func() bool {
		return admin.Get(ctx, policyKey, &admissionregistrationv1.ValidatingAdmissionPolicy{}) == nil &&
			admin.Get(ctx, policyKey, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}) == nil
	}
	require.Eventually(t, installed, policyEnforcementTimeout, 250*time.Millisecond, "policy and binding are installed at startup")

	require.NoError(t, admin.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: IstioCSRWritePolicyName}}))
	require.Eventually(t, installed, policyEnforcementTimeout, 250*time.Millisecond, "deleted binding is restored")

	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	require.NoError(t, admin.Get(ctx, policyKey, policy))
	policy.Spec.Validations[0].Expression = "true"
	require.NoError(t, admin.Update(ctx, policy))
	require.Eventually(t, func() bool {
		current := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		return admin.Get(ctx, policyKey, current) == nil && !admissionPolicySpecModified(istioCSRWritePolicyObject(operatorUsername), current)
	}, policyEnforcementTimeout, 250*time.Millisecond, "modified policy is restored")

	// Entries added by another writer are removed and unrelated metadata is kept.
	require.NoError(t, admin.Get(ctx, policyKey, policy))
	policy.Spec.MatchConditions = append(policy.Spec.MatchConditions, admissionregistrationv1.MatchCondition{Name: "added-elsewhere", Expression: "true"})
	policy.Annotations = map[string]string{"example.com/note": "kept"}
	policy.Labels["example.com/extra"] = "kept"
	require.NoError(t, admin.Update(ctx, policy))
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	require.NoError(t, admin.Get(ctx, policyKey, binding))
	binding.Spec.MatchResources = &admissionregistrationv1.MatchResources{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"example.com/added": "true"}},
	}
	require.NoError(t, admin.Update(ctx, binding))

	restored := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	restoredBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	require.Eventually(t, func() bool {
		return admin.Get(ctx, policyKey, restored) == nil && admin.Get(ctx, policyKey, restoredBinding) == nil &&
			!admissionPolicySpecModified(istioCSRWritePolicyObject(operatorUsername), restored) &&
			!admissionPolicyBindingSpecModified(istioCSRWritePolicyBindingObject(), restoredBinding)
	}, policyEnforcementTimeout, 250*time.Millisecond, "added match condition and binding match resources are removed")
	assert.Equal(t, "kept", restored.Annotations["example.com/note"], "unrelated annotation is kept")
	assert.Equal(t, "kept", restored.Labels["example.com/extra"], "unrelated label is kept")

	// The restored objects compare equal after API server defaulting, so they are not updated again.
	settledPolicyVersion, settledBindingVersion := restored.ResourceVersion, restoredBinding.ResourceVersion
	require.Never(t, func() bool {
		current := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		currentBinding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		return admin.Get(ctx, policyKey, current) == nil && admin.Get(ctx, policyKey, currentBinding) == nil &&
			(current.ResourceVersion != settledPolicyVersion || currentBinding.ResourceVersion != settledBindingVersion)
	}, 3*time.Second, 250*time.Millisecond, "restored policy and binding stay unchanged")
}
