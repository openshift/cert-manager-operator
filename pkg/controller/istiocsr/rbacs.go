package istiocsr

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/operator/assets"
)

const (
	roleBindingSubjectKind = "ServiceAccount"
)

func (r *Reconciler) createOrApplyRBACResource(istiocsr *v1alpha1.IstioCSR, resourceLabels map[string]string, istioCSRCreateRecon bool) error {
	serviceAccount := operandServiceAccountName()

	selector, err := dataPlaneNamespaceSelector(istiocsr)
	if err != nil {
		return common.NewIrrecoverableError(err, "%s/%s configuration validation failed", istiocsr.GetNamespace(), istiocsr.GetName())
	}

	// Namespace-scoped ConfigMap RBAC can be turned off with DisableIstioCSRNamespacedRBACEnvVarName.
	// The CR selector still drives the operand --configmap-namespace-selector argument.
	namespaceScopedConfigMaps := selector != nil && !r.admissionPolicy.NamespacedRBACDisabled

	// With istioDataPlaneNamespaceSelector set, ConfigMap create, get and update are granted
	// only in the selected namespaces. Those grants are created before the ClusterRole drops
	// its cluster-wide ConfigMap write rules, so the running operand keeps access in the
	// selected namespaces across the update.
	var staleCleanupErr error
	if namespaceScopedConfigMaps {
		grantErr, cleanupErr := r.createOrApplyNamespacedConfigMapRBAC(istiocsr, selector, serviceAccount, resourceLabels)
		if grantErr != nil {
			r.log.Error(grantErr, "failed to reconcile namespace-scoped configmap rbac resources")
			return joinReconcileErrors(grantErr, cleanupErr)
		}
		staleCleanupErr = cleanupErr
	}

	clusterRoleName, err := r.createOrApplyClusterRoles(istiocsr, resourceLabels, istioCSRCreateRecon, namespaceScopedConfigMaps)
	if err != nil {
		r.log.Error(err, "failed to reconcile clusterrole resource")
		return err
	}

	if err := r.createOrApplyClusterRoleBindings(istiocsr, clusterRoleName, serviceAccount, resourceLabels, istioCSRCreateRecon); err != nil {
		r.log.Error(err, "failed to reconcile clusterrolebinding resource")
		return err
	}

	if err := r.createOrApplyRoles(istiocsr, resourceLabels, istioCSRCreateRecon); err != nil {
		r.log.Error(err, "failed to reconcile role resource")
		return err
	}

	if err := r.createOrApplyRoleBindings(istiocsr, serviceAccount, resourceLabels, istioCSRCreateRecon); err != nil {
		r.log.Error(err, "failed to reconcile rolebinding resource")
		return err
	}

	if err := r.createOrApplyRoleForLeases(istiocsr, resourceLabels, istioCSRCreateRecon); err != nil {
		r.log.Error(err, "failed to reconcile role for leases resource")
		return err
	}

	if err := r.createOrApplyRoleBindingForLeases(istiocsr, serviceAccount, resourceLabels, istioCSRCreateRecon); err != nil {
		r.log.Error(err, "failed to reconcile rolebinding for leases resource")
		return err
	}

	// Without namespace-scoped ConfigMap RBAC the ClusterRole grants ConfigMap writes in every
	// namespace again, so namespace-scoped grants left from an earlier selector (or before the
	// opt-out) are removed once cluster-wide access is restored.
	if !namespaceScopedConfigMaps {
		if err := r.deleteStaleNamespacedConfigMapRBAC(istiocsr, nil); err != nil {
			r.log.Error(err, "failed to remove namespace-scoped configmap rbac resources")
			return err
		}
	}

	// Narrowing already ran when grants succeeded; still surface cleanup failure for retry.
	if staleCleanupErr != nil {
		r.log.Error(staleCleanupErr, "failed to remove stale namespace-scoped configmap rbac resources")
		return staleCleanupErr
	}
	return nil
}

