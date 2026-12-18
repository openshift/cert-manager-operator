package operator

import (
	"fmt"
	"strconv"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/client-go/discovery"

	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr"
	"github.com/openshift/cert-manager-operator/pkg/operator/operatorclient"
	"github.com/openshift/cert-manager-operator/pkg/operator/utils"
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
		served, err := utils.NewResourceDiscoverer(gvr, discoveryClient).Discover()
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

	config.WritePolicyDisabled = istioCSROptOutFromEnv(lookupEnv, istiocsr.DisableIstioCSRWritePolicyEnvVarName, "IstioCSR create/update admission policy")
	config.ConfigMapPolicyDisabled = istioCSROptOutFromEnv(lookupEnv, istiocsr.DisableConfigMapCreatePolicyEnvVarName, "istio-csr ConfigMap create admission policy")
	return config, nil
}

// resolveIstioCSRNamespacedConfigMapRBACConfig reads the namespace-scoped ConfigMap RBAC
// setting from the operator environment. It does not depend on the admission policy API.
func resolveIstioCSRNamespacedConfigMapRBACConfig(lookupEnv func(string) (string, bool)) istiocsr.NamespacedConfigMapRBACConfig {
	return istiocsr.NamespacedConfigMapRBACConfig{
		Disabled: istioCSROptOutFromEnv(lookupEnv, istiocsr.DisableNamespacedConfigMapRBACEnvVarName, "istio-csr namespace-scoped ConfigMap RBAC"),
	}
}

// istioCSROptOutFromEnv reports whether the boolean opt-out envVarName turns off protection.
// An unset, empty or false value keeps the protection enabled. A value that is not a boolean
// also keeps it enabled and is logged, so a typo never turns a protection off.
func istioCSROptOutFromEnv(lookupEnv func(string) (string, bool), envVarName, protection string) bool {
	disabled, err := optOutFromEnv(lookupEnv, envVarName)
	if err != nil {
		setupLog.Error(err, "ignoring invalid environment variable value, the protection stays enabled",
			"envVar", envVarName, "protection", protection)
		return false
	}
	if disabled {
		setupLog.Info("protection is disabled by environment variable", "envVar", envVarName, "protection", protection)
	}
	return disabled
}

// envOrDefault returns the value of the environment variable key, or fallback when it is
// unset or empty (for example, when the operator runs outside a pod with make local-run).
func envOrDefault(lookupEnv func(string) (string, bool), key, fallback string) string {
	if value, ok := lookupEnv(key); ok && value != "" {
		return value
	}
	return fallback
}

// optOutFromEnv parses the boolean opt-out envVarName. An unset or empty value returns false.
// A value strconv.ParseBool cannot parse also returns false, with the parse error so the caller
// can log it.
func optOutFromEnv(lookupEnv func(string) (string, bool), envVarName string) (bool, error) {
	value, ok := lookupEnv(envVarName)
	if !ok || value == "" {
		return false, nil
	}
	disabled, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("invalid %s value %q: %w", envVarName, value, err)
	}
	return disabled, nil
}
