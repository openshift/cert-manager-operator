package operator

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"

	configv1 "github.com/openshift/api/config/v1"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"

	"github.com/openshift/cert-manager-operator/pkg/features"
	"github.com/openshift/cert-manager-operator/pkg/operator/utils"
)

func TestSetupFeatureGates(t *testing.T) {
	origFlags := UnsupportedAddonFeatures
	t.Cleanup(func() {
		UnsupportedAddonFeatures = origFlags
		// Restore operator featuregate defaults for other tests in this package.
		if err := features.SetupWithFlagValue("IstioCSR=true,TrustManager=true"); err != nil {
			t.Errorf("restoring operator featuregate defaults: %v", err)
		}
	})

	tests := []struct {
		name  string
		flags string
	}{
		{
			name:  "parses TrustManager enablement",
			flags: "TrustManager=true",
		},
		{
			name:  "empty flags leave defaults",
			flags: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			UnsupportedAddonFeatures = tt.flags
			if err := setupFeatureGates(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// invalidFlagChildEnv marks the subprocess that runs the invalid-flag case.
const invalidFlagChildEnv = "CERT_MANAGER_OPERATOR_TEST_INVALID_ADDON_FLAG"

// TestSetupFeatureGatesRejectsInvalidFlag runs the Bogus=true case in a
// subprocess. The featuregate records unknown keys in its raw state, so after
// a failed Set every later Set on the process-wide gate also fails. Running it
// in this process would break the other featuregate tests, including on
// go test -count=2.
func TestSetupFeatureGatesRejectsInvalidFlag(t *testing.T) {
	if os.Getenv(invalidFlagChildEnv) == "1" {
		UnsupportedAddonFeatures = "Bogus=true"
		const wantErr = "failed to parse addon features"
		err := setupFeatureGates()
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("expected error containing %q, got %v", wantErr, err)
		}
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestSetupFeatureGatesRejectsInvalidFlag$", "-test.count=1") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), invalidFlagChildEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("invalid-flag subprocess failed: %v\n%s", err, out)
	}
}

func TestStartTLSSecurityProfileWatcherSkipsWhenDisabledOrKindNotServed(t *testing.T) {
	empty := utils.OptionalInformer[configinformers.SharedInformerFactory]{}

	t.Run("disabled", func(t *testing.T) {
		if err := startTLSSecurityProfileWatcher(empty, OperatorTLSWatch{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("kind not served", func(t *testing.T) {
		if err := startTLSSecurityProfileWatcher(empty, OperatorTLSWatch{Enabled: true}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestNewOperatorControllerConfigUsesDiscoveryResult(t *testing.T) {
	empty := utils.OptionalInformer[configinformers.SharedInformerFactory]{}
	cfg := newOperatorControllerConfig(empty)
	if cfg.APIServerServed {
		t.Fatal("kind-not-served discovery must not mark APIServer as served")
	}

	var factory configinformers.SharedInformerFactory
	served := utils.OptionalInformer[configinformers.SharedInformerFactory]{InformerFactory: &factory}
	cfg = newOperatorControllerConfig(served)
	if !cfg.APIServerServed {
		t.Fatal("served discovery must mark APIServer as served")
	}
}

func TestAPIServerGVRDiscovery(t *testing.T) {
	groupVersion := configv1.GroupVersion.String()

	tests := []struct {
		name      string
		resources []*metav1.APIResourceList
		want      bool
	}{
		{
			name: "kind not served",
		},
		{
			name: "group served without apiservers",
			resources: []*metav1.APIResourceList{{
				GroupVersion: groupVersion,
				APIResources: []metav1.APIResource{{
					Name:  "infrastructures",
					Kind:  "Infrastructure",
					Verbs: []string{"get", "list", "watch"},
				}},
			}},
		},
		{
			name: "kind served",
			resources: []*metav1.APIResourceList{{
				GroupVersion: groupVersion,
				APIResources: []metav1.APIResource{{
					Name:  "apiservers",
					Kind:  "APIServer",
					Verbs: []string{"get", "list", "watch"},
				}},
			}},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			discoveryClient := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
			discoveryClient.Resources = tt.resources

			served, err := utils.NewResourceDiscoverer(apiServerGVR, discoveryClient).Discover()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if served != tt.want {
				t.Fatalf("served = %v, want %v", served, tt.want)
			}
		})
	}
}