func (r *Reconciler) createOrApplyClusterRoles(istiocsr *v1alpha1.IstioCSR, resourceLabels map[string]string, istioCSRCreateRecon, namespaceScopedConfigMaps bool) (string, error) {
	desired := r.getClusterRoleObject(istiocsr.GetNamespace(), resourceLabels, namespaceScopedConfigMaps)

	var (
		exist    bool
		err      error
		roleName string
		key      client.ObjectKey
		fetched  = &rbacv1.ClusterRole{}
	)
	r.log.V(4).Info("reconciling clusterrole resource created for istiocsr", "namespace", istiocsr.GetNamespace(), "name", istiocsr.GetName())
	if istiocsr.Status.ClusterRole != "" {
		roleName = fmt.Sprintf("%s/%s", desired.GetNamespace(), istiocsr.Status.ClusterRole)
		fetched = &rbacv1.ClusterRole{}
		key = client.ObjectKey{
			Name:      istiocsr.Status.ClusterRole,
			Namespace: desired.GetNamespace(),
		}
		exist, err = r.Exists(r.ctx, key, fetched)
		if err != nil {
			return "", common.FromClientError(err, "failed to check %s clusterrole resource already exists", roleName)
		}
	}
	if istiocsr.Status.ClusterRole == "" {
		// its possible updating the status might have failed, so will
		// resort to listing the resources and use the label selector to
		// make sure required resource does not exist already.
		clusterRoleList := &rbacv1.ClusterRoleList{}
		if err := r.List(r.ctx, clusterRoleList, client.MatchingLabels(desired.GetLabels())); err != nil {
			return "", common.FromClientError(err, "failed to list clusterrole resources, impacted namespace %s", istiocsr.GetNamespace())
		}
		if len(clusterRoleList.Items) > 0 {
			if len(clusterRoleList.Items) != 1 {
				r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "DuplicateResources", "more than 1 clusterrole resources exist with matching labels")
				return "", common.NewIrrecoverableError(fmt.Errorf("more than 1 clusterrole resources exist with matching labels"), "matched clusterrole resources: %+v", clusterRoleList.Items)
			}
			clusterRoleList.Items[0].DeepCopyInto(fetched)

			roleName = fmt.Sprintf("%s/%s", fetched.GetNamespace(), fetched.GetName())
			exist = true
		}
	}

	if exist {
		if istioCSRCreateRecon {
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "ResourceAlreadyExists", "%s clusterrole resource already exists, maybe from previous installation", roleName)
		}
		if hasObjectChanged(desired, fetched) {
			r.log.V(1).Info("clusterrole has been modified, updating to desired state", "name", roleName)
			// desired is built with GenerateName for create; for update the name must match the live object.
			desired.SetName(fetched.GetName())
			desired.SetGenerateName("")
			if err := r.UpdateWithRetry(r.ctx, desired); err != nil {
				return "", common.FromClientError(err, "failed to update %s clusterrole resource", roleName)
			}
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "clusterrole resource %s reconciled back to desired state", roleName)
		} else {
			r.log.V(4).Info("clusterrole resource already exists and is in expected state", "name", roleName)
		}
	}

	if !exist {
		// Status may still reference a prior generated name after external deletion;
		// recreate with that stable name so clients and e2e tests can rely on it.
		useStableRBACNameForRecreate(desired, istiocsr.Status.ClusterRole)
		if desired.GetName() != "" {
			roleName = fmt.Sprintf("%s/%s", desired.GetNamespace(), desired.GetName())
		}
		if err := r.Create(r.ctx, desired); err != nil {
			return "", common.FromClientError(err, "failed to create %s clusterrole resource", roleName)
		}
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "clusterrole resource %s created", roleName)
	}
	if roleName, err = r.updateClusterRoleNameInStatus(istiocsr, desired, fetched); err != nil {
		return "", common.FromClientError(err, "failed to update %s/%s istiocsr status with %s clusterrole resource name", istiocsr.GetNamespace(), istiocsr.GetName(), roleName)
	}

	return roleName, nil
}

// getClusterRoleObject returns the operand ClusterRole. When namespaceScopedConfigMaps is true,
// the ConfigMap rules are reduced to cluster-wide list and watch, which the operand's ConfigMap
// informer needs; ConfigMap create, get and update are then granted per selected namespace.
func (r *Reconciler) getClusterRoleObject(istioCSRNamespace string, resourceLabels map[string]string, namespaceScopedConfigMaps bool) *rbacv1.ClusterRole {
	clusterRole := common.DecodeObjBytes[*rbacv1.ClusterRole](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(clusterRoleAssetName))
	if namespaceScopedConfigMaps {
		clusterRole.Rules = clusterRoleRulesForNamespaceScopedConfigMaps(clusterRole.Rules)
	}
	updateToUseGenerateName(clusterRole)
	updateResourceLabelsWithIstioMapperLabels(clusterRole, istioCSRNamespace, resourceLabels)
	return clusterRole
}

