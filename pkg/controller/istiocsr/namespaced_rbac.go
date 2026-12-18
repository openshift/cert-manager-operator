package istiocsr

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/common"
)

const (
	// NamespacedConfigMapRBACName is the name of the Role and RoleBinding created in each
	// namespace selected by istioDataPlaneNamespaceSelector.
	NamespacedConfigMapRBACName = istiocsrCommonName + "-configmap"

	// DisableNamespacedConfigMapRBACEnvVarName is the operator environment variable that turns
	// off namespace-scoped ConfigMap RBAC for the istio-csr operand. It can be set on the OLM
	// Subscription with spec.config.env. It does not affect the admission policies.
	DisableNamespacedConfigMapRBACEnvVarName = "DISABLE_ISTIOCSR_NAMESPACED_CONFIGMAP_RBAC"

	// noNamespacesSelectedReason is the event reason recorded when
	// istioDataPlaneNamespaceSelector matches no active namespace.
	noNamespacesSelectedReason = "NoNamespacesSelected"

	roleKind        = "role"
	roleBindingKind = "rolebinding"
)

// NamespacedConfigMapRBACConfig holds the namespace-scoped ConfigMap RBAC setting resolved once
// at operator startup.
type NamespacedConfigMapRBACConfig struct {
	// Disabled is true when DisableNamespacedConfigMapRBACEnvVarName is set to a true value. The
	// operand ClusterRole then keeps the ConfigMap rules from its manifest even when
	// istioDataPlaneNamespaceSelector is set, no per-namespace grants are created, and namespace
	// events are not watched. Grants left from an earlier reconcile are removed after the
	// ClusterRole and its binding are restored.
	Disabled bool
}

// namespaceScopedConfigMaps reports whether the operand's ConfigMap write access is granted in
// the namespaces selected by istioDataPlaneNamespaceSelector instead of by its ClusterRole.
func (r *Reconciler) namespaceScopedConfigMaps(istiocsr *v1alpha1.IstioCSR) bool {
	return !r.namespacedConfigMapRBAC.Disabled && namespaceSelectorConfigured(istiocsr)
}

// clusterRoleRulesForNamespaceScopedConfigMaps replaces the ConfigMap rules of the operand
// ClusterRole with cluster-wide list and watch only. The operand watches ConfigMap metadata in
// all namespaces and filters by the selector itself, so list and watch stay cluster-scoped.
// Create, get and update move to Roles in the selected namespaces. Other resources that share
// a rule with configmaps keep their permissions.
func clusterRoleRulesForNamespaceScopedConfigMaps(rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	scoped := []rbacv1.PolicyRule{
		{
			APIGroups: []string{""},
			Resources: []string{"configmaps"},
			Verbs:     []string{"list", "watch"},
		},
	}
	for _, rule := range rules {
		if !slices.Contains(rule.APIGroups, "") || !slices.Contains(rule.Resources, "configmaps") {
			scoped = append(scoped, rule)
			continue
		}
		remaining := slices.DeleteFunc(slices.Clone(rule.Resources), func(resource string) bool {
			return resource == "configmaps"
		})
		if len(remaining) == 0 {
			continue
		}
		kept := *rule.DeepCopy()
		kept.Resources = remaining
		scoped = append(scoped, kept)
	}
	return scoped
}

// namespacedConfigMapRules are the ConfigMap permissions granted in each selected namespace:
// create, and get and update of the istio-ca-root-cert ConfigMap only.
func namespacedConfigMapRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{
			APIGroups: []string{""},
			Resources: []string{"configmaps"},
			Verbs:     []string{"create"},
		},
		{
			APIGroups:     []string{""},
			Resources:     []string{"configmaps"},
			Verbs:         []string{"get", "update"},
			ResourceNames: []string{istioCARootCertConfigMapName},
		},
	}
}

