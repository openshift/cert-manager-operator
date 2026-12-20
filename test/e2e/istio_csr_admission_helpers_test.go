//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/yaml"

	v1alpha1 "github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr"
	certmanoperatorclient "github.com/openshift/cert-manager-operator/pkg/operator/clientset/versioned"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// istioCSRNonAdminUser is a synthetic user name used only through impersonation.
	istioCSRNonAdminUser = "e2e-istiocsr-namespace-editor"

	// testCAInjectionLabel is the namespace label used by the istioDataPlaneNamespaceSelector tests.
	testCAInjectionLabel = "cert-manager.io/test-ca-injection"

	istioCSRResourceName    = "default"
	istioCSRGRPCServiceName = "cert-manager-istio-csr"
)

// skipUnlessAdmissionPolicyAPIServed skips the spec when the cluster does not serve both
// ValidatingAdmissionPolicy resources. NotFound from discovery means the API is not served.
func skipUnlessAdmissionPolicyAPIServed(clientset kubernetes.Interface) {
	for _, resource := range []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"} {
		gvr := admissionregistrationv1.SchemeGroupVersion.WithResource(resource)
		resources, err := clientset.Discovery().ServerResourcesForGroupVersion(gvr.GroupVersion().String())
		if apierrors.IsNotFound(err) {
			Skip(fmt.Sprintf("%s is not served", resource))
		}
		Expect(err).NotTo(HaveOccurred())
		served := false
		for _, apiResource := range resources.APIResources {
			if apiResource.Name == gvr.Resource {
				served = true
				break
			}
		}
		if !served {
			Skip(fmt.Sprintf("%s is not served", resource))
		}
	}
}

// impersonatedConfig returns a copy of the suite config that sends requests as the given
// synthetic identity. The suite identity must be allowed to impersonate.
func impersonatedConfig(username string, groups ...string) *rest.Config {
	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: groups}
	return impersonated
}

func serviceAccountUsername(namespace, name string) string {
	return fmt.Sprintf("system:serviceaccount:%s:%s", namespace, name)
}

func serviceAccountGroups(namespace string) []string {
	return []string{"system:serviceaccounts", "system:serviceaccounts:" + namespace, "system:authenticated"}
}

// istioCSRObjectForNS renders the IstioCSR test manifest into a typed object.
func istioCSRObjectForNS(namespace string, overrides IstioCSRConfig) (*v1alpha1.IstioCSR, error) {
	raw, err := AssetFunc(testassets.ReadFile).WithTemplateValues(istioCSRConfigForNS(namespace, overrides))(istioCSROperandManifest)
	if err != nil {
		return nil, err
	}
	obj := &v1alpha1.IstioCSR{}
	if err := yaml.Unmarshal(raw, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// dryRunCreateIstioCSRAs submits a server-side dry-run IstioCSR create as the given identity.
// The returned error is the API response, so callers can inspect the admission decision.
func dryRunCreateIstioCSRAs(ctx context.Context, namespace, username string, groups ...string) error {
	client, err := certmanoperatorclient.NewForConfig(impersonatedConfig(username, groups...))
	if err != nil {
		return fmt.Errorf("creating client impersonating %s: %w", username, err)
	}
	obj, err := istioCSRObjectForNS(namespace, IstioCSRConfig{})
	if err != nil {
		return fmt.Errorf("rendering IstioCSR manifest: %w", err)
	}
	_, err = client.OperatorV1alpha1().IstioCSRs(namespace).Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

// dryRunCreateConfigMapAs submits a server-side dry-run ConfigMap create as the given identity.
// The returned error is the API response, so callers can inspect the admission decision.
func dryRunCreateConfigMapAs(ctx context.Context, namespace, name, username string, groups ...string) error {
	client, err := kubernetes.NewForConfig(impersonatedConfig(username, groups...))
	if err != nil {
		return fmt.Errorf("creating client impersonating %s: %w", username, err)
	}
	_, err = client.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	return err
}

// expectDeniedByPolicy returns nil when err is a Forbidden response from the named policy.
func expectDeniedByPolicy(err error, policyName string) error {
	if err == nil {
		return fmt.Errorf("expected the request to be denied by %s, but it was allowed", policyName)
	}
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), policyName) {
		return fmt.Errorf("expected a Forbidden response from %s, got: %w", policyName, err)
	}
	return nil
}

// grantNamespacedIstioCSRAccess gives the synthetic user create/update/get on IstioCSR in one
// namespace only. The objects are removed with the namespace.
func grantNamespacedIstioCSRAccess(ctx context.Context, clientset kubernetes.Interface, namespace, username string) error {
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-istiocsr-editor", Namespace: namespace},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{v1alpha1.SchemeGroupVersion.Group},
			Resources: []string{"istiocsrs"},
			Verbs:     []string{"get", "list", "create", "update", "patch"},
		}},
	}
	if _, err := clientset.RbacV1().Roles(namespace).Create(ctx, role, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("creating role %s/%s: %w", namespace, role.Name, err)
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-istiocsr-editor", Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: username}},
	}
	if _, err := clientset.RbacV1().RoleBindings(namespace).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("creating rolebinding %s/%s: %w", namespace, binding.Name, err)
	}
	return nil
}

