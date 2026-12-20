package istiocsr

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/operator/assets"
)

func (r *Reconciler) createOrApplyServiceAccounts(istiocsr *v1alpha1.IstioCSR, resourceLabels map[string]string, istioCSRCreateRecon bool) error {
	desired := r.getServiceAccountObject(istiocsr, resourceLabels)

	serviceAccountName := fmt.Sprintf("%s/%s", desired.GetNamespace(), desired.GetName())
	r.log.V(4).Info("reconciling serviceaccount resource", "name", serviceAccountName)
	fetched := &corev1.ServiceAccount{}
	exist, err := r.Exists(r.ctx, client.ObjectKeyFromObject(desired), fetched)
	if err != nil {
		return common.FromClientError(err, "failed to check %s serviceaccount resource already exists", serviceAccountName)
	}

	if exist {
		if istioCSRCreateRecon {
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "ResourceAlreadyExists", "%s serviceaccount resource already exists, maybe from previous installation", serviceAccountName)
		}
		if hasObjectChanged(desired, fetched) {
			r.log.V(1).Info("serviceaccount has been modified, updating to desired state", "name", serviceAccountName)
			if err := r.UpdateWithRetry(r.ctx, desired); err != nil {
				return common.FromClientError(err, "failed to update %s serviceaccount resource", serviceAccountName)
			}
			r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "serviceaccount resource %s reconciled back to desired state", serviceAccountName)
		} else {
			r.log.V(4).Info("serviceaccount resource already exists and is in expected state", "name", serviceAccountName)
		}
	}

	if !exist {
		if err := r.Create(r.ctx, desired); err != nil {
			return common.FromClientError(err, "failed to create %s serviceaccount resource", serviceAccountName)
		}
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "serviceaccount resource %s created", serviceAccountName)
	}

	if err := r.updateServiceAccountNameInStatus(istiocsr, desired); err != nil {
		return common.FromClientError(err, "failed to update %s/%s istiocsr status with %s serviceaccount resource name", istiocsr.GetNamespace(), istiocsr.GetName(), serviceAccountName)
	}
	return nil
}

func (r *Reconciler) getServiceAccountObject(istiocsr *v1alpha1.IstioCSR, resourceLabels map[string]string) *corev1.ServiceAccount {
	serviceAccount := common.DecodeObjBytes[*corev1.ServiceAccount](codecs, corev1.SchemeGroupVersion, assets.MustAsset(serviceAccountAssetName))
	common.UpdateNamespace(serviceAccount, istiocsr.GetNamespace())
	common.UpdateResourceLabels(serviceAccount, resourceLabels)
	return serviceAccount
}

func (r *Reconciler) updateServiceAccountNameInStatus(istiocsr *v1alpha1.IstioCSR, serviceAccount *corev1.ServiceAccount) error {
	if istiocsr.Status.ServiceAccount == serviceAccount.GetName() {
		return nil
	}
	istiocsr.Status.ServiceAccount = serviceAccount.GetName()
	return r.updateStatus(r.ctx, istiocsr)
}

// operandServiceAccountName returns the name of the istio-csr operand ServiceAccount.
func operandServiceAccountName() string {
	return common.DecodeObjBytes[*corev1.ServiceAccount](codecs, corev1.SchemeGroupVersion, assets.MustAsset(serviceAccountAssetName)).GetName()
}
