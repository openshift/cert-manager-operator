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
	"k8s.io/utils/ptr"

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
			name:      "invalid opt-out value keeps the policy enabled",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableIstioCSRWritePolicyEnvVarName: "maybe"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "configmap opt-out disables only the configmap create policy",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableConfigMapCreatePolicyEnvVarName: "true"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, ConfigMapPolicyDisabled: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "invalid configmap opt-out value keeps the configmap create policy enabled",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableConfigMapCreatePolicyEnvVarName: "yes please"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "both policy opt-outs are read independently",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env: map[string]string{
				istiocsr.DisableIstioCSRWritePolicyEnvVarName:   "true",
				istiocsr.DisableConfigMapCreatePolicyEnvVarName: "false",
			},
			want: istiocsr.AdmissionPolicyConfig{APIAvailable: true, WritePolicyDisabled: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "namespace-scoped configmap rbac opt-out does not change the admission policies",
			discovery: fakeAdmissionDiscovery("validatingadmissionpolicies", "validatingadmissionpolicybindings"),
			env:       map[string]string{istiocsr.DisableNamespacedConfigMapRBACEnvVarName: "true"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: true, OperatorUsername: defaultUsername},
		},
		{
			name:      "configmap opt-out is kept when the admission policy API is not served",
			discovery: fakeAdmissionDiscovery("validatingwebhookconfigurations"),
			env:       map[string]string{istiocsr.DisableConfigMapCreatePolicyEnvVarName: "true"},
			want:      istiocsr.AdmissionPolicyConfig{APIAvailable: false, ConfigMapPolicyDisabled: true, OperatorUsername: defaultUsername},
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

func TestOptOutFromEnv(t *testing.T) {
	const envVarName = "EXAMPLE_OPT_OUT"
	tests := []struct {
		name         string
		value        *string
		wantDisabled bool
		wantErr      bool
	}{
		{name: "unset keeps the protection enabled"},
		{name: "empty keeps the protection enabled", value: ptr.To("")},
		{name: "true disables the protection", value: ptr.To("true"), wantDisabled: true},
		{name: "TRUE disables the protection", value: ptr.To("TRUE"), wantDisabled: true},
		{name: "1 disables the protection", value: ptr.To("1"), wantDisabled: true},
		{name: "false keeps the protection enabled", value: ptr.To("false")},
		{name: "0 keeps the protection enabled", value: ptr.To("0")},
		{name: "unparsable value keeps the protection enabled and reports an error", value: ptr.To("maybe"), wantErr: true},
		{name: "padded value is not a boolean and keeps the protection enabled", value: ptr.To(" true"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{}
			if tt.value != nil {
				env[envVarName] = *tt.value
			}
			disabled, err := optOutFromEnv(envLookup(env), envVarName)
			assert.Equal(t, tt.wantDisabled, disabled)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), envVarName)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestResolveIstioCSRNamespacedConfigMapRBACConfig(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want istiocsr.NamespacedConfigMapRBACConfig
	}{
		{name: "unset keeps namespace-scoped configmap rbac enabled"},
		{name: "empty keeps namespace-scoped configmap rbac enabled", env: map[string]string{istiocsr.DisableNamespacedConfigMapRBACEnvVarName: ""}},
		{
			name: "true disables namespace-scoped configmap rbac",
			env:  map[string]string{istiocsr.DisableNamespacedConfigMapRBACEnvVarName: "true"},
			want: istiocsr.NamespacedConfigMapRBACConfig{Disabled: true},
		},
		{name: "false keeps namespace-scoped configmap rbac enabled", env: map[string]string{istiocsr.DisableNamespacedConfigMapRBACEnvVarName: "false"}},
		{name: "invalid value keeps namespace-scoped configmap rbac enabled", env: map[string]string{istiocsr.DisableNamespacedConfigMapRBACEnvVarName: "disabled"}},
		{
			name: "admission policy opt-outs do not change namespace-scoped configmap rbac",
			env: map[string]string{
				istiocsr.DisableIstioCSRWritePolicyEnvVarName:   "true",
				istiocsr.DisableConfigMapCreatePolicyEnvVarName: "true",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolveIstioCSRNamespacedConfigMapRBACConfig(envLookup(tt.env)))
		})
	}
}

func TestBuildCacheObjectListAdmissionPolicies(t *testing.T) {
	tests := []struct {
		name      string
		config    ControllerConfig
		wantCache bool
	}{
		{
			name:      "istiocsr with served admission policy API caches policy objects with the managed label",
			config:    ControllerConfig{EnableIstioCSR: true, IstioCSRAdmissionPolicy: istiocsr.AdmissionPolicyConfig{APIAvailable: true}},
			wantCache: true,
		},
		{
			name:   "istiocsr without the admission policy API starts no policy informers",
			config: ControllerConfig{EnableIstioCSR: true},
		},
		{
			name:   "istiocsr disabled ignores the admission policy API",
			config: ControllerConfig{EnableTrustManager: true, IstioCSRAdmissionPolicy: istiocsr.AdmissionPolicyConfig{APIAvailable: true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objectList, err := buildCacheObjectList(tt.config)
			require.NoError(t, err)
			for _, obj := range istioCSRAdmissionPolicyResources {
				_, byObj, found := findExistingCacheEntry(objectList, obj)
				assert.Equal(t, tt.wantCache, found, "%T cache entry", obj)
				if found {
					require.NotNil(t, byObj.Label)
					assert.True(t, byObj.Label.Matches(managedLabel(istiocsr.RequestEnqueueLabelValue)))
				}
			}
		})
	}
}