// createOrApplyNamespacedConfigMapRBAC creates or updates the ConfigMap Role and RoleBinding in
// every active namespace that matches selector, then removes the ones left in namespaces that
// are no longer selected.
//
// The selected namespaces are determined before any write. Stale grants are removed even when
// a grant in a selected namespace fails, so access does not remain in namespaces the selector
// no longer matches. Any failure is returned, which keeps the caller from narrowing the
// ClusterRole until every selected namespace has its grant.
func (r *Reconciler) createOrApplyNamespacedConfigMapRBAC(istiocsr *v1alpha1.IstioCSR, selector labels.Selector, serviceAccount string, resourceLabels map[string]string) error {
	namespaces, err := r.selectedDataPlaneNamespaces(selector)
	if err != nil {
		return err
	}
	if len(namespaces) == 0 {
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, noNamespacesSelectedReason,
			"istioDataPlaneNamespaceSelector %q matches no active namespace, no namespace-scoped configmap access is granted", selector.String())
	}

	keep := make(map[string]struct{}, len(namespaces))
	for _, namespace := range namespaces {
		keep[namespace] = struct{}{}
	}

	var applied int
	var grantErrs []error
	for _, namespace := range namespaces {
		changed, err := r.createOrApplyNamespacedConfigMapGrant(istiocsr.GetNamespace(), namespace, serviceAccount, resourceLabels)
		if namespaceTerminating(err) {
			// Leftover objects in the namespace are removed as stale below or with the namespace.
			r.log.V(2).Info("skipping namespace-scoped configmap rbac in terminating namespace", "namespace", namespace)
			delete(keep, namespace)
			continue
		}
		if err != nil {
			grantErrs = append(grantErrs, err)
			continue
		}
		if changed {
			applied++
		}
	}
	if applied > 0 {
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled",
			"namespace-scoped configmap role and rolebinding reconciled in %d namespace(s)", applied)
	}

	cleanupErr := r.deleteStaleNamespacedConfigMapRBAC(istiocsr, keep)
	return joinReconcileErrors(append([]error{cleanupErr}, grantErrs...)...)
}

// createOrApplyNamespacedConfigMapGrant creates or updates the ConfigMap Role and RoleBinding
// in namespace and reports whether either changed.
func (r *Reconciler) createOrApplyNamespacedConfigMapGrant(istiocsrNamespace, namespace, serviceAccount string, resourceLabels map[string]string) (bool, error) {
	roleChanged, err := r.createOrUpdateObject(r.getNamespacedConfigMapRoleObject(istiocsrNamespace, namespace, resourceLabels), &rbacv1.Role{}, roleKind)
	if err != nil {
		return false, err
	}
	bindingChanged, err := r.createOrUpdateObject(r.getNamespacedConfigMapRoleBindingObject(istiocsrNamespace, namespace, serviceAccount, resourceLabels), &rbacv1.RoleBinding{}, roleBindingKind)
	if err != nil {
		return false, err
	}
	return roleChanged || bindingChanged, nil
}

// selectedDataPlaneNamespaces returns the sorted names of the namespaces that match selector
// and can accept new objects. Terminating namespaces are skipped.
func (r *Reconciler) selectedDataPlaneNamespaces(selector labels.Selector) ([]string, error) {
	namespaceList := &corev1.NamespaceList{}
	if err := r.List(r.ctx, namespaceList); err != nil {
		return nil, common.FromClientError(err, "failed to list namespaces for istioDataPlaneNamespaceSelector")
	}
	var selected []string
	for i := range namespaceList.Items {
		namespace := &namespaceList.Items[i]
		if !namespace.DeletionTimestamp.IsZero() || namespace.Status.Phase == corev1.NamespaceTerminating {
			continue
		}
		if selector.Matches(labels.Set(namespace.GetLabels())) {
			selected = append(selected, namespace.GetName())
		}
	}
	slices.Sort(selected)
	return selected, nil
}

func (r *Reconciler) getNamespacedConfigMapRoleObject(istiocsrNamespace, namespace string, resourceLabels map[string]string) *rbacv1.Role {
	role := &rbacv1.Role{
		Rules: namespacedConfigMapRules(),
	}
	common.UpdateName(role, NamespacedConfigMapRBACName)
	common.UpdateNamespace(role, namespace)
	updateResourceLabelsWithIstioMapperLabels(role, istiocsrNamespace, resourceLabels)
	return role
}

