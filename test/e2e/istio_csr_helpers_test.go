//go:build e2e
// +build e2e

package e2e

import (
	"context"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/test/library"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"
)

const istioCSROperandManifest = "testdata/istio/istio_csr_template.yaml"

// istioCSRConfigForNS returns overrides for the IstioCSR template. On 1.19 the
// template only consumes ClusterID and IstioDataPlaneNamespaceSelector; the
// namespace argument is unused but kept for call-site parity with newer branches.
func istioCSRConfigForNS(_ string, overrides IstioCSRConfig) IstioCSRConfig {
	return overrides
}

// expectIstioCSROperandReady waits for the cert-manager-istio-csr deployment and
// the IstioCSR CR status, failing the spec on error.
func expectIstioCSROperandReady(ctx context.Context, clientset *kubernetes.Clientset, loader library.DynamicResourceLoader, namespace string) v1alpha1.IstioCSRStatus {
	By("waiting for IstioCSR operand to become ready")
	Expect(pollTillDeploymentAvailable(ctx, clientset, namespace, "cert-manager-istio-csr")).To(Succeed())
	status, err := pollTillIstioCSRAvailable(ctx, loader, namespace, "default")
	Expect(err).NotTo(HaveOccurred())
	return status
}