func updateToUseGenerateName(obj client.Object) {
	obj.SetName("")
	obj.SetGenerateName("cert-manager-istio-csr-")
}

// useStableRBACNameForRecreate pins the object name when status already records one
// but the live resource was deleted; initial install still uses GenerateName.
func useStableRBACNameForRecreate(obj client.Object, statusName string) {
	if statusName == "" {
		return
	}
	obj.SetName(statusName)
	obj.SetGenerateName("")
}

func (r *Reconciler) updateClusterRoleNameInStatus(istiocsr *v1alpha1.IstioCSR, desired, existing *rbacv1.ClusterRole) (string, error) {
	name := desired.GetName()
	if name == "" {
		if existing != nil && existing.GetName() != "" {
			name = existing.GetName()
		} else {
			r.log.Error(fmt.Errorf("error updating clusterrole name in status"), "istiocsr", istiocsr.GetNamespace())
		}
	}
	istiocsr.Status.ClusterRole = name
	return name, r.updateStatus(r.ctx, istiocsr)
}

func (r *Reconciler) createOrApplyClusterRoleBindings(istiocsr *v1alpha1.IstioCSR, clusterRoleName, serviceAccount string, resourceLabels map[string]string, istioCSRCreateRecon bool) error {
	desired := r.getClusterRoleBindingObject(clusterRoleName, serviceAccount, istiocsr.GetNamespace(), resourceLabels)

	var (
		exist           bool
		err             error
		roleBindingName string
		key             client.ObjectKey
		fetched         = &rbacv1.ClusterRoleBinding{}
	)
	r.log.V(4).Info("reconciling clusterrolebinding resource created for istiocsr", "namespace", istiocsr.GetNamespace(), "name", istiocsr.GetName())
	if istiocsr.Status.ClusterRoleBinding != "" {
		roleBindingName = fmt.Sprintf("%s/%s", desired.GetNamespace(), istiocsr.Status.ClusterRoleBinding)
		fetched = &rbacv1.ClusterRoleBinding{}
		key = client.ObjectKey{
			Name:      istiocsr.Status.ClusterRoleBinding,
			Namespace: desired.GetNamespace(),
		}
		exist, err = r.Exists(r.ctx, key, fetched)
		if err != nil {
			return common.FromClientError(err, "failed to check %s clusterrolebinding resource already exists", roleBindingName)
		}
	}
	if istiocsr.Status.ClusterRoleBinding == "" {
		// its possible updating the status might have failed, so will
		// resort to listing the resources and use the label selector to
		// make sure required resource does not exist already.
		clusterRoleBindingsList := &rbacv1.ClusterRoleBindingList{}
		if err := r.List(r.ctx, clusterRoleBindingsList, client.MatchingLabels(desired.GetLabels())); err != nil {
			return common.FromClientError(err, "failed to list clusterrolebinding resources, impacted namespace %s", istiocsr.GetNamespace())
		}
		if len(clusterRoleBindingsList.Items) > 0 {
			if len(clusterRoleBindingsList.Items) != 1 {
				r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "DuplicateResources", "more than 1 clusterrolebinding resources exist with matching labels")
				return common.NewIrrecoverableError(fmt.Errorf("more than 1 clusterrolebinding resources exist with matching labels"), "matched clusterrolebinding resources: %+v", clusterRoleBindingsList.Items)
			}
			clusterRoleBindingsList.Items[0].DeepCopyInto(fetched)

			roleBindingName = fmt.Sprintf("%s/%s", fetched.GetNamespace(), fetched.GetName())
			exist = true
		}
	}

	if exist {
		if istioCSRCreateRecon {
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "ResourceAlreadyExists", "%s clusterrolebinding resource already exists, maybe from previous installation", roleBindingName)
		}
		if hasObjectChanged(desired, fetched) {
			recreate, err := r.handleClusterRoleBindingModification(istiocsr, desired, fetched, roleBindingName)
			if err != nil {
				return err
			}
			if recreate {
				exist = false
			}
		} else {
			r.log.V(4).Info("clusterrolebinding resource already exists and is in expected state", "name", roleBindingName)
		}
	}

	if !exist {
		useStableRBACNameForRecreate(desired, istiocsr.Status.ClusterRoleBinding)
		if desired.GetName() != "" {
			roleBindingName = fmt.Sprintf("%s/%s", desired.GetNamespace(), desired.GetName())
		}
		if err := r.Create(r.ctx, desired); err != nil {
			return common.FromClientError(err, "failed to create %s clusterrolebinding resource", roleBindingName)
		}
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "clusterrolebinding resource %s created", roleBindingName)
	}
	if err := r.updateClusterRoleBindingNameInStatus(istiocsr, desired, fetched); err != nil {
		return common.FromClientError(err, "failed to update %s/%s istiocsr status with %s clusterrolebinding resource name", istiocsr.GetNamespace(), istiocsr.GetName(), roleBindingName)
	}

	return nil
}

