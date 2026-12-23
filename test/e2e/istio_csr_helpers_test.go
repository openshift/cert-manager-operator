//go:build e2e
// +build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr"
	"github.com/openshift/cert-manager-operator/test/library"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

type LogEntry struct {
	CertChain []string `json:"certChain"`
}

const (
	grpcurlLogExcerptMaxLen = 512

	// Must match unexported controller finalizer in pkg/controller/istiocsr.
	istioCSRControllerFinalizer = "istiocsr.openshift.operator.io/cert-manager-istio-csr-controller"
)

func formatGRPCurlLogExcerpt(logData []byte) string {
	if len(logData) == 0 {
		return "<empty>"
	}

	excerpt := logData
	if len(excerpt) > grpcurlLogExcerptMaxLen {
		excerpt = append(append([]byte(nil), excerpt[:grpcurlLogExcerptMaxLen]...), []byte("...")...)
	}
	return strings.ReplaceAll(string(excerpt), "\n", `\n`)
}

// parseGRPCurlLogEntry extracts the grpcurl CreateCertificate JSON response from pod logs.
// It accepts compact or multi-line JSON, and falls back to the last valid line when retries
// leave non-JSON noise before or after the response.
func parseGRPCurlLogEntry(logData []byte) (LogEntry, error) {
	trimmed := bytes.TrimSpace(logData)
	var entry LogEntry
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &entry) == nil {
		return entry, nil
	}

	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		if err := json.Unmarshal(line, &entry); err == nil {
			return entry, nil
		}
	}

	return LogEntry{}, fmt.Errorf(
		"no valid grpcurl JSON log entry found in pod logs (excerpt: %s)",
		formatGRPCurlLogExcerpt(trimmed),
	)
}

// waitForIstioCSROperandReady waits for the cert-manager-istio-csr deployment and IstioCSR CR status.
func waitForIstioCSROperandReady(ctx context.Context, clientset *kubernetes.Clientset, loader library.DynamicResourceLoader, namespace string) (v1alpha1.IstioCSRStatus, error) {
	if err := pollTillDeploymentAvailable(ctx, clientset, namespace, istioCSRGRPCServiceName); err != nil {
		return v1alpha1.IstioCSRStatus{}, err
	}
	return pollTillIstioCSRAvailable(ctx, loader, namespace, istioCSRResourceName)
}

// expectIstioCSROperandReady waits for the operand to become ready and fails the spec on error.
func expectIstioCSROperandReady(ctx context.Context, clientset *kubernetes.Clientset, loader library.DynamicResourceLoader, namespace string) v1alpha1.IstioCSRStatus {
	By("waiting for IstioCSR operand to become ready")
	status, err := waitForIstioCSROperandReady(ctx, clientset, loader, namespace)
	Expect(err).NotTo(HaveOccurred())
	return status
}

