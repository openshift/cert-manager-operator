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
	// IstioCSRAllowedNamespacesEnvVarName is the operator environment variable that lists
	// namespaces where a new IstioCSR may be processed. It can be set on the OLM Subscription
	// with spec.config.env. Comma-separated namespace names; empty or unset means no namespace
	// is allowed for an initial create. IstioCSR resources that already have a non-empty
	// status.istioCSRImage continue to reconcile regardless of this list; removing a
	// namespace does not uninstall that IstioCSR — cluster-admin must clean it up.
	IstioCSRAllowedNamespacesEnvVarName = "ISTIOCSR_ALLOWED_NAMESPACES"
)

// AllowedNamespacesFromEnv parses IstioCSRAllowedNamespacesEnvVarName. An unset or empty
// value returns nil (no namespaces allowed for initial create).
func AllowedNamespacesFromEnv(lookupEnv func(string) (string, bool)) []string {
	value, ok := lookupEnv(IstioCSRAllowedNamespacesEnvVarName)
	if !ok || value == "" {
		return nil
	}
	return parseAllowedNamespaces(value)
}

// parseAllowedNamespaces splits a comma-separated list, trims spaces, and drops empty tokens.
func parseAllowedNamespaces(value string) []string {
	var namespaces []string
	for _, part := range strings.Split(value, ",") {
		ns := strings.TrimSpace(part)
		if ns == "" {
			continue
		}
		namespaces = append(namespaces, ns)
	}
	return namespaces
}

// isNamespaceAllowed reports whether namespace is present in allowed.
func isNamespaceAllowed(namespace string, allowed []string) bool {
	for _, ns := range allowed {
		if ns == namespace {
			return true
		}
	}
	return false
}

func (r *Reconciler) namespaceAllowed(namespace string) bool {
	return isNamespaceAllowed(namespace, r.admissionPolicy.AllowedNamespaces)
}

// rejectDisallowedNamespace records that an unprocessed IstioCSR is outside the allowlist.
// It does not add a finalizer so the object remains easy to delete.
func (r *Reconciler) rejectDisallowedNamespace(istiocsr *v1alpha1.IstioCSR) (ctrl.Result, error) {
	statusMessage := fmt.Sprintf(
		"namespace %s is not in ISTIOCSR_ALLOWED_NAMESPACES: %s; istiocsr %s/%s will not be processed",
		istiocsr.GetNamespace(),
		strings.Join(r.admissionPolicy.AllowedNamespaces, ","),
		istiocsr.GetNamespace(),
		istiocsr.GetName(),
	)
	r.log.Info(statusMessage,
		"namespace", istiocsr.GetNamespace(),
		"allowedNamespaces", r.admissionPolicy.AllowedNamespaces,
	)
	r.eventRecorder.Eventf(istiocsr, corev1.EventTypeWarning, "IstioCSRNamespaceNotAllowed", "%s", statusMessage)

	var updateErr error
	if istiocsr.Status.SetCondition(v1alpha1.Ready, metav1.ConditionFalse, v1alpha1.ReasonFailed, statusMessage) {
		updateErr = r.updateCondition(istiocsr, nil)
	}
	return ctrl.Result{}, updateErr
}
