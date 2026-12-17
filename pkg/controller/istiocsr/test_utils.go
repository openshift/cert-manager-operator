package istiocsr

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"maps"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/go-logr/logr/testr"

	cmacme "github.com/cert-manager/cert-manager/pkg/apis/acme/v1"
	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	certmanagermetav1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/operator/assets"
	"github.com/openshift/cert-manager-operator/pkg/testutil"
)

const (
	testResourcesName     = "istiocsr-test-resource"
	testIstioCSRNamespace = "istiocsr-test-ns"
	testIstiodNamespace   = "istio-test-ns"
	image                 = "registry.redhat.io/cert-manager/cert-manager-istio-csr-rhel9:latest"
)

var (
	errTestClient = fmt.Errorf("test client error")
)

type CertificateTweak func(*x509.Certificate)

// readerFunc adapts a function to objectReader for tests.
type readerFunc func(ctx context.Context, key client.ObjectKey, obj client.Object) error

// Get implements objectReader.
func (f readerFunc) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return f(ctx, key, obj)
}

func testReconciler(t *testing.T) *Reconciler {
	r := &Reconciler{
		ctx:           context.Background(),
		eventRecorder: record.NewFakeRecorder(100),
		log:           testr.New(t),
		scheme:        testutil.Scheme,
	}
	// By default the direct reader sees what the fake client's Exists reports, so the cache and
	// the API server agree. Tests that model a cache miss replace apiReader.
	r.apiReader = readerFunc(func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
		exists, err := r.Exists(ctx, key, obj)
		if err != nil {
			return err
		}
		if !exists {
			return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
		}
		return nil
	})
	return r
}

func testIstioCSR() *v1alpha1.IstioCSR {
	return &v1alpha1.IstioCSR{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testResourcesName,
			Namespace: testIstioCSRNamespace,
		},
		Spec: v1alpha1.IstioCSRSpec{
			IstioCSRConfig: v1alpha1.IstioCSRConfig{
				CertManager: v1alpha1.CertManagerConfig{
					IssuerRef: certmanagermetav1.IssuerReference{
						Name:  testResourcesName,
						Kind:  issuerKind,
						Group: issuerGroup,
					},
				},
				IstiodTLSConfig: v1alpha1.IstiodTLSConfig{
					CertificateDuration:    &metav1.Duration{Duration: time.Hour},
					CertificateRenewBefore: &metav1.Duration{Duration: time.Minute * 30},
					MaxCertificateDuration: &metav1.Duration{Duration: time.Hour},
					PrivateKeySize:         DefaultRSAPrivateKeySize,
					PrivateKeyAlgorithm:    string(DefaultPrivateKeyAlgorithm),
					TrustDomain:            "cluster.local",
				},
				Istio: v1alpha1.IstioConfig{
					Namespace: testIstiodNamespace,
					Revisions: []string{"default"},
				},
				LogLevel:  1,
				LogFormat: "text",
			},
			ControllerConfig: &v1alpha1.ControllerConfig{
				Labels: map[string]string{
					"user-label1": "test",
					"user-label2": "test",
				},
			},
		},
	}
}

func testIssuer() *certmanagerv1.Issuer {
	return &certmanagerv1.Issuer{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testResourcesName,
			Namespace: testIstiodNamespace,
		},
		Spec: certmanagerv1.IssuerSpec{
			IssuerConfig: certmanagerv1.IssuerConfig{
				CA: &certmanagerv1.CAIssuer{
					SecretName: testResourcesName,
				},
			},
		},
	}
}

func testClusterIssuer() *certmanagerv1.ClusterIssuer {
	return &certmanagerv1.ClusterIssuer{
		ObjectMeta: metav1.ObjectMeta{
			Name: testResourcesName,
		},
		Spec: certmanagerv1.IssuerSpec{
			IssuerConfig: certmanagerv1.IssuerConfig{
				CA: &certmanagerv1.CAIssuer{
					SecretName: testResourcesName,
				},
			},
		},
	}
}