func (r *Reconciler) getClusterRoleBindingObject(clusterRoleName, serviceAccount, istiocsrNamespace string, resourceLabels map[string]string) *rbacv1.ClusterRoleBinding {
	clusterRoleBinding := common.DecodeObjBytes[*rbacv1.ClusterRoleBinding](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(clusterRoleBindingAssetName))
	clusterRoleBinding.RoleRef.Name = clusterRoleName
	updateToUseGenerateName(clusterRoleBinding)
	updateResourceLabelsWithIstioMapperLabels(clusterRoleBinding, istiocsrNamespace, resourceLabels)
	updateServiceAccountNamespaceInRBACBindingObject[*rbacv1.ClusterRoleBinding](clusterRoleBinding, serviceAccount, istiocsrNamespace)
	return clusterRoleBinding
}

func (r *Reconciler) updateClusterRoleBindingNameInStatus(istiocsr *v1alpha1.IstioCSR, desired, existing *rbacv1.ClusterRoleBinding) error {
	name := desired.GetName()
	if name == "" {
		if existing != nil && existing.GetName() != "" {
			name = existing.GetName()
		} else {
			r.log.Error(fmt.Errorf("error updating clusterrolebinding name in status"), "istiocsr", istiocsr.GetNamespace())
		}
	}
	istiocsr.Status.ClusterRoleBinding = name
	return r.updateStatus(r.ctx, istiocsr)
}

func (r *Reconciler) createOrApplyRoles(istiocsr *v1alpha1.IstioCSR, resourceLabels map[string]string, istioCSRCreateRecon bool) error {
	desired := r.getRoleObject(istiocsr.GetNamespace(), istiocsr.Spec.IstioCSRConfig.Istio.Namespace, resourceLabels)

	roleName := fmt.Sprintf("%s/%s", desired.GetNamespace(), desired.GetName())
	r.log.V(4).Info("reconciling role resource", "name", roleName)
	fetched := &rbacv1.Role{}
	exist, err := r.Exists(r.ctx, client.ObjectKeyFromObject(desired), fetched)
	if err != nil {
		return common.FromClientError(err, "failed to check %s role resource already exists", roleName)
	}

	if exist {
		if istioCSRCreateRecon {
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "ResourceAlreadyExists", "%s role resource already exists, maybe from previous installation", roleName)
		}
		if hasObjectChanged(desired, fetched) {
			r.log.V(1).Info("role has been modified, updating to desired state", "name", roleName)
			if err := r.UpdateWithRetry(r.ctx, desired); err != nil {
				return common.FromClientError(err, "failed to update %s role resource", roleName)
			}
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "role resource %s reconciled back to desired state", roleName)
		} else {
			r.log.V(4).Info("role resource already exists and is in expected state", "name", roleName)
		}
	}

	if !exist {
		if err := r.Create(r.ctx, desired); err != nil {
			return common.FromClientError(err, "failed to create %s role resource", roleName)
		}
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "role resource %s created", roleName)
	}

	return nil
}

func (r *Reconciler) getRoleObject(istiocsrNamespace, roleNamespace string, resourceLabels map[string]string) *rbacv1.Role {
	role := common.DecodeObjBytes[*rbacv1.Role](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleAssetName))
	common.UpdateNamespace(role, roleNamespace)
	updateResourceLabelsWithIstioMapperLabels(role, istiocsrNamespace, resourceLabels)
	return role
}

