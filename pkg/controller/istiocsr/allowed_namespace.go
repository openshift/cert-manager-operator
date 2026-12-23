package istiocsr

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
)

const (
	// IstioCSRAllowedNamespaceEnvVarName is the operator environment variable that sets the
	// single namespace where a new IstioCSR may be processed. It can be set on the OLM
	// Subscription with spec.config.env. Empty or unset means no namespace is allowed for an
	// initial create. IstioCSR resources that already have a non-empty status.istioCSRImage
	// continue to reconcile regardless of this value; changing it does not uninstall that
	// IstioCSR — cluster-admin must clean it up.
	IstioCSRAllowedNamespaceEnvVarName = "ISTIOCSR_ALLOWED_NAMESPACE"
)

// AllowedNamespaceFromEnv parses IstioCSRAllowedNamespaceEnvVarName. An unset, empty, or
// whitespace-only value returns "" (no namespace allowed for initial create).
func AllowedNamespaceFromEnv(lookupEnv func(string) (string, bool)) string {
	value, ok := lookupEnv(IstioCSRAllowedNamespaceEnvVarName)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

// namespaceAllowed reports whether namespace matches the configured allowed namespace.
func (r *Reconciler) namespaceAllowed(namespace string) bool {
	allowed := r.admissionPolicy.AllowedNamespace
	return allowed != "" && namespace == allowed
}

// rejectDisallowedNamespace records that an unprocessed IstioCSR is outside the allowed
// namespace. It does not add a finalizer so the object remains easy to delete.
func (r *Reconciler) rejectDisallowedNamespace(istiocsr *v1alpha1.IstioCSR) (ctrl.Result, error) {
	statusMessage := fmt.Sprintf(
		"namespace %s is not in ISTIOCSR_ALLOWED_NAMESPACE: %s; istiocsr %s/%s will not be processed",
		istiocsr.GetNamespace(),
		r.admissionPolicy.AllowedNamespace,
		istiocsr.GetNamespace(),
		istiocsr.GetName(),
	)
	r.log.Info(statusMessage,
		"namespace", istiocsr.GetNamespace(),
		"allowedNamespace", r.admissionPolicy.AllowedNamespace,
	)
	r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "IstioCSRNamespaceNotAllowed", "%s", statusMessage)

	var updateErr error
	if istiocsr.Status.SetCondition(v1alpha1.Ready, metav1.ConditionFalse, v1alpha1.ReasonFailed, statusMessage) {
		updateErr = r.updateCondition(istiocsr, nil)
	}
	return ctrl.Result{}, updateErr
}