func testACMEIssuer() *certmanagerv1.ClusterIssuer {
	return &certmanagerv1.ClusterIssuer{
		ObjectMeta: metav1.ObjectMeta{
			Name: testResourcesName,
		},
		Spec: certmanagerv1.IssuerSpec{
			IssuerConfig: certmanagerv1.IssuerConfig{
				ACME: &cmacme.ACMEIssuer{
					Email: "test@example.com",
				},
			},
		},
	}
}

func testCertificate() *certmanagerv1.Certificate {
	cert := common.DecodeObjBytes[*certmanagerv1.Certificate](codecs, certmanagerv1.SchemeGroupVersion, assets.MustAsset(certificateAssetName))
	cert.SetNamespace(testIstiodNamespace)
	labels := make(map[string]string)
	maps.Copy(labels, controllerDefaultResourceLabels)
	labels[istiocsrNamespaceMappingLabelName] = testIstioCSRNamespace
	cert.SetLabels(labels)
	cert.Spec.CommonName = fmt.Sprintf("istiod.%s.svc", testIstiodNamespace)
	cert.Spec.DNSNames = []string{fmt.Sprintf("istiod.%s.svc", testIstiodNamespace)}
	cert.Spec.URIs = []string{
		fmt.Sprintf(istiodCertificateSpiffeURIFmt, "cluster.local", testIstiodNamespace),
	}
	cert.Spec.IssuerRef.Name = testResourcesName
	return cert
}

func testClusterRole() *rbacv1.ClusterRole {
	role := common.DecodeObjBytes[*rbacv1.ClusterRole](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(clusterRoleAssetName))
	role.SetName("cert-manager-istio-csr-sdghj")
	role.SetLabels(controllerDefaultResourceLabels)
	return role
}

func testClusterRoleBinding() *rbacv1.ClusterRoleBinding {
	roleBinding := common.DecodeObjBytes[*rbacv1.ClusterRoleBinding](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(clusterRoleBindingAssetName))
	roleBinding.SetName("cert-manager-istio-csr-dfkhk")
	roleBinding.SetGenerateName("cert-manager-istio-csr-")
	roleBinding.SetLabels(controllerDefaultResourceLabels)
	return roleBinding
}

func testClusterRoleBindingExtra() *rbacv1.ClusterRoleBinding {
	roleBinding := common.DecodeObjBytes[*rbacv1.ClusterRoleBinding](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(clusterRoleBindingAssetName))
	roleBinding.SetName("cert-manager-istio-csr-dfmfj")
	roleBinding.SetGenerateName("cert-manager-istio-csr-")
	roleBinding.SetLabels(controllerDefaultResourceLabels)
	return roleBinding
}

func testDeployment() *appsv1.Deployment {
	deployment := common.DecodeObjBytes[*appsv1.Deployment](codecs, appsv1.SchemeGroupVersion, assets.MustAsset(deploymentAssetName))
	deployment.SetNamespace(testIstioCSRNamespace)
	deployment.SetLabels(controllerDefaultResourceLabels)
	deployment.Spec.Template.Labels = controllerDefaultResourceLabels
	deployment.Spec.Template.Spec.Containers[0].Image = image
	return deployment
}

func testRole() *rbacv1.Role {
	role := common.DecodeObjBytes[*rbacv1.Role](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleAssetName))
	role.SetNamespace(testIstiodNamespace)
	role.SetLabels(controllerDefaultResourceLabels)
	return role
}

func testRoleBinding() *rbacv1.RoleBinding {
	roleBinding := common.DecodeObjBytes[*rbacv1.RoleBinding](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleBindingAssetName))
	roleBinding.SetNamespace(testIstiodNamespace)
	roleBinding.SetLabels(controllerDefaultResourceLabels)
	return roleBinding
}

func testRoleLeases() *rbacv1.Role {
	role := common.DecodeObjBytes[*rbacv1.Role](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleLeasesAssetName))
	role.SetNamespace(testIstiodNamespace)
	role.SetLabels(controllerDefaultResourceLabels)
	return role
}