func (r *Reconciler) createOrApplyRoleBindings(istiocsr *v1alpha1.IstioCSR, serviceAccount string, resourceLabels map[string]string, istioCSRCreateRecon bool) error {
	desired := r.getRoleBindingObject(serviceAccount, istiocsr.GetNamespace(), istiocsr.Spec.IstioCSRConfig.Istio.Namespace, resourceLabels)

	roleBindingName := fmt.Sprintf("%s/%s", desired.GetNamespace(), desired.GetName())
	r.log.V(4).Info("reconciling rolebinding resource", "name", roleBindingName)
	fetched := &rbacv1.RoleBinding{}
	exist, err := r.Exists(r.ctx, client.ObjectKeyFromObject(desired), fetched)
	if err != nil {
		return common.FromClientError(err, "failed to check %s rolebinding resource already exists", roleBindingName)
	}

	if exist {
		if istioCSRCreateRecon {
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "ResourceAlreadyExists", "%s rolebinding resource already exists, maybe from previous installation", roleBindingName)
		}
		if hasObjectChanged(desired, fetched) {
			r.log.V(1).Info("rolebinding has been modified, updating to desired state", "name", roleBindingName)
			if err := r.UpdateWithRetry(r.ctx, desired); err != nil {
				return common.FromClientError(err, "failed to update %s rolebinding resource", roleBindingName)
			}
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "rolebinding resource %s reconciled back to desired state", roleBindingName)
		} else {
			r.log.V(4).Info("rolebinding resource already exists and is in expected state", "name", roleBindingName)
		}
	}

	if !exist {
		if err := r.Create(r.ctx, desired); err != nil {
			return common.FromClientError(err, "failed to create %s rolebinding resource", roleBindingName)
		}
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "rolebinding resource %s created", roleBindingName)
	}

	return nil
}

func (r *Reconciler) getRoleBindingObject(serviceAccount, istiocsrNamespace, roleNamespace string, resourceLabels map[string]string) *rbacv1.RoleBinding {
	roleBinding := common.DecodeObjBytes[*rbacv1.RoleBinding](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleBindingAssetName))
	common.UpdateNamespace(roleBinding, roleNamespace)
	updateResourceLabelsWithIstioMapperLabels(roleBinding, istiocsrNamespace, resourceLabels)
	updateServiceAccountNamespaceInRBACBindingObject[*rbacv1.RoleBinding](roleBinding, serviceAccount, istiocsrNamespace)
	return roleBinding
}

func (r *Reconciler) createOrApplyRoleForLeases(istiocsr *v1alpha1.IstioCSR, resourceLabels map[string]string, istioCSRCreateRecon bool) error {
	desired := r.getRoleForLeasesObject(istiocsr.GetNamespace(), istiocsr.Spec.IstioCSRConfig.Istio.Namespace, resourceLabels)

	roleName := fmt.Sprintf("%s/%s", desired.GetNamespace(), desired.GetName())
	r.log.V(4).Info("reconciling role for lease resource", "name", roleName)
	fetched := &rbacv1.Role{}
	exist, err := r.Exists(r.ctx, client.ObjectKeyFromObject(desired), fetched)
	if err != nil {
		return common.FromClientError(err, "failed to check %s role resource already exists", roleName)
	}

	if exist {
		if istioCSRCreateRecon {
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "ResourceAlreadyExists", "%s role resource already exists, maybe from previous installation", roleName)
		}
		if hasObjectChanged(desired, fetched) {
			r.log.V(1).Info("role has been modified, updating to desired state", "name", roleName)
			if err := r.UpdateWithRetry(r.ctx, desired); err != nil {
				return common.FromClientError(err, "failed to update %s role resource", roleName)
			}
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "role resource %s reconciled back to desired state", roleName)
		} else {
			r.log.V(4).Info("role resource already exists and is in expected state", "name", roleName)
		}
	}

	if !exist {
		if err := r.Create(r.ctx, desired); err != nil {
			return common.FromClientError(err, "failed to create %s role resource", roleName)
		}
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "role resource %s created", roleName)
	}

	return nil
}

func (r *Reconciler) getRoleForLeasesObject(istiocsrNamespace, roleNamespace string, resourceLabels map[string]string) *rbacv1.Role {
	role := common.DecodeObjBytes[*rbacv1.Role](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleLeasesAssetName))
	common.UpdateNamespace(role, roleNamespace)
	updateResourceLabelsWithIstioMapperLabels(role, istiocsrNamespace, resourceLabels)
	return role
}

