package operator

import (
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/client-go/discovery"

	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr"
	"github.com/openshift/cert-manager-operator/pkg/operator/operatorclient"
)

const (
	// defaultOperatorServiceAccountName is the service account the operator Deployment runs as
	// in the bundle. It is used when the downward API value is not set.
	defaultOperatorServiceAccountName = "cert-manager-operator-controller-manager"

	// operatorNamespaceEnvVarName is set from the downward API to the namespace the operator
	// runs in. OLM can install the operator in a namespace other than the default one.
	operatorNamespaceEnvVarName = "OPERATOR_NAMESPACE"

	// operatorServiceAccountEnvVarName is set from the downward API to the service account the
	// operator runs as.
	operatorServiceAccountEnvVarName = "OPERATOR_SERVICE_ACCOUNT_NAME"
)

// admissionPolicyGVRs are the resources that must both be served before the IstioCSR
// admission policies are installed.
var admissionPolicyGVRs = []schema.GroupVersionResource{
	admissionregistrationv1.SchemeGroupVersion.WithResource("validatingadmissionpolicies"),
	admissionregistrationv1.SchemeGroupVersion.WithResource("validatingadmissionpolicybindings"),
}

// resolveIstioCSRAdmissionPolicyConfig discovers whether the ValidatingAdmissionPolicy API is
// served and reads the admission policy settings from the operator environment. A discovery
// error other than NotFound is returned, so the operator restarts and retries instead of
// running without the policies.
func resolveIstioCSRAdmissionPolicyConfig(discoveryClient discovery.DiscoveryInterface, lookupEnv func(string) (string, bool)) (istiocsr.AdmissionPolicyConfig, error) {
	config := istiocsr.AdmissionPolicyConfig{
		APIAvailable: true,
		OperatorUsername: serviceaccount.MakeUsername(
			envOrDefault(lookupEnv, operatorNamespaceEnvVarName, operatorclient.OperatorNamespace),
			envOrDefault(lookupEnv, operatorServiceAccountEnvVarName, defaultOperatorServiceAccountName)),
	}

	for _, gvr := range admissionPolicyGVRs {
		served, err := admissionResourceServed(discoveryClient, gvr)
		if err != nil {
			return istiocsr.AdmissionPolicyConfig{}, fmt.Errorf("discovering %s: %w", gvr.Resource, err)
		}
		if !served {
			config.APIAvailable = false
		}
	}
	if !config.APIAvailable {
		setupLog.Info("ValidatingAdmissionPolicy API is not served, IstioCSR admission policies will not be installed",
			"groupVersion", admissionregistrationv1.SchemeGroupVersion.String())
	}

	disabled, err := istiocsr.WritePolicyDisabledFromEnv(lookupEnv)
	if err != nil {
		setupLog.Error(err, "ignoring invalid environment variable value, the IstioCSR create/update admission policy stays enabled")
	}
	config.WritePolicyDisabled = disabled
	if disabled {
		setupLog.Info("IstioCSR create/update admission policy is disabled by environment variable",
			"envVar", istiocsr.DisableIstioCSRWritePolicyEnvVarName)
	}

	cmDisabled, err := istiocsr.ConfigMapCreatePolicyDisabledFromEnv(lookupEnv)
	if err != nil {
		setupLog.Error(err, "ignoring invalid environment variable value, the ConfigMap create admission policy stays enabled")
	}
	config.ConfigMapCreatePolicyDisabled = cmDisabled
	if cmDisabled {
		setupLog.Info("IstioCSR ConfigMap create admission policy is disabled by environment variable",
			"envVar", istiocsr.DisableIstioCSRConfigMapCreatePolicyEnvVarName)
	}

	nsDisabled, err := istiocsr.NamespacedRBACDisabledFromEnv(lookupEnv)
	if err != nil {
		setupLog.Error(err, "ignoring invalid environment variable value, namespace-scoped ConfigMap RBAC stays enabled")
	}
	config.NamespacedRBACDisabled = nsDisabled
	if nsDisabled {
		setupLog.Info("IstioCSR namespace-scoped ConfigMap RBAC is disabled by environment variable",
			"envVar", istiocsr.DisableIstioCSRNamespacedRBACEnvVarName)
	}

	config.AllowedNamespaces = istiocsr.AllowedNamespacesFromEnv(lookupEnv)
	if len(config.AllowedNamespaces) == 0 {
		setupLog.Info("IstioCSR allowed namespaces is empty; new IstioCSR resources will not be processed until namespaces are configured",
			"envVar", istiocsr.IstioCSRAllowedNamespacesEnvVarName)
	} else {
		setupLog.Info("IstioCSR initial create restricted to allowed namespaces",
			"envVar", istiocsr.IstioCSRAllowedNamespacesEnvVarName,
			"allowedNamespaces", config.AllowedNamespaces)
	}
	return config, nil
}

// admissionResourceServed reports whether gvr is served. A NotFound response from discovery
// means the group version is not served. Any other discovery error is returned.
func admissionResourceServed(discoveryClient discovery.DiscoveryInterface, gvr schema.GroupVersionResource) (bool, error) {
	resources, err := discoveryClient.ServerResourcesForGroupVersion(gvr.GroupVersion().String())
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for _, res := range resources.APIResources {
		if res.Name == gvr.Resource {
			return true, nil
		}
	}
	return false, nil
}

// envOrDefault returns the value of the environment variable key, or fallback when it is
// unset or empty (for example, when the operator runs outside a pod with make local-run).
func envOrDefault(lookupEnv func(string) (string, bool), key, fallback string) string {
	if value, ok := lookupEnv(key); ok && value != "" {
		return value
	}
	return fallback
}