func testRoleBindingLeases() *rbacv1.RoleBinding {
	roleBinding := common.DecodeObjBytes[*rbacv1.RoleBinding](codecs, rbacv1.SchemeGroupVersion, assets.MustAsset(roleBindingLeasesAssetName))
	roleBinding.SetNamespace(testIstiodNamespace)
	roleBinding.SetLabels(controllerDefaultResourceLabels)
	return roleBinding
}

func testService() *corev1.Service {
	service := common.DecodeObjBytes[*corev1.Service](codecs, corev1.SchemeGroupVersion, assets.MustAsset(serviceAssetName))
	service.SetNamespace(testIstioCSRNamespace)
	service.SetLabels(controllerDefaultResourceLabels)
	return service
}

func testServiceAccount() *corev1.ServiceAccount {
	serviceAccount := common.DecodeObjBytes[*corev1.ServiceAccount](codecs, corev1.SchemeGroupVersion, assets.MustAsset(serviceAccountAssetName))
	serviceAccount.SetNamespace(testIstioCSRNamespace)
	serviceAccount.SetLabels(controllerDefaultResourceLabels)
	return serviceAccount
}

func testConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testResourcesName,
			Namespace: testIstioCSRNamespace,
		},
		Data: map[string]string{
			IstiocsrCAKeyName: "testCAData",
		},
	}
}

func testSecret() *corev1.Secret {
	caPEM := GenerateCertificate("Test CA", []string{"cert-manager-operator"},
		func(cert *x509.Certificate) {
			cert.IsCA = true
			cert.KeyUsage |= x509.KeyUsageCertSign
		},
	)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testResourcesName,
			Namespace: testIstiodNamespace,
		},
		Data: map[string][]byte{
			IstiocsrCAKeyName: []byte(caPEM),
		},
	}
}

// testCACertificateConfigMap creates a ConfigMap with a CA certificate.
func testCACertificateConfigMap() *corev1.ConfigMap {
	caPEM := GenerateCertificate("Test CA", []string{"cert-manager-operator"},
		func(cert *x509.Certificate) {
			cert.IsCA = true
			cert.KeyUsage |= x509.KeyUsageCertSign
		},
	)
	return createCertificateConfigMap("ca-cert-test", testIstioCSRNamespace, caPEM)
}

// testNonCACertificateConfigMap creates a ConfigMap with a non-CA certificate.
func testNonCACertificateConfigMap() *corev1.ConfigMap {
	certPEM := GenerateCertificate("Test non-CA", []string{"cert-manager-operator"},
		func(cert *x509.Certificate) {
			cert.IsCA = false
		},
	)
	return createCertificateConfigMap("non-ca-cert-test", testIstioCSRNamespace, certPEM)
}

// testCertificateWithoutCertSignConfigMap creates a ConfigMap with a CA certificate missing CertSign.
func testCertificateWithoutCertSignConfigMap() *corev1.ConfigMap {
	certPEM := GenerateCertificate("Test CA without CertSign", []string{"cert-manager-operator"},
		func(cert *x509.Certificate) {
			cert.IsCA = true
		},
	)
	return createCertificateConfigMap("ca-without-certsign-test", testIstioCSRNamespace, certPEM)
}

// GenerateCertificate creates a certificate with specified tweaks.
func GenerateCertificate(commonName string, organization []string, tweak CertificateTweak) string {
	// Generate RSA private key
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(fmt.Sprintf("Failed to generate private key: %v", err))
	}

	template := &x509.Certificate{
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: organization,
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	// Apply tweaks to modify the template
	tweak(template)

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		panic(fmt.Sprintf("Failed to create certificate: %v", err))
	}

	// Encode certificate to PEM format
	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: certDER,
	})

	return string(certPEM)
}

func createCertificateConfigMap(name string, namespace string, pemData string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string]string{
			"ca-cert.pem": pemData,
		},
	}
}