func (r *Reconciler) createOrApplyRoleBindingForLeases(istiocsr *v1alpha1.IstioCSR, serviceAccount string, resourceLabels map[string]string, istioCSRCreateRecon bool) error {
	desired := r.getRoleBindingForLeasesObject(serviceAccount, istiocsr.GetNamespace(), istiocsr.Spec.IstioCSRConfig.Istio.Namespace, resourceLabels)

	roleBindingName := fmt.Sprintf("%s/%s", desired.GetNamespace(), desired.GetName())
	r.log.V(4).Info("reconciling rolebinding for lease resource", "name", roleBindingName)
	fetched := &rbacv1.RoleBinding{}
	exist, err := r.Exists(r.ctx, client.ObjectKeyFromObject(desired), fetched)
	if err != nil {
		return common.FromClientError(err, "failed to check %s rolebinding resource already exists", roleBindingName)
	}

	if exist {
		if istioCSRCreateRecon {
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "ResourceAlreadyExists", "%s rolebinding resource already exists, maybe from previous installation", roleBindingName)
		}
		if hasObjectChanged(desired, fetched) {
			r.log.V(1).Info("rolebinding has been modified, updating to desired state", "name", roleBindingName)
			if err := r.UpdateWithRetry(r.ctx, desired); err != nil {
				return common.FromClientError(err, "failed to update %s rolebinding resource", roleBindingName)
			}
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "rolebinding resource %s reconciled back to desired state", roleBindingName)
		} else {
			r.log.V(4).Info("rolebinding resource already exists and is in expected state", "name", roleBindingName)
		}
	}

	if !exist {
		if err := r.Create(r.ctx, desired); err != nil {
			return common.FromClientError(err, "failed to create %s rolebinding resource", roleBindingName)
		}
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "rolebinding resource %s created", roleBindingName)
	}

	return nil
}

func (r *Reconciler) getRoleBindingForLeasesObject(serviceAccount, istiocsrNamespace, roleNamespace string, resourceLabels map[string]string) *rbacv1.RoleBinding {
	roleBinding := common.DecodeObjBytes[*rbacv1.RoleBinding](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleBindingLeasesAssetName))
	common.UpdateNamespace(roleBinding, roleNamespace)
	updateResourceLabelsWithIstioMapperLabels(roleBinding, istiocsrNamespace, resourceLabels)
	updateServiceAccountNamespaceInRBACBindingObject[*rbacv1.RoleBinding](roleBinding, serviceAccount, istiocsrNamespace)
	return roleBinding
}

func updateServiceAccountNamespaceInRBACBindingObject[Object *rbacv1.RoleBinding | *rbacv1.ClusterRoleBinding](obj Object, serviceAccount, newNamespace string) {
	var subjects *[]rbacv1.Subject
	switch o := any(obj).(type) {
	case *rbacv1.ClusterRoleBinding:
		subjects = &o.Subjects
	case *rbacv1.RoleBinding:
		subjects = &o.Subjects
	}
	for i := range *subjects {
		if (*subjects)[i].Kind == roleBindingSubjectKind && (*subjects)[i].Name == serviceAccount {
			(*subjects)[i].Namespace = newNamespace
		}
	}
}

// handleClusterRoleBindingModification reconciles a drifted ClusterRoleBinding back to its desired state.
// It copies the live object's name onto the desired spec (which was built with GenerateName for creation)
// and then attempts an in-place update. Because the Kubernetes API treats RoleRef as immutable, a RoleRef
// change requires deleting the existing binding first; in that case recreate is returned as true so the
// caller can issue a fresh Create.
func (r *Reconciler) handleClusterRoleBindingModification(istiocsr *v1alpha1.IstioCSR, desired, fetched *rbacv1.ClusterRoleBinding, roleBindingName string) (recreate bool, err error) {
	r.log.V(1).Info("clusterrolebinding has been modified, updating to desired state", "name", roleBindingName)
	// desired is built with GenerateName for create; for update the name must match the live object.
	desired.SetName(fetched.GetName())
	desired.SetGenerateName("")
	// ClusterRoleBinding.RoleRef is immutable; a new ClusterRole name (e.g. after delete/recreate
	// with GenerateName) cannot be applied via Update.
	if rbacRoleBindingRefModified(desired, fetched) {
		r.log.V(1).Info("clusterrolebinding roleRef changed, deleting for recreation (roleRef is immutable)", "name", roleBindingName)
		if err := r.Delete(r.ctx, fetched); err != nil {
			if !apierrors.IsNotFound(err) {
				return recreate, common.FromClientError(err, "failed to delete %s clusterrolebinding to replace roleRef", roleBindingName)
			}
		}
		recreate = true
		return recreate, nil
	}
	if err := r.UpdateWithRetry(r.ctx, desired); err != nil {
		return recreate, common.FromClientError(err, "failed to update %s clusterrolebinding resource", roleBindingName)
	}
	r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "clusterrolebinding resource %s reconciled back to desired state", roleBindingName)
	return recreate, nil
}
