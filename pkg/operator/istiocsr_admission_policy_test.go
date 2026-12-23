package operator

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr"
)

func fakeAdmissionDiscovery(resources ...string) discovery.DiscoveryInterface {
	fake := &fakediscovery.FakeDiscovery{Fake: &k8stesting.Fake{}}
	if len(resources) == 0 {
		return fake
	}
	list := &metav1.APIResourceList{GroupVersion: admissionregistrationv1.SchemeGroupVersion.String()}
	for _, resource := range resources {
		list.APIResources = append(list.APIResources, metav1.APIResource{Name: resource})
	}
	fake.Resources = []*metav1.APIResourceList{list}
	return fake
}

type erroringDiscovery struct {
	fakediscovery.FakeDiscovery
}

func (*erroringDiscovery) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return nil, fmt.Errorf("simulated discovery error")
}

func envLookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestResolveIstioCSRAdmissionPolicyConfig(t *testing.T) {
	const defaultUsername = "system:serviceaccount:cert-manager-operator:cert-manager-operator-controller-manager"

	tests := []struct {
		name      string
		discovery discovery.DiscoveryInterface
		env       map[string]string
		want      istiocsr.AdmissionPolicyConfig
		wantErr   string
	}{
		{
			name:      "both resources served",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings", "validatingwebhookconfigurations"),
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "only webhook configurations served",
			discovery: fakeAdmissionDiscovery("validatingwebhookconfigurations", "mutatingwebhookconfigurations"),
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: false, OperatorUsername: defaultUsername},
		},
		{
			name:      "policies served without bindings",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies"),
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: false, OperatorUsername: defaultUsername},
		},
		{
			name:      "bindings served without policies",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicybindings"),
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: false, OperatorUsername: defaultUsername},
		},
		{
			name:      "group version not found",
			discovery: fakeAdmissionDiscovery(),
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: false, OperatorUsername: defaultUsername},
		},
		{
			name:      "discovery error is returned",
			discovery: &erroringDiscovery{},
			wantErr:   "simulated discovery error",
		},
		{
			name:      "opt-out env var disables the istiocsr write policy",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableIstioCSRWritePolicyEnvVarName: "true"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, WritePolicyDisabled: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "opt-out env var disables the configmap create policy",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableIstioCSRConfigMapCreatePolicyEnvVarName: "true"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, ConfigMapCreatePolicyDisabled: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "opt-out env var disables namespaced configmap rbac",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableIstioCSRNamespacedRBACEnvVarName: "true"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, NamespacedRBACDisabled: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "allowed namespaces env var is parsed",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.IstioCSRAllowedNamespacesEnvVarName: "istio-system, mesh-ns"},
			want: istiocsr.AdmissionPolicyConfig{
				APIAvailable:      true,
				AllowedNamespaces: []string{"istio-system", "mesh-ns"},
				OperatorUsername:  defaultUsername,
			},
		},
		{
			name:      "empty allowed namespaces env var yields no namespaces",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.IstioCSRAllowedNamespacesEnvVarName: ""},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "invalid opt-out value keeps the policy enabled",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableIstioCSRWritePolicyEnvVarName: "maybe"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "invalid configmap create opt-out keeps the policy enabled",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableIstioCSRConfigMapCreatePolicyEnvVarName: "maybe"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "invalid namespaced rbac opt-out keeps namespaced rbac enabled",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableIstioCSRNamespacedRBACEnvVarName: "maybe"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "operator namespace comes from the downward API",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{operatorNamespaceEnvVarName: "custom-operator-ns"},
			want: istiocsr.AdmissionPolicyConfig{
				APIAvailable:     true,
				OperatorUsername: "system:serviceaccount:custom-operator-ns:cert-manager-operator-controller-manager",
			},
		},
		{
			name:      "operator service account comes from the downward API",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{operatorNamespaceEnvVarName: "custom-operator-ns", operatorServiceAccountEnvVarName: "custom-sa"},
			want: istiocsr.AdmissionPolicyConfig{
				APIAvailable:     true,
				OperatorUsername: "system:serviceaccount:custom-operator-ns:custom-sa",
			},
		},
		{
			name:      "operator service account alone keeps the default namespace",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{operatorServiceAccountEnvVarName: "custom-sa"},
			want: istiocsr.AdmissionPolicyConfig{
				APIAvailable:     true,
				OperatorUsername: "system:serviceaccount:cert-manager-operator:custom-sa",
			},
		},
		{
			name:      "empty operator service account falls back to the default",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{operatorServiceAccountEnvVarName: ""},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "empty operator namespace falls back to the default",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{operatorNamespaceEnvVarName: ""},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveIstioCSRAdmissionPolicyConfig(tt.discovery, envLookup(tt.env))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