func (r *Reconciler) getNamespacedConfigMapRoleBindingObject(istiocsrNamespace, namespace, serviceAccount string, resourceLabels map[string]string) *rbacv1.RoleBinding {
	roleBinding := &rbacv1.RoleBinding{
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     NamespacedConfigMapRBACName,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      roleBindingSubjectKind,
				Name:      serviceAccount,
				Namespace: istiocsrNamespace,
			},
		},
	}
	common.UpdateName(roleBinding, NamespacedConfigMapRBACName)
	common.UpdateNamespace(roleBinding, namespace)
	updateResourceLabelsWithIstioMapperLabels(roleBinding, istiocsrNamespace, resourceLabels)
	return roleBinding
}

// namespaceTerminating reports whether err is the API server refusing a create because the
// namespace started terminating after the namespace cache was read.
func namespaceTerminating(err error) bool {
	return err != nil && apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause)
}

// deleteStaleNamespacedConfigMapRBAC deletes the ConfigMap RoleBindings and Roles in namespaces
// not listed in keep; a nil keep removes all of them. Grants in kept namespaces, including ones
// created for an IstioCSR in another namespace, were already updated to the current service
// account by createOrApplyNamespacedConfigMapRBAC. Leftover ConfigMaps are not deleted, but
// leftover write access would remain, so the grants must go. RoleBindings are deleted before
// Roles.
func (r *Reconciler) deleteStaleNamespacedConfigMapRBAC(istiocsr *v1alpha1.IstioCSR, keep map[string]struct{}) error {
	isStale := func(obj client.Object) bool {
		if obj.GetName() != NamespacedConfigMapRBACName {
			return false
		}
		_, wanted := keep[obj.GetNamespace()]
		return !wanted
	}

	roleBindings := &rbacv1.RoleBindingList{}
	if err := r.List(r.ctx, roleBindings, client.MatchingLabels{common.ManagedResourceLabelKey: RequestEnqueueLabelValue}); err != nil {
		return common.FromClientError(err, "failed to list namespace-scoped configmap rolebindings")
	}
	// A failed delete does not stop the others, so one stuck namespace does not leave access in
	// every other namespace that is no longer selected.
	var errs []error
	failedNamespaces := map[string]struct{}{}
	for i := range roleBindings.Items {
		if err := r.deleteStaleNamespacedObject(istiocsr, &roleBindings.Items[i], roleBindingKind, isStale); err != nil {
			errs = append(errs, err)
			failedNamespaces[roleBindings.Items[i].GetNamespace()] = struct{}{}
		}
	}

	roles := &rbacv1.RoleList{}
	if err := r.List(r.ctx, roles, client.MatchingLabels{common.ManagedResourceLabelKey: RequestEnqueueLabelValue}); err != nil {
		return joinReconcileErrors(append(errs, common.FromClientError(err, "failed to list namespace-scoped configmap roles"))...)
	}
	for i := range roles.Items {
		// A Role is deleted only after its RoleBinding is gone.
		if _, failed := failedNamespaces[roles.Items[i].GetNamespace()]; failed {
			continue
		}
		if err := r.deleteStaleNamespacedObject(istiocsr, &roles.Items[i], roleKind, isStale); err != nil {
			errs = append(errs, err)
		}
	}
	return joinReconcileErrors(errs...)
}

func (r *Reconciler) deleteStaleNamespacedObject(istiocsr *v1alpha1.IstioCSR, obj client.Object, kind string, isStale func(client.Object) bool) error {
	if !isStale(obj) {
		return nil
	}
	name := fmt.Sprintf("%s/%s", obj.GetNamespace(), obj.GetName())
	// The UID precondition keeps a delete based on the cached list from removing a different
	// object created under the same name in the meantime.
	var opts []client.DeleteOption
	if uid := obj.GetUID(); uid != "" {
		opts = append(opts, client.Preconditions{UID: &uid})
	}
	if err := r.Delete(r.ctx, obj, opts...); err != nil && !apierrors.IsNotFound(err) {
		return common.FromClientError(err, "failed to delete stale namespace-scoped configmap %s %s", kind, name)
	}
	r.log.V(1).Info("deleted stale namespace-scoped configmap rbac resource", "kind", kind, "name", name)
	r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "stale namespace-scoped configmap %s %s deleted", kind, name)
	return nil
}