// bothExist reports whether two Get calls both found their object. NotFound means absent;
// any other error is returned.
func bothExist(firstErr, secondErr error) (bool, error) {
	for _, err := range []error{firstErr, secondErr} {
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return firstErr == nil && secondErr == nil, nil
}

// bothAbsent reports whether two Get calls both returned NotFound. Any other error is returned,
// so a removal check cannot pass when only one object is gone or a read fails.
func bothAbsent(firstErr, secondErr error) (bool, error) {
	for _, err := range []error{firstErr, secondErr} {
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return apierrors.IsNotFound(firstErr) && apierrors.IsNotFound(secondErr), nil
}

// getConfigMapRBAC returns the Get errors for the namespace-scoped ConfigMap Role and RoleBinding.
func getConfigMapRBAC(ctx context.Context, clientset kubernetes.Interface, namespace string) (roleErr, bindingErr error) {
	_, roleErr = clientset.RbacV1().Roles(namespace).Get(ctx, istiocsr.NamespacedConfigMapRBACName, metav1.GetOptions{})
	_, bindingErr = clientset.RbacV1().RoleBindings(namespace).Get(ctx, istiocsr.NamespacedConfigMapRBACName, metav1.GetOptions{})
	return roleErr, bindingErr
}

// configMapRBACExists reports whether the namespace-scoped ConfigMap Role and RoleBinding exist.
func configMapRBACExists(ctx context.Context, clientset kubernetes.Interface, namespace string) (bool, error) {
	return bothExist(getConfigMapRBAC(ctx, clientset, namespace))
}

// configMapRBACAbsent reports whether the namespace-scoped ConfigMap Role and RoleBinding are
// both absent.
func configMapRBACAbsent(ctx context.Context, clientset kubernetes.Interface, namespace string) (bool, error) {
	return bothAbsent(getConfigMapRBAC(ctx, clientset, namespace))
}

// setNamespaceLabel sets (or, with an empty value, removes) a label on a namespace, retrying on
// conflicts with other controllers that update namespaces.
func setNamespaceLabel(ctx context.Context, clientset kubernetes.Interface, namespace, key, value string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := clientset.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.Labels == nil {
			current.Labels = map[string]string{}
		}
		if value == "" {
			delete(current.Labels, key)
		} else {
			current.Labels[key] = value
		}
		_, err = clientset.CoreV1().Namespaces().Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
}

// clusterRoleGrantsConfigMapVerb reports whether the operand ClusterRole grants verb on
// configmaps without a resourceNames restriction.
func clusterRoleGrantsConfigMapVerb(ctx context.Context, clientset kubernetes.Interface, clusterRoleName, verb string) (bool, error) {
	clusterRole, err := clientset.RbacV1().ClusterRoles().Get(ctx, clusterRoleName, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	for _, rule := range clusterRole.Rules {
		if slices.Contains(rule.APIGroups, "") && slices.Contains(rule.Resources, "configmaps") &&
			len(rule.ResourceNames) == 0 && slices.Contains(rule.Verbs, verb) {
			return true, nil
		}
	}
	return false, nil
}

// istioCSRWritePolicyInstalled reports whether the operator-managed IstioCSR write policy and
// binding both exist.
func istioCSRWritePolicyInstalled(ctx context.Context, clientset kubernetes.Interface) (bool, error) {
	return bothExist(getIstioCSRWritePolicy(ctx, clientset))
}

// istioCSRWritePolicyAbsent reports whether the IstioCSR write policy and binding are both absent.
func istioCSRWritePolicyAbsent(ctx context.Context, clientset kubernetes.Interface) (bool, error) {
	return bothAbsent(getIstioCSRWritePolicy(ctx, clientset))
}

// getIstioCSRWritePolicy returns the Get errors for the IstioCSR write policy and binding.
func getIstioCSRWritePolicy(ctx context.Context, clientset kubernetes.Interface) (policyErr, bindingErr error) {
	_, policyErr = clientset.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, istiocsr.IstioCSRWritePolicyName, metav1.GetOptions{})
	_, bindingErr = clientset.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, istiocsr.IstioCSRWritePolicyName, metav1.GetOptions{})
	return policyErr, bindingErr
}

// configMapCreatePolicyInstalled reports whether the operator-managed ConfigMap create policy
// and binding both exist.
func configMapCreatePolicyInstalled(ctx context.Context, clientset kubernetes.Interface) (bool, error) {
	_, policyErr := clientset.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, istiocsr.ConfigMapCreatePolicyName, metav1.GetOptions{})
	_, bindingErr := clientset.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, istiocsr.ConfigMapCreatePolicyName, metav1.GetOptions{})
	return bothExist(policyErr, bindingErr)
}