// waitForIstioCSRNamespaceRejected waits until the IstioCSR reports Ready=False because its
// namespace is outside ISTIOCSR_ALLOWED_NAMESPACES.
func waitForIstioCSRNamespaceRejected(ctx context.Context, namespace string) (*v1alpha1.IstioCSR, error) {
	var last *v1alpha1.IstioCSR
	err := wait.PollUntilContextTimeout(ctx, fastPollInterval, lowTimeout, true, func(ctx context.Context) (bool, error) {
		obj, err := certmanageroperatorclient.OperatorV1alpha1().IstioCSRs(namespace).Get(ctx, istioCSRResourceName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		last = obj
		ready := meta.FindStatusCondition(obj.Status.Conditions, v1alpha1.Ready)
		if ready == nil {
			return false, nil
		}
		if ready.Status != metav1.ConditionFalse {
			return false, nil
		}
		if !strings.Contains(ready.Message, istiocsr.IstioCSRAllowedNamespacesEnvVarName) {
			return false, nil
		}
		return true, nil
	})
	return last, err
}

// expectIstioCSRNamespaceRejected waits for the allowlist reject status and fails the spec on error.
func expectIstioCSRNamespaceRejected(ctx context.Context, namespace string) *v1alpha1.IstioCSR {
	By("waiting for IstioCSR to be rejected for a disallowed namespace")
	obj, err := waitForIstioCSRNamespaceRejected(ctx, namespace)
	Expect(err).NotTo(HaveOccurred())
	Expect(obj).NotTo(BeNil())
	return obj
}

// istioCSRIsProcessed reports whether the IstioCSR has a non-empty status.istioCSRImage,
// the sticky signal that the operator has reconciled it via the status subresource.
func istioCSRIsProcessed(obj *v1alpha1.IstioCSR) bool {
	if obj == nil {
		return false
	}
	return obj.Status.IstioCSRImage != ""
}

// istioCSRHasControllerFinalizer reports whether the IstioCSR has the controller finalizer.
func istioCSRHasControllerFinalizer(obj *v1alpha1.IstioCSR) bool {
	if obj == nil {
		return false
	}
	return slices.Contains(obj.GetFinalizers(), istioCSRControllerFinalizer)
}

// istioCSROperandDeploymentAbsent reports whether the cert-manager-istio-csr Deployment is absent.
func istioCSROperandDeploymentAbsent(ctx context.Context, clientset *kubernetes.Clientset, namespace string) (bool, error) {
	_, err := clientset.AppsV1().Deployments(namespace).Get(ctx, istioCSRGRPCServiceName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// deleteIstioCSROperandDeployment removes a leftover cert-manager-istio-csr Deployment.
// Deleting an IstioCSR CR does not remove the operand (cleanUp is a no-op), so allowlist
// specs that assert "Deployment must not be created" must clear leftovers first.
func deleteIstioCSROperandDeployment(ctx context.Context, clientset *kubernetes.Clientset, namespace string) error {
	err := clientset.AppsV1().Deployments(namespace).Delete(ctx, istioCSRGRPCServiceName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Deployment %s/%s: %w", namespace, istioCSRGRPCServiceName, err)
	}
	return wait.PollUntilContextTimeout(ctx, fastPollInterval, lowTimeout, true, func(context.Context) (bool, error) {
		return istioCSROperandDeploymentAbsent(ctx, clientset, namespace)
	})
}

// setIstioCSRAllowedNamespaces patches the Subscription env and waits for the operator Deployment
// to pick up the value. An empty value removes the env var.
func setIstioCSRAllowedNamespaces(ctx context.Context, loader library.DynamicResourceLoader, namespaces string) error {
	envName := istiocsr.IstioCSRAllowedNamespacesEnvVarName
	if err := patchSubscriptionWithEnvVars(ctx, loader, map[string]string{envName: namespaces}); err != nil {
		return err
	}
	if namespaces == "" {
		return waitForDeploymentEnvVarRemovedAndRollout(ctx, operatorNamespace, operatorDeploymentName, envName, highTimeout)
	}
	return waitForDeploymentEnvVarAndRollout(ctx, operatorNamespace, operatorDeploymentName, envName, namespaces, highTimeout)
}

// ensureIstioCSRAllowedNamespacesForSuite waits for ISTIOCSR_ALLOWED_NAMESPACES to appear on the
// operator Deployment when it is OLM-managed. The caller is expected to have already patched the
// Subscription. local-run (0 replicas) skips the rollout wait.
func ensureIstioCSRAllowedNamespacesForSuite(ctx context.Context, loader library.DynamicResourceLoader, namespace string) {
	installed, err := certManagerOperatorSubscriptionInstalled(ctx, loader)
	Expect(err).NotTo(HaveOccurred(), "checking whether the operator Subscription is installed")
	if !installed {
		By("skipping ISTIOCSR_ALLOWED_NAMESPACES rollout wait; operator is not installed through an OLM Subscription")
		return
	}
	olmManaged, err := operatorDeploymentManagedByOLM(ctx)
	Expect(err).NotTo(HaveOccurred(), "checking whether the operator Deployment is managed by OLM")
	if !olmManaged {
		By("skipping ISTIOCSR_ALLOWED_NAMESPACES rollout wait; operator Deployment has 0 replicas (local-run)")
		return
	}

	envName := istiocsr.IstioCSRAllowedNamespacesEnvVarName
	By(fmt.Sprintf("waiting for operator deployment to pick up %s=%s", envName, namespace))
	Expect(waitForDeploymentEnvVarAndRollout(ctx, operatorNamespace, operatorDeploymentName, envName, namespace, highTimeout)).To(Succeed(),
		"waiting for operator deployment to pick up %s=%s", envName, namespace)
}
