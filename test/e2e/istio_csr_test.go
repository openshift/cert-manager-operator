//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/url"
	"path/filepath"

	testutils "github.com/openshift/cert-manager-operator/pkg/controller/istiocsr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/test/library"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type LogEntry struct {
	CertChain []string `json:"certChain"`
}

type IstioCSRConfig struct {
	ClusterID                       string
	IstioDataPlaneNamespaceSelector string
}

var _ = Describe("Istio-CSR", Ordered, Label("Platform:Generic", "Feature:IstioCSR"), func() {
	ctx := context.TODO()
	var clientset *kubernetes.Clientset

	generateCSR := func() string {
		csrTemplate := &x509.CertificateRequest{
			Subject: pkix.Name{
				Organization:       []string{"My Organization"},
				OrganizationalUnit: []string{"IT Department"},
				Country:            []string{"US"},
				Locality:           []string{"Los Angeles"},
				Province:           []string{"California"},
			},
			URIs: []*url.URL{
				{Scheme: "spiffe", Host: "cluster.local", Path: "/ns/istio-system/sa/cert-manager-istio-csr"},
			},
			SignatureAlgorithm: x509.SHA256WithRSA,
		}

		csr, err := library.GenerateCSR(csrTemplate)
		Expect(err).Should(BeNil())
		return csr
	}

	waitForIstioCSRReady := func(ns *corev1.Namespace) v1alpha1.IstioCSRStatus {
		By("poll till cert-manager-istio-csr deployment is available")
		err := pollTillDeploymentAvailable(ctx, clientset, ns.Name, "cert-manager-istio-csr")
		Expect(err).Should(BeNil())

		By("poll till istiocsr object is available")
		istioCSRStatus, err := pollTillIstioCSRAvailable(ctx, loader, ns.Name, "default")
		Expect(err).Should(BeNil())

		return istioCSRStatus
	}

	BeforeAll(func() {
		var err error
		clientset, err = kubernetes.NewForConfig(cfg)
		Expect(err).Should(BeNil())

		By("increase operator log verbosity")
		err = patchSubscriptionWithEnvVars(ctx, loader, map[string]string{
			"OPERATOR_LOG_LEVEL": "5",
		})
		Expect(err).NotTo(HaveOccurred())
	})

	var ns *corev1.Namespace

	BeforeEach(func() {
		By("waiting for operator status to become available")
		err := VerifyHealthyOperatorConditions(certmanageroperatorclient.OperatorV1alpha1())
		Expect(err).NotTo(HaveOccurred(), "Operator is expected to be available")

		By("creating a test namespace")
		namespace, err := loader.CreateTestingNS("istio-system", true)
		Expect(err).NotTo(HaveOccurred())
		ns = namespace

		By("creating cluster issuer")
		loader.CreateFromFile(testassets.ReadFile, filepath.Join("testdata", "self_signed", "cluster_issuer.yaml"), ns.Name)
		DeferCleanup(func() {
			loader.DeleteFromFile(testassets.ReadFile, filepath.Join("testdata", "self_signed", "cluster_issuer.yaml"), ns.Name)
		})

		By("issuing TLS certificate")
		loader.CreateFromFile(testassets.ReadFile, filepath.Join("testdata", "self_signed", "certificate.yaml"), ns.Name)
		DeferCleanup(func() {
			loader.DeleteFromFile(testassets.ReadFile, filepath.Join("testdata", "self_signed", "certificate.yaml"), ns.Name)
		})

		err = waitForCertificateReadiness(ctx, "my-selfsigned-ca", ns.Name)
		Expect(err).NotTo(HaveOccurred())

		By("creating istio-ca issuer")
		loader.CreateFromFile(testassets.ReadFile, filepath.Join("testdata", "istio", "istio_ca_issuer.yaml"), ns.Name)
		DeferCleanup(func() {
			loader.DeleteFromFile(testassets.ReadFile, filepath.Join("testdata", "istio", "istio_ca_issuer.yaml"), ns.Name)
		})

		DeferCleanup(func() {
			By("deleting cluster-scoped RBAC resources of the istio-csr agent")
			clientset.RbacV1().ClusterRoles().DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/name=cert-manager-istio-csr",
			})
			clientset.RbacV1().ClusterRoleBindings().DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/name=cert-manager-istio-csr",
			})

			By("deleting the test namespace")
			loader.DeleteTestingNS(ns.Name, func() bool { return CurrentSpecReport().Failed() })
		})
	})

	Context("grpc call istio.v1.auth.IstioCertificateService/CreateCertificate to istio-csr agent", func() {
		BeforeEach(func() {
			By("reading proto file from testdata")
			protoBytes, err := testassets.ReadFile("testdata/ca.proto")
			Expect(err).Should(BeNil())
			protoContent := string(protoBytes)
			Expect(protoContent).NotTo(BeEmpty())

			By("creating proto config map")
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "proto-cm",
					Namespace: ns.Name,
				},
				Data: map[string]string{
					"ca.proto": protoContent,
				},
			}
			_, err = clientset.CoreV1().ConfigMaps(ns.Name).Create(ctx, configMap, metav1.CreateOptions{})
			Expect(err).Should(BeNil())
			DeferCleanup(func() {
				clientset.CoreV1().ConfigMaps(ns.Name).Delete(ctx, configMap.Name, metav1.DeleteOptions{})
			})
		})

		It("should return cert-chain as response", func() {
			serviceAccountName := "cert-manager-istio-csr"
			grpcAppName := "grpcurl-istio-csr"

			By("creating istiocsr.operator.openshift.io resource")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)

			istioCSRStatus := waitForIstioCSRReady(ns)

			By("poll till the service account is available")
			err := pollTillServiceAccountAvailable(ctx, clientset, ns.Name, serviceAccountName)
			Expect(err).Should(BeNil())

			By("generate csr request")
			csr := generateCSR()

			By("creating an grpcurl job")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRGRPCurlJobConfig{
					CertificateSigningRequest: csr,
					IstioCSRStatus:            istioCSRStatus,
				},
			), filepath.Join("testdata", "istio", "grpcurl_job.yaml"), ns.Name)
			DeferCleanup(func() {
				policy := metav1.DeletePropagationBackground
				clientset.BatchV1().Jobs(ns.Name).Delete(ctx, grpcAppName, metav1.DeleteOptions{PropagationPolicy: &policy})
			})

			By("waiting for the job to be completed")
			err = pollTillJobCompleted(ctx, clientset, ns.Name, grpcAppName)
			Expect(err).Should(BeNil())

			By("fetching logs of the grpcurl job")
			pods, err := clientset.CoreV1().Pods(ns.Name).List(context.TODO(), metav1.ListOptions{
				LabelSelector: fmt.Sprintf("app=%s", grpcAppName),
			})
			Expect(err).Should(BeNil())

			By("fetching succeeded pod name")
			var succeededPodName string
			for _, pod := range pods.Items {
				if pod.Status.Phase == corev1.PodSucceeded {
					succeededPodName = pod.Name
				}
			}
			Expect(succeededPodName).ShouldNot(BeEmpty())

			req := clientset.CoreV1().Pods(ns.Name).GetLogs(succeededPodName, &corev1.PodLogOptions{})
			logs, err := req.Stream(context.TODO())
			Expect(err).Should(BeNil())
			defer logs.Close()

			logData, err := io.ReadAll(logs)
			Expect(err).Should(BeNil())

			var entry LogEntry
			err = json.Unmarshal(logData, &entry)
			Expect(err).Should(BeNil())
			Expect(entry.CertChain).ShouldNot(BeEmpty())

			By("validating each certificate")
			for _, certPEM := range entry.CertChain {
				err = library.ValidateCertificate(certPEM, "my-selfsigned-ca")
				Expect(err).Should(BeNil())
			}
		})

		It("should accept gRPC calls with correct clusterID", func() {
			grpcAppName := "grpcurl-istio-csr-cluster-id"

			By("creating istiocsr.operator.openshift.io resource with custom clusterID")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{
					ClusterID: clusterName,
				},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{
					ClusterID: clusterName,
				},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)

			istioCSRStatus := waitForIstioCSRReady(ns)

			By("poll till the service account is available")
			err := pollTillServiceAccountAvailable(ctx, clientset, ns.Name, "cert-manager-istio-csr")
			Expect(err).Should(BeNil())

			By("generate csr request")
			csr := generateCSR()

			By("creating grpcurl job with matching clusterID")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRGRPCurlJobConfig{
					CertificateSigningRequest: csr,
					IstioCSRStatus:            istioCSRStatus,
					ClusterID:                 clusterName, // matches the IstioCSR resource
					JobName:                   grpcAppName,
				},
			), filepath.Join("testdata", "istio", "grpcurl_job_with_cluster_id.yaml"), ns.Name)
			DeferCleanup(func() {
				policy := metav1.DeletePropagationBackground
				clientset.BatchV1().Jobs(ns.Name).Delete(ctx, grpcAppName, metav1.DeleteOptions{PropagationPolicy: &policy})
			})

			By("waiting for the job to be completed")
			err = pollTillJobCompleted(ctx, clientset, ns.Name, grpcAppName)
			Expect(err).Should(BeNil())

			By("verifying successful certificate response")
			pods, err := clientset.CoreV1().Pods(ns.Name).List(context.TODO(), metav1.ListOptions{
				LabelSelector: fmt.Sprintf("app=%s", grpcAppName),
			})
			Expect(err).Should(BeNil())

			var succeededPodName string
			for _, pod := range pods.Items {
				if pod.Status.Phase == corev1.PodSucceeded {
					succeededPodName = pod.Name
				}
			}
			Expect(succeededPodName).ShouldNot(BeEmpty())

			req := clientset.CoreV1().Pods(ns.Name).GetLogs(succeededPodName, &corev1.PodLogOptions{})
			logs, err := req.Stream(context.TODO())
			Expect(err).Should(BeNil())
			defer logs.Close()

			logData, err := io.ReadAll(logs)
			Expect(err).Should(BeNil())

			var entry LogEntry
			err = json.Unmarshal(logData, &entry)
			Expect(err).Should(BeNil())
			Expect(entry.CertChain).ShouldNot(BeEmpty())
		})

		It("should reject gRPC calls with wrong clusterID", func() {
			grpcAppName := "grpcurl-istio-csr-wrong-cluster-id"

			By("creating istiocsr.operator.openshift.io resource with custom clusterID")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{
					ClusterID: clusterName,
				},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{
					ClusterID: clusterName,
				},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)

			istioCSRStatus := waitForIstioCSRReady(ns)

			By("poll till the service account is available")
			err := pollTillServiceAccountAvailable(ctx, clientset, ns.Name, "cert-manager-istio-csr")
			Expect(err).Should(BeNil())

			By("generate csr request")
			csr := generateCSR()

			By("creating grpcurl job with wrong clusterID")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRGRPCurlJobConfig{
					CertificateSigningRequest: csr,
					IstioCSRStatus:            istioCSRStatus,
					ClusterID:                 "wrong-cluster-id", // doesn't match the IstioCSR resource
					JobName:                   grpcAppName,
				},
			), filepath.Join("testdata", "istio", "grpcurl_job_with_cluster_id.yaml"), ns.Name)
			DeferCleanup(func() {
				policy := metav1.DeletePropagationBackground
				clientset.BatchV1().Jobs(ns.Name).Delete(ctx, grpcAppName, metav1.DeleteOptions{PropagationPolicy: &policy})
			})

			By("waiting for the job to fail or timeout")
			// This job should fail because clusterID doesn't match
			err = pollTillJobFailed(ctx, clientset, ns.Name, grpcAppName)
			Expect(err).Should(BeNil())

			By("verifying job failed due to clusterID mismatch")
			pods, err := clientset.CoreV1().Pods(ns.Name).List(context.TODO(), metav1.ListOptions{
				LabelSelector: fmt.Sprintf("app=%s", grpcAppName),
			})
			Expect(err).Should(BeNil())

			// Check that the pod failed (no successful pod should exist)
			var succeededPodName string
			for _, pod := range pods.Items {
				if pod.Status.Phase == corev1.PodSucceeded {
					succeededPodName = pod.Name
				}
			}
			Expect(succeededPodName).Should(BeEmpty(), "Job should have failed due to wrong clusterID")
		})
	})

	Context("istioDataPlaneNamespaceSelector functionality [apigroup:operator.openshift.io]", func() {
		var testNamespaces []*corev1.Namespace

		disabledTestNamespace := func() *corev1.Namespace {
			for _, testNs := range testNamespaces {
				if testNs.Labels[testCAInjectionLabel] == "disabled" {
					return testNs
				}
			}
			return nil
		}

		BeforeEach(func() {
			By("creating test namespaces with different labels")
			namespacesToCreate := []*corev1.Namespace{
				{
					ObjectMeta: metav1.ObjectMeta{
						GenerateName: "ca-injection-enabled-",
						Labels: map[string]string{
							"cert-manager.io/test-ca-injection": "enabled", // matches the IstioCSR resource
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						GenerateName: "ca-injection-disabled-",
						Labels: map[string]string{
							"cert-manager.io/test-ca-injection": "disabled", // doesn't match the IstioCSR resource
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						GenerateName: "ca-injection-unlabeled-",
						// no labels
					},
				},
			}

			for _, namespaceToCreate := range namespacesToCreate {
				createdNs, err := clientset.CoreV1().Namespaces().Create(ctx, namespaceToCreate, metav1.CreateOptions{})
				Expect(err).Should(BeNil(), "creating test namespace %s", namespaceToCreate.GenerateName)
				testNamespaces = append(testNamespaces, createdNs)
			}

			DeferCleanup(func() {
				for _, testNs := range testNamespaces {
					err := clientset.CoreV1().Namespaces().Delete(ctx, testNs.Name, metav1.DeleteOptions{})
					Expect(err).Should(BeNil(), "deleting test namespace %s", testNs.Name)
				}
				testNamespaces = []*corev1.Namespace{}
			})
		})

		It("should only create istio-ca-root-cert ConfigMap in namespaces matching the selector", func() {
			By("creating istiocsr.operator.openshift.io resource with istioDataPlaneNamespaceSelector")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{
					IstioDataPlaneNamespaceSelector: "cert-manager.io/test-ca-injection=enabled",
				},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{
					IstioDataPlaneNamespaceSelector: "cert-manager.io/test-ca-injection=enabled",
				},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)

			By("waiting for IstioCSR to be ready and deployment to be created")
			istioCSRStatus := waitForIstioCSRReady(ns)
			log.Printf("IstioCSR status: %+v", istioCSRStatus)

			By("verifying namespace-scoped ConfigMap RBAC exists only in matching namespaces")
			for _, testNs := range testNamespaces {
				if testNs.Labels[testCAInjectionLabel] == "enabled" {
					Eventually(func() (bool, error) {
						return configMapRBACExists(ctx, clientset, testNs.Name)
					}, lowTimeout, fastPollInterval).Should(BeTrue(), "Role and RoleBinding should exist in selected namespace %s", testNs.Name)
					continue
				}
				Eventually(func() (bool, error) {
					return configMapRBACAbsent(ctx, clientset, testNs.Name)
				}, lowTimeout, fastPollInterval).Should(BeTrue(), "Role and RoleBinding should both be absent in namespace %s", testNs.Name)
			}

			By("verifying the ClusterRole keeps cluster-wide ConfigMap list/watch but not create")
			Expect(clusterRoleGrantsConfigMapVerb(ctx, clientset, istioCSRStatus.ClusterRole, "create")).To(BeFalse(),
				"ClusterRole %s should not grant cluster-wide ConfigMap create while the selector is set", istioCSRStatus.ClusterRole)
			Expect(clusterRoleGrantsConfigMapVerb(ctx, clientset, istioCSRStatus.ClusterRole, "watch")).To(BeTrue(),
				"ClusterRole %s should keep cluster-wide ConfigMap watch", istioCSRStatus.ClusterRole)

			By("verifying ConfigMap creation based on namespace selector")
			var matchingNs *corev1.Namespace
			for _, testNs := range testNamespaces {
				labelValue, hasLabel := testNs.Labels["cert-manager.io/test-ca-injection"]

				if hasLabel && labelValue == "enabled" {
					matchingNs = testNs
					err := pollTillConfigMapAvailable(ctx, clientset, testNs.Name, "istio-ca-root-cert")
					Expect(err).Should(BeNil(), "ConfigMap should exist in namespace %s (enabled)", testNs.Name)
				} else {
					var reason string
					if !hasLabel {
						reason = "unlabeled"
					} else {
						reason = fmt.Sprintf("with %s label", labelValue)
					}

					err := pollTillConfigMapRemains(ctx, clientset, testNs.Name, "istio-ca-root-cert", lowTimeout)
					Expect(err).Should(BeNil(), "ConfigMap should NOT exist in namespace %s (%s)", testNs.Name, reason)
				}
			}
			Expect(matchingNs).NotTo(BeNil(), "Should have found at least one namespace with enabled label")

			By("verifying the ConfigMap contains the correct CA certificate data")
			cm, err := clientset.CoreV1().ConfigMaps(matchingNs.Name).Get(ctx, "istio-ca-root-cert", metav1.GetOptions{})
			Expect(err).Should(BeNil(), "getting istio-ca-root-cert ConfigMap in namespace %s", matchingNs.Name)
			Expect(cm.Data).Should(HaveKey("root-cert.pem"), "istio-ca-root-cert ConfigMap in namespace %s", matchingNs.Name)
			Expect(cm.Data["root-cert.pem"]).ShouldNot(BeEmpty(), "root-cert.pem in namespace %s", matchingNs.Name)

			By("verifying ConfigMap exists in exactly 1 namespace (the one with matching label)")
			configMapCount := 0
			for _, testNs := range testNamespaces {
				_, err := clientset.CoreV1().ConfigMaps(testNs.Name).Get(ctx, "istio-ca-root-cert", metav1.GetOptions{})
				if err == nil {
					configMapCount++
				}
			}
			Expect(configMapCount).Should(Equal(1), "ConfigMap should exist in exactly 1 namespace (the one with enabled label)")
		})

		It("should create istio-ca-root-cert ConfigMap in all namespaces when istioDataPlaneNamespaceSelector is not set", func() {
			By("creating istiocsr.operator.openshift.io resource without istioDataPlaneNamespaceSelector")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(
				IstioCSRConfig{},
			), filepath.Join("testdata", "istio", "istio_csr_template.yaml"), ns.Name)

			By("waiting for IstioCSR to be ready and deployment to be created")
			istioCSRStatus := waitForIstioCSRReady(ns)
			log.Printf("IstioCSR status: %+v", istioCSRStatus)

			By("verifying the existing ClusterRole path grants ConfigMap create without namespace-scoped grants")
			Expect(clusterRoleGrantsConfigMapVerb(ctx, clientset, istioCSRStatus.ClusterRole, "create")).To(BeTrue(),
				"ClusterRole %s should grant ConfigMap create when no selector is set", istioCSRStatus.ClusterRole)
			for _, testNs := range testNamespaces {
				Expect(configMapRBACAbsent(ctx, clientset, testNs.Name)).To(BeTrue(), "Role and RoleBinding should both be absent in namespace %s", testNs.Name)
			}

			By("waiting for istio-ca-root-cert ConfigMap to be created in all test namespaces")
			for _, testNs := range testNamespaces {
				err := pollTillConfigMapAvailable(ctx, clientset, testNs.Name, "istio-ca-root-cert")
				Expect(err).Should(BeNil(), "ConfigMap should be created in namespace %s", testNs.Name)

				By(fmt.Sprintf("verifying ConfigMap content in namespace %s", testNs.Name))
				cm, err := clientset.CoreV1().ConfigMaps(testNs.Name).Get(ctx, "istio-ca-root-cert", metav1.GetOptions{})
				Expect(err).Should(BeNil(), "getting istio-ca-root-cert ConfigMap in namespace %s", testNs.Name)
				Expect(cm.Data).Should(HaveKey("root-cert.pem"), "istio-ca-root-cert ConfigMap in namespace %s", testNs.Name)
				Expect(cm.Data["root-cert.pem"]).ShouldNot(BeEmpty(), "root-cert.pem in namespace %s", testNs.Name)
			}

			By("verifying ConfigMap exists in all 3 test namespaces when no selector is used")
			configMapCount := 0
			for _, testNs := range testNamespaces {
				_, err := clientset.CoreV1().ConfigMaps(testNs.Name).Get(ctx, "istio-ca-root-cert", metav1.GetOptions{})
				if err == nil {
					configMapCount++
				}
			}
			Expect(configMapCount).Should(Equal(3), "ConfigMap should exist in all 3 test namespaces when no selector is configured")
		})

		It("should create namespace-scoped ConfigMap RBAC when a namespace gains the selector label", func() {
			selectorConfig := istioCSRConfigForNS(ns.Name, IstioCSRConfig{
				IstioDataPlaneNamespaceSelector: testCAInjectionLabel + "=enabled",
			})
			By("creating istiocsr.operator.openshift.io resource with istioDataPlaneNamespaceSelector")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(selectorConfig), istioCSROperandManifest, ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(selectorConfig), istioCSROperandManifest, ns.Name)
			expectIstioCSROperandReady(ctx, clientset, loader, ns.Name)

			relabeled := disabledTestNamespace()
			Expect(relabeled).NotTo(BeNil(), "expected a test namespace with the disabled selector label")
			DeferCleanup(func() {
				Expect(setNamespaceLabel(ctx, clientset, relabeled.Name, testCAInjectionLabel, "disabled")).To(Succeed(),
					"restoring label on namespace %s", relabeled.Name)
			})

			By("labeling a non-matching namespace so the selector matches it")
			Expect(setNamespaceLabel(ctx, clientset, relabeled.Name, testCAInjectionLabel, "enabled")).To(Succeed(), "labeling namespace %s", relabeled.Name)
			Eventually(func() (bool, error) {
				return configMapRBACExists(ctx, clientset, relabeled.Name)
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "Role and RoleBinding should be created in newly selected namespace %s", relabeled.Name)
			Expect(pollTillConfigMapAvailable(ctx, clientset, relabeled.Name, "istio-ca-root-cert")).To(Succeed(),
				"istio-ca-root-cert should appear in newly selected namespace %s", relabeled.Name)
		})

		It("should remove namespace-scoped ConfigMap RBAC when a namespace loses the selector label", func() {
			selectorConfig := istioCSRConfigForNS(ns.Name, IstioCSRConfig{
				IstioDataPlaneNamespaceSelector: testCAInjectionLabel + "=enabled",
			})
			By("creating istiocsr.operator.openshift.io resource with istioDataPlaneNamespaceSelector")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(selectorConfig), istioCSROperandManifest, ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(selectorConfig), istioCSROperandManifest, ns.Name)
			expectIstioCSROperandReady(ctx, clientset, loader, ns.Name)

			relabeled := disabledTestNamespace()
			Expect(relabeled).NotTo(BeNil(), "expected a test namespace with the disabled selector label")
			DeferCleanup(func() {
				Expect(setNamespaceLabel(ctx, clientset, relabeled.Name, testCAInjectionLabel, "disabled")).To(Succeed(),
					"restoring label on namespace %s", relabeled.Name)
			})

			By("labeling the namespace so grants and the ConfigMap exist first")
			Expect(setNamespaceLabel(ctx, clientset, relabeled.Name, testCAInjectionLabel, "enabled")).To(Succeed(), "labeling namespace %s", relabeled.Name)
			Eventually(func() (bool, error) {
				return configMapRBACExists(ctx, clientset, relabeled.Name)
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "Role and RoleBinding should exist in namespace %s before label removal", relabeled.Name)
			Expect(pollTillConfigMapAvailable(ctx, clientset, relabeled.Name, "istio-ca-root-cert")).To(Succeed(),
				"istio-ca-root-cert should exist in namespace %s before label removal", relabeled.Name)

			By("removing the label so the namespace is no longer selected")
			Expect(setNamespaceLabel(ctx, clientset, relabeled.Name, testCAInjectionLabel, "")).To(Succeed(), "unlabeling namespace %s", relabeled.Name)
			Eventually(func() (bool, error) {
				return configMapRBACAbsent(ctx, clientset, relabeled.Name)
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "Role and RoleBinding should both be removed from deselected namespace %s", relabeled.Name)
			_, err := clientset.CoreV1().ConfigMaps(relabeled.Name).Get(ctx, "istio-ca-root-cert", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred(), "istio-ca-root-cert should be retained in namespace %s after label removal", relabeled.Name)
		})

		It("should restore cluster-wide ConfigMap create when istioDataPlaneNamespaceSelector is removed", func() {
			selectorConfig := istioCSRConfigForNS(ns.Name, IstioCSRConfig{
				IstioDataPlaneNamespaceSelector: testCAInjectionLabel + "=enabled",
			})
			By("creating istiocsr.operator.openshift.io resource with istioDataPlaneNamespaceSelector")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(selectorConfig), istioCSROperandManifest, ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(selectorConfig), istioCSROperandManifest, ns.Name)
			istioCSRStatus := expectIstioCSROperandReady(ctx, clientset, loader, ns.Name)

			By("removing istioDataPlaneNamespaceSelector from the IstioCSR")
			Eventually(func() error {
				istioCSR, err := certmanageroperatorclient.OperatorV1alpha1().IstioCSRs(ns.Name).Get(ctx, "default", metav1.GetOptions{})
				if err != nil {
					return err
				}
				istioCSR.Spec.IstioCSRConfig.IstioDataPlaneNamespaceSelector = ""
				_, err = certmanageroperatorclient.OperatorV1alpha1().IstioCSRs(ns.Name).Update(ctx, istioCSR, metav1.UpdateOptions{})
				return err
			}, lowTimeout, fastPollInterval).Should(Succeed(), "clearing istioDataPlaneNamespaceSelector on IstioCSR %s/default", ns.Name)

			By("verifying the ClusterRole grants ConfigMap create again and namespace-scoped grants are removed")
			Eventually(func() (bool, error) {
				return clusterRoleGrantsConfigMapVerb(ctx, clientset, istioCSRStatus.ClusterRole, "create")
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "ClusterRole %s should grant ConfigMap create again", istioCSRStatus.ClusterRole)
			for _, testNs := range testNamespaces {
				Eventually(func() (bool, error) {
					return configMapRBACAbsent(ctx, clientset, testNs.Name)
				}, lowTimeout, fastPollInterval).Should(BeTrue(), "Role and RoleBinding should both be removed from namespace %s", testNs.Name)
				Expect(pollTillConfigMapAvailable(ctx, clientset, testNs.Name, "istio-ca-root-cert")).To(Succeed(),
					"istio-ca-root-cert should exist in namespace %s after selector removal", testNs.Name)
			}
		})

		It("should grant no namespace-scoped ConfigMap access when the selector matches no namespace", func() {
			noMatchConfig := istioCSRConfigForNS(ns.Name, IstioCSRConfig{
				IstioDataPlaneNamespaceSelector: testCAInjectionLabel + "=e2e-no-match",
			})
			By("creating istiocsr.operator.openshift.io resource with a selector that matches no namespace")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(noMatchConfig), istioCSROperandManifest, ns.Name)
			defer loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(noMatchConfig), istioCSROperandManifest, ns.Name)
			istioCSRStatus := expectIstioCSROperandReady(ctx, clientset, loader, ns.Name)

			Expect(clusterRoleGrantsConfigMapVerb(ctx, clientset, istioCSRStatus.ClusterRole, "create")).To(BeFalse(),
				"ClusterRole %s should not grant cluster-wide ConfigMap create while the selector is set", istioCSRStatus.ClusterRole)
			for _, testNs := range testNamespaces {
				Expect(configMapRBACAbsent(ctx, clientset, testNs.Name)).To(BeTrue(), "Role and RoleBinding should both be absent in namespace %s", testNs.Name)
				Expect(pollTillConfigMapRemains(ctx, clientset, testNs.Name, "istio-ca-root-cert", lowTimeout)).To(Succeed(),
					"istio-ca-root-cert should remain absent in namespace %s", testNs.Name)
			}
		})
	})

	Context("admission policies [apigroup:operator.openshift.io]", func() {
		BeforeEach(func() {
			skipUnlessAdmissionPolicyAPIServed(clientset)
			Eventually(func() (bool, error) {
				return istioCSRWritePolicyInstalled(ctx, clientset)
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "IstioCSR write policy and binding should be installed")
		})

		It("should deny IstioCSR create for a namespace-scoped user", func() {
			By("granting a synthetic user IstioCSR access in the test namespace only")
			Expect(grantNamespacedIstioCSRAccess(ctx, clientset, ns.Name, istioCSRNonAdminUser)).To(Succeed(),
				"granting namespaced IstioCSR access to %s", istioCSRNonAdminUser)

			By("verifying a dry-run create by the namespace-scoped user is denied by the policy")
			Eventually(func() error {
				return expectDeniedByPolicy(dryRunCreateIstioCSRAs(ctx, ns.Name, istioCSRNonAdminUser), testutils.IstioCSRWritePolicyName)
			}, lowTimeout, fastPollInterval).Should(Succeed(), "dry-run IstioCSR create by namespace-scoped user %s should be denied", istioCSRNonAdminUser)
		})

		It("should allow IstioCSR create for a cluster administrator", func() {
			By("verifying a dry-run create by the cluster administrator is allowed")
			obj, err := istioCSRObjectForNS(ns.Name, IstioCSRConfig{})
			Expect(err).NotTo(HaveOccurred(), "rendering IstioCSR manifest for namespace %s", ns.Name)
			_, err = certmanageroperatorclient.OperatorV1alpha1().IstioCSRs(ns.Name).Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			Expect(err).NotTo(HaveOccurred(), "dry-run create of IstioCSR by cluster administrator")
		})
	})

	Context("istio-csr ConfigMap create policy [apigroup:operator.openshift.io]", Ordered, func() {
		var operandUser string

		BeforeAll(func() {
			skipUnlessAdmissionPolicyAPIServed(clientset)
			By("creating istiocsr.operator.openshift.io resource")
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(istioCSRConfigForNS(ns.Name, IstioCSRConfig{})), istioCSROperandManifest, ns.Name)
			istioCSRStatus := expectIstioCSROperandReady(ctx, clientset, loader, ns.Name)
			operandUser = serviceAccountUsername(ns.Name, istioCSRStatus.ServiceAccount)
		})

		AfterAll(func() {
			loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(istioCSRConfigForNS(ns.Name, IstioCSRConfig{})), istioCSROperandManifest, ns.Name)
		})

		It("should deny ConfigMap create of a non-root-cert name by the operand service account", func() {
			By("verifying the ConfigMap create policy targets the operand service account of this IstioCSR")
			Eventually(func() (string, error) {
				policy, err := clientset.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, testutils.ConfigMapCreatePolicyName, metav1.GetOptions{})
				if err != nil {
					return "", err
				}
				if len(policy.Spec.MatchConditions) == 0 {
					return "", nil
				}
				return policy.Spec.MatchConditions[0].Expression, nil
			}, lowTimeout, fastPollInterval).Should(ContainSubstring(operandUser),
				"ConfigMap create policy should match operand service account %s", operandUser)

			By("verifying a dry-run create of another ConfigMap name by the operand service account is denied")
			Eventually(func() error {
				return expectDeniedByPolicy(
					dryRunCreateConfigMapAs(ctx, ns.Name, "e2e-not-the-root-cert", operandUser, serviceAccountGroups(ns.Name)...),
					testutils.ConfigMapCreatePolicyName)
			}, lowTimeout, fastPollInterval).Should(Succeed(),
				"dry-run create of e2e-not-the-root-cert by %s should be denied", operandUser)
		})

		It("should admit ConfigMap create of istio-ca-root-cert by the operand service account", func() {
			err := dryRunCreateConfigMapAs(ctx, ns.Name, "istio-ca-root-cert", operandUser, serviceAccountGroups(ns.Name)...)
			// The operand may already have created it; AlreadyExists is returned after admission.
			Expect(err == nil || apierrors.IsAlreadyExists(err)).To(BeTrue(),
				"dry-run create of istio-ca-root-cert by the operand service account should be admitted, got: %v", err)
		})
	})

	Context("IstioCSR admission policy opt-out [apigroup:operator.openshift.io]", Ordered, func() {
		const envName = testutils.DisableIstioCSRWritePolicyEnvVarName
		var originalEnv string
		var configMapPolicyPresent bool

		BeforeAll(func() {
			skipUnlessAdmissionPolicyAPIServed(clientset)
			installed, err := certManagerOperatorSubscriptionInstalled(ctx, loader)
			Expect(err).NotTo(HaveOccurred(), "checking whether the operator Subscription is installed")
			if !installed {
				Skip("operator is not installed through an OLM Subscription")
			}

			Eventually(func() (bool, error) {
				return istioCSRWritePolicyInstalled(ctx, clientset)
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "IstioCSR write policy and binding should be installed before opt-out")

			present, err := configMapCreatePolicyInstalled(ctx, clientset)
			Expect(err).NotTo(HaveOccurred(), "checking ConfigMap create policy and binding before opt-out")
			configMapPolicyPresent = present

			originalEnv, err = getSubscriptionEnvVar(ctx, loader, envName)
			Expect(err).NotTo(HaveOccurred(), "reading %s from the Subscription", envName)

			By("disabling the IstioCSR write policy on the Subscription")
			Expect(patchSubscriptionWithEnvVars(ctx, loader, map[string]string{envName: "true"})).To(Succeed(),
				"setting %s=true on the Subscription", envName)
			Expect(waitForDeploymentEnvVarAndRollout(ctx, operatorNamespace, operatorDeploymentName, envName, "true", highTimeout)).To(Succeed(),
				"waiting for operator deployment to pick up %s=true", envName)
			Expect(VerifyHealthyOperatorConditions(certmanageroperatorclient.OperatorV1alpha1())).To(Succeed(),
				"operator conditions should stay healthy after write-policy opt-out")
		})

		AfterAll(func() {
			By("restoring the original opt-out value on the Subscription")
			Expect(patchSubscriptionWithEnvVars(ctx, loader, map[string]string{envName: originalEnv})).To(Succeed(),
				"restoring %s on the Subscription", envName)
			if originalEnv == "" {
				Expect(waitForDeploymentEnvVarRemovedAndRollout(ctx, operatorNamespace, operatorDeploymentName, envName, highTimeout)).To(Succeed(),
					"waiting for %s to be removed from the operator deployment", envName)
			} else {
				Expect(waitForDeploymentEnvVarAndRollout(ctx, operatorNamespace, operatorDeploymentName, envName, originalEnv, highTimeout)).To(Succeed(),
					"waiting for operator deployment to restore %s=%s", envName, originalEnv)
			}
			Expect(VerifyHealthyOperatorConditions(certmanageroperatorclient.OperatorV1alpha1())).To(Succeed(),
				"operator conditions should stay healthy after restoring write-policy opt-out")
		})

		It("should remove the IstioCSR write policy and binding while disabled", func() {
			Eventually(func() (bool, error) {
				return istioCSRWritePolicyAbsent(ctx, clientset)
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "IstioCSR write policy and binding should both be removed while disabled")
		})

		It("should leave the ConfigMap create policy and binding in place while the write policy is disabled", func() {
			if !configMapPolicyPresent {
				Skip("ConfigMap create policy was not present before the write-policy opt-out")
			}
			Eventually(func() (bool, error) {
				return configMapCreatePolicyInstalled(ctx, clientset)
			}, lowTimeout, fastPollInterval).Should(BeTrue(),
				"ConfigMap create policy and binding should remain while the IstioCSR write policy is disabled")
		})

		It("should restore the IstioCSR write policy when the opt-out is cleared", func() {
			By("enabling the IstioCSR write policy again")
			Expect(patchSubscriptionWithEnvVars(ctx, loader, map[string]string{envName: ""})).To(Succeed(),
				"clearing %s on the Subscription", envName)
			Expect(waitForDeploymentEnvVarRemovedAndRollout(ctx, operatorNamespace, operatorDeploymentName, envName, highTimeout)).To(Succeed(),
				"waiting for %s to be removed from the operator deployment", envName)
			Expect(VerifyHealthyOperatorConditions(certmanageroperatorclient.OperatorV1alpha1())).To(Succeed(),
				"operator conditions should stay healthy after clearing write-policy opt-out")
			Eventually(func() (bool, error) {
				return istioCSRWritePolicyInstalled(ctx, clientset)
			}, lowTimeout, fastPollInterval).Should(BeTrue(), "IstioCSR write policy and binding should be restored after opt-out is cleared")
		})
	})

	Context("with CA Certificate ConfigMap", func() {

		const (
			configMapRefName = "test-ca-certificate"
			configMapRefKey  = "ca-cert.pem"
		)

		type istioCSRTemplateData struct {
			CustomNamespace string
			ConfigMapName   string
			ConfigMapKey    string
		}

		// Helper functions for CA ConfigMap verification
		verifyConfigMapHasWatchLabel := func(namespace, configMapName string) {
			By(fmt.Sprintf("Verifying watch label on ConfigMap %s in namespace %s", configMapName, namespace))
			Eventually(func() bool {
				configMap, err := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, configMapName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				_, hasWatchLabel := configMap.Labels[testutils.IstiocsrResourceWatchLabelName]
				return hasWatchLabel
			}, "1m", "5s").Should(BeTrue(), fmt.Sprintf("ConfigMap %s should have watch label", configMapName))
		}

		verifyConfigMapCopied := func(sourceNamespace, sourceConfigMapName, sourceKey, destNamespace string) {
			By(fmt.Sprintf("Verifying ConfigMap %s from namespace %s is copied to namespace %s", sourceConfigMapName, sourceNamespace, destNamespace))
			Eventually(func() bool {
				// Get the source ConfigMap data
				sourceConfigMap, err := clientset.CoreV1().ConfigMaps(sourceNamespace).Get(ctx, sourceConfigMapName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				sourceCertData := sourceConfigMap.Data[sourceKey]

				// Check if the copied ConfigMap exists and has the same data
				copiedConfigMap, err := clientset.CoreV1().ConfigMaps(destNamespace).Get(ctx, testutils.IstiocsrCAConfigMapName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				copiedCertData := copiedConfigMap.Data[testutils.IstiocsrCAKeyName]

				return sourceCertData != "" && copiedCertData != "" && copiedCertData == sourceCertData
			}, "2m", "5s").Should(BeTrue(), "CA certificate should be copied with identical content")
		}

		verifyConfigMapMountedInPod := func(namespace string) {
			By("Verifying ConfigMap is mounted correctly in the pod")
			Eventually(func() error {
				pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
					LabelSelector: "app.kubernetes.io/name=cert-manager-istio-csr",
				})
				if err != nil {
					return err
				}
				if len(pods.Items) == 0 {
					return fmt.Errorf("no istio-csr pods found")
				}

				// Get the first running pod
				var runningPod *corev1.Pod
				for i := range pods.Items {
					if pods.Items[i].Status.Phase == corev1.PodRunning {
						runningPod = &pods.Items[i]
						break
					}
				}
				if runningPod == nil {
					return fmt.Errorf("no running istio-csr pod found")
				}

				// Verify volume is configured
				volumeFound := false
				for _, vol := range runningPod.Spec.Volumes {
					if vol.Name == "root-ca" {
						if vol.ConfigMap == nil {
							return fmt.Errorf("volume root-ca is not a ConfigMap volume")
						}
						if vol.ConfigMap.Name != testutils.IstiocsrCAConfigMapName {
							return fmt.Errorf("volume root-ca references wrong ConfigMap: got %s, want %s",
								vol.ConfigMap.Name, testutils.IstiocsrCAConfigMapName)
						}
						volumeFound = true
						break
					}
				}
				if !volumeFound {
					return fmt.Errorf("volume root-ca not found in pod spec")
				}

				// Verify volume mount in container
				for _, container := range runningPod.Spec.Containers {
					if container.Name == "cert-manager-istio-csr" {
						volumeMountFound := false
						for _, vm := range container.VolumeMounts {
							if vm.Name == "root-ca" {
								if vm.MountPath != "/var/run/configmaps/istio-csr" {
									return fmt.Errorf("volume mount root-ca has wrong path: got %s, want /var/run/configmaps/istio-csr",
										vm.MountPath)
								}
								if !vm.ReadOnly {
									return fmt.Errorf("volume mount root-ca should be read-only")
								}
								volumeMountFound = true
								break
							}
						}
						if !volumeMountFound {
							return fmt.Errorf("volume mount root-ca not found in container cert-manager-istio-csr")
						}
						return nil
					}
				}
				return fmt.Errorf("container cert-manager-istio-csr not found in pod")
			}, "2m", "10s").Should(Succeed(), "ConfigMap should be correctly mounted in the pod")
		}

		It("should successfully use CA certificate from ConfigMap in same namespace", func() {
			By("Creating a CA certificate ConfigMap")
			caCertConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapRefName,
					Namespace: ns.Name, // same namespace as IstioCSR
				},
				Data: map[string]string{
					configMapRefKey: testutils.GenerateCertificate("Test CA E2E", []string{"cert-manager-operator"}, func(cert *x509.Certificate) {
						cert.IsCA = true
						cert.KeyUsage |= x509.KeyUsageCertSign
					}),
				},
			}
			_, err := clientset.CoreV1().ConfigMaps(caCertConfigMap.Namespace).Create(ctx, caCertConfigMap, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			By("Creating IstioCSR resource")
			templateData := istioCSRTemplateData{
				CustomNamespace: "", // Empty string for same namespace
				ConfigMapName:   configMapRefName,
				ConfigMapKey:    configMapRefKey,
			}
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			DeferCleanup(func() {
				loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			})

			By("waiting for IstioCSR to be ready and deployment to be created")
			istioCSRStatus := waitForIstioCSRReady(ns)
			log.Printf("IstioCSR status: %+v", istioCSRStatus)

			// Verify that the source ConfigMap data is copied to the operator-managed ConfigMap
			verifyConfigMapCopied(caCertConfigMap.Namespace, caCertConfigMap.Name, configMapRefKey, ns.Name)
			// Verify that the source ConfigMap has a watch label to trigger reconciliation on changes
			verifyConfigMapHasWatchLabel(caCertConfigMap.Namespace, caCertConfigMap.Name)
			// Verify that the certificate is correctly mounted in the istio-csr pod
			verifyConfigMapMountedInPod(ns.Name)
		})

		It("should fail when CA certificate is not actually a CA certificate", func() {
			By("Creating a ConfigMap with a non-CA certificate")
			nonCACertConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapRefName,
					Namespace: ns.Name, // same namespace as IstioCSR
				},
				Data: map[string]string{
					configMapRefKey: testutils.GenerateCertificate("Test Non-CA E2E", []string{"cert-manager-operator"}, func(cert *x509.Certificate) {
						cert.IsCA = false
					}),
				},
			}
			_, err := clientset.CoreV1().ConfigMaps(nonCACertConfigMap.Namespace).Create(ctx, nonCACertConfigMap, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			By("Creating IstioCSR resource")
			templateData := istioCSRTemplateData{
				CustomNamespace: "", // Empty string for same namespace
				ConfigMapName:   configMapRefName,
				ConfigMapKey:    configMapRefKey,
			}
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			DeferCleanup(func() {
				loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			})

			By("Verifying that IstioCSR deployment fails due to non-CA certificate")
			// The deployment should fail and not become ready due to certificate validation
			Consistently(func() error {
				_, err := pollTillIstioCSRAvailable(ctx, loader, ns.Name, "default")
				return err
			}, "30s", "5s").Should(HaveOccurred(), "IstioCSR should fail to become ready due to non-CA certificate")
		})

		It("should successfully use CA certificate from ConfigMap in custom namespace", func() {
			By("Creating a custom namespace for the source ConfigMap")
			customNamespace, err := loader.CreateTestingNS("custom-ca-ns", false)
			Expect(err).ShouldNot(HaveOccurred())
			DeferCleanup(func() {
				loader.DeleteTestingNS(customNamespace.Name, func() bool { return false })
			})

			By("Creating a CA certificate ConfigMap in the custom namespace")
			caCertConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapRefName,
					Namespace: customNamespace.Name,
				},
				Data: map[string]string{
					configMapRefKey: testutils.GenerateCertificate("Custom Namespace CA E2E", []string{"cert-manager-operator"}, func(cert *x509.Certificate) {
						cert.IsCA = true
						cert.KeyUsage |= x509.KeyUsageCertSign
					}),
				},
			}
			_, err = clientset.CoreV1().ConfigMaps(caCertConfigMap.Namespace).Create(ctx, caCertConfigMap, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			By("Creating IstioCSR resource with custom namespace reference")
			templateData := istioCSRTemplateData{
				CustomNamespace: customNamespace.Name,
				ConfigMapName:   configMapRefName,
				ConfigMapKey:    configMapRefKey,
			}
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			DeferCleanup(func() {
				loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			})

			By("waiting for IstioCSR to be ready and deployment to be created")
			istioCSRStatus := waitForIstioCSRReady(ns)
			log.Printf("IstioCSR status: %+v", istioCSRStatus)

			// Verify that the source ConfigMap data is copied from custom namespace to the operator-managed ConfigMap
			verifyConfigMapCopied(customNamespace.Name, caCertConfigMap.Name, configMapRefKey, ns.Name)
			// Verify that the source ConfigMap in custom namespace has a watch label to trigger reconciliation on changes
			verifyConfigMapHasWatchLabel(customNamespace.Name, caCertConfigMap.Name)
			// Verify that the certificate from custom namespace is correctly mounted in the istio-csr pod
			verifyConfigMapMountedInPod(ns.Name)
		})

		It("should reconcile copied ConfigMap when manually modified", func() {
			By("Creating initial CA certificate ConfigMap")
			initialCert := testutils.GenerateCertificate("Initial CA E2E", []string{"cert-manager-operator"}, func(cert *x509.Certificate) {
				cert.IsCA = true
				cert.KeyUsage |= x509.KeyUsageCertSign
			})

			caCertConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapRefName,
					Namespace: ns.Name,
				},
				Data: map[string]string{
					configMapRefKey: initialCert,
				},
			}
			_, err := clientset.CoreV1().ConfigMaps(caCertConfigMap.Namespace).Create(ctx, caCertConfigMap, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			By("Creating IstioCSR resource")
			templateData := istioCSRTemplateData{
				CustomNamespace: "",
				ConfigMapName:   configMapRefName,
				ConfigMapKey:    configMapRefKey,
			}
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			DeferCleanup(func() {
				loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			})

			By("Waiting for IstioCSR to be ready")
			_ = waitForIstioCSRReady(ns)

			By("Verifying initial ConfigMap is copied")
			Eventually(func() bool {
				copiedConfigMap, err := clientset.CoreV1().ConfigMaps(ns.Name).Get(ctx, testutils.IstiocsrCAConfigMapName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				return copiedConfigMap.Data[testutils.IstiocsrCAKeyName] == initialCert
			}, "2m", "5s").Should(BeTrue(), "Initial CA certificate should be copied")

			By("Manually modifying the copied ConfigMap")
			tamperedCert := "-----BEGIN CERTIFICATE-----\nTAMPERED DATA\n-----END CERTIFICATE-----"
			copiedConfigMap, err := clientset.CoreV1().ConfigMaps(ns.Name).Get(ctx, testutils.IstiocsrCAConfigMapName, metav1.GetOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			copiedConfigMap.Data[testutils.IstiocsrCAKeyName] = tamperedCert
			_, err = clientset.CoreV1().ConfigMaps(ns.Name).Update(ctx, copiedConfigMap, metav1.UpdateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			By("Verifying operator automatically reconciles the copied ConfigMap back to the desired state")
			Eventually(func() bool {
				reconciledConfigMap, err := clientset.CoreV1().ConfigMaps(ns.Name).Get(ctx, testutils.IstiocsrCAConfigMapName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				// Should be reconciled back to match the source ConfigMap, not the tampered data
				return reconciledConfigMap.Data[testutils.IstiocsrCAKeyName] == initialCert
			}, "2m", "5s").Should(BeTrue(), "Copied ConfigMap should be reconciled back to match source ConfigMap")

			By("Verifying the ConfigMap volume mount is still correctly configured")
			verifyConfigMapMountedInPod(ns.Name)
		})

		It("should update mounted CA certificate when source ConfigMap is modified", func() {
			By("Creating initial CA certificate ConfigMap")
			initialCert := testutils.GenerateCertificate("Initial CA E2E", []string{"cert-manager-operator"}, func(cert *x509.Certificate) {
				cert.IsCA = true
				cert.KeyUsage |= x509.KeyUsageCertSign
			})

			caCertConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapRefName,
					Namespace: ns.Name,
				},
				Data: map[string]string{
					configMapRefKey: initialCert,
				},
			}
			_, err := clientset.CoreV1().ConfigMaps(caCertConfigMap.Namespace).Create(ctx, caCertConfigMap, metav1.CreateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			By("Creating IstioCSR resource")
			templateData := istioCSRTemplateData{
				CustomNamespace: "",
				ConfigMapName:   configMapRefName,
				ConfigMapKey:    configMapRefKey,
			}
			loader.CreateFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			DeferCleanup(func() {
				loader.DeleteFromFile(AssetFunc(testassets.ReadFile).WithTemplateValues(templateData), filepath.Join("testdata", "istio", "istiocsr_with_ca_certificate_template.yaml"), ns.Name)
			})

			By("Waiting for IstioCSR to be ready")
			_ = waitForIstioCSRReady(ns)

			By("Verifying initial ConfigMap is copied and mounted")
			Eventually(func() bool {
				copiedConfigMap, err := clientset.CoreV1().ConfigMaps(ns.Name).Get(ctx, testutils.IstiocsrCAConfigMapName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				return copiedConfigMap.Data[testutils.IstiocsrCAKeyName] == initialCert
			}, "2m", "5s").Should(BeTrue(), "Initial CA certificate should be copied")

			// Verify that the ConfigMap volume mount is correctly configured
			verifyConfigMapMountedInPod(ns.Name)

			By("Updating the source ConfigMap with new CA certificate")
			updatedCert := testutils.GenerateCertificate("Updated CA E2E", []string{"cert-manager-operator-updated"}, func(cert *x509.Certificate) {
				cert.IsCA = true
				cert.KeyUsage |= x509.KeyUsageCertSign
			})

			sourceConfigMap, err := clientset.CoreV1().ConfigMaps(ns.Name).Get(ctx, configMapRefName, metav1.GetOptions{})
			Expect(err).ShouldNot(HaveOccurred())
			sourceConfigMap.Data[configMapRefKey] = updatedCert
			_, err = clientset.CoreV1().ConfigMaps(ns.Name).Update(ctx, sourceConfigMap, metav1.UpdateOptions{})
			Expect(err).ShouldNot(HaveOccurred())

			By("Verifying copied ConfigMap is updated with new certificate")
			Eventually(func() bool {
				copiedConfigMap, err := clientset.CoreV1().ConfigMaps(ns.Name).Get(ctx, testutils.IstiocsrCAConfigMapName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				return copiedConfigMap.Data[testutils.IstiocsrCAKeyName] == updatedCert
			}, "2m", "5s").Should(BeTrue(), "Updated CA certificate should be copied")

			// Verify that the ConfigMap volume mount is still correctly configured
			verifyConfigMapMountedInPod(ns.Name)
		})
	})
})
