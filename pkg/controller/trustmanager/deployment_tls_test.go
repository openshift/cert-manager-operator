package trustmanager

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/openshift/cert-manager-operator/pkg/controller/common/fakes"
	"github.com/openshift/cert-manager-operator/pkg/tlsprofile"
)

func TestApplyTrustManagerWebhookTLSArgs(t *testing.T) {
	tests := []struct {
		name               string
		spec               *configv1.TLSProfileSpec
		wantKeys           []string
		wantAbsent         []string
		wantMinVer         string
		wantCipherContains string
		wantCurve          string
	}{
		{
			name: "intermediate sets min version and ciphers",
			spec: &configv1.TLSProfileSpec{
				Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
				MinTLSVersion: configv1.VersionTLS12,
			},
			wantKeys:           []string{"--tls-min-version", "--tls-cipher-suites"},
			wantAbsent:         []string{"--tls-curve-preferences"},
			wantMinVer:         "VersionTLS12",
			wantCipherContains: "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		},
		{
			name: "old sets min version and ciphers",
			spec: &configv1.TLSProfileSpec{
				Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256", "AES128-SHA"},
				MinTLSVersion: configv1.VersionTLS10,
			},
			wantKeys:           []string{"--tls-min-version", "--tls-cipher-suites"},
			wantAbsent:         []string{"--tls-curve-preferences"},
			wantMinVer:         "VersionTLS10",
			wantCipherContains: "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		},
		{
			name: "modern tls13 omits cipher suites and curve preferences",
			spec: &configv1.TLSProfileSpec{
				Ciphers:       []string{"TLS_AES_128_GCM_SHA256"},
				MinTLSVersion: configv1.VersionTLS13,
			},
			wantKeys:   []string{"--tls-min-version"},
			wantAbsent: []string{"--tls-cipher-suites", "--tls-curve-preferences"},
			wantMinVer: "VersionTLS13",
		},
		{
			name: "custom tls12 sets min version and mapped ciphers",
			spec: &configv1.TLSProfileSpec{
				Ciphers: []string{
					"ECDHE-RSA-AES128-GCM-SHA256",
					"TLS_AES_128_GCM_SHA256",
				},
				MinTLSVersion: configv1.VersionTLS12,
			},
			wantKeys:           []string{"--tls-min-version", "--tls-cipher-suites"},
			wantAbsent:         []string{"--tls-curve-preferences"},
			wantMinVer:         "VersionTLS12",
			wantCipherContains: "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		},
		{
			name: "custom tls13 omits cipher suites and curve preferences",
			spec: &configv1.TLSProfileSpec{
				Ciphers:       []string{"TLS_AES_128_GCM_SHA256"},
				MinTLSVersion: configv1.VersionTLS13,
			},
			wantKeys:   []string{"--tls-min-version"},
			wantAbsent: []string{"--tls-cipher-suites", "--tls-curve-preferences"},
			wantMinVer: "VersionTLS13",
		},
		{
			name: "custom tls12 with groups sets ciphers and curve preferences",
			spec: &configv1.TLSProfileSpec{
				Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
				MinTLSVersion: configv1.VersionTLS12,
				Groups:        []configv1.TLSGroup{configv1.TLSGroupSecP256r1MLKEM768, configv1.TLSGroupSecP256r1},
			},
			wantKeys:           []string{"--tls-min-version", "--tls-cipher-suites", "--tls-curve-preferences"},
			wantMinVer:         "VersionTLS12",
			wantCipherContains: "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			wantCurve:          "4587,23",
		},
		{
			name: "nil spec is no-op",
			spec: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: trustManagerDeploymentName, Namespace: operandNamespace},
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Name: trustManagerContainerName,
								// A stale cipher value must be replaced (or stripped for TLS 1.3)
								// when a profile spec is applied.
								Args: []string{"--webhook-port=6443", "--tls-cipher-suites=STALE"},
							}},
						},
					},
				},
			}
			if err := applyTrustManagerWebhookTLSArgs(dep, tt.spec); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			argMap := map[string]string{}
			for _, a := range dep.Spec.Template.Spec.Containers[0].Args {
				parts := strings.SplitN(a, "=", 2)
				if len(parts) == 2 {
					argMap[parts[0]] = parts[1]
				} else {
					argMap[parts[0]] = ""
				}
			}
			for _, key := range tt.wantKeys {
				if _, ok := argMap[key]; !ok {
					t.Fatalf("expected arg key %q, got %#v", key, argMap)
				}
			}
			for _, key := range tt.wantAbsent {
				if _, ok := argMap[key]; ok {
					t.Fatalf("did not expect arg key %q, got %#v", key, argMap)
				}
			}
			if tt.wantMinVer != "" && argMap["--tls-min-version"] != tt.wantMinVer {
				t.Fatalf("got min version %q want %q", argMap["--tls-min-version"], tt.wantMinVer)
			}
			if tt.wantCipherContains != "" && !strings.Contains(argMap["--tls-cipher-suites"], tt.wantCipherContains) {
				t.Fatalf("expected cipher %q in %q", tt.wantCipherContains, argMap["--tls-cipher-suites"])
			}
			if tt.wantCurve != "" && argMap["--tls-curve-preferences"] != tt.wantCurve {
				t.Fatalf("got curve preferences %q want %q", argMap["--tls-curve-preferences"], tt.wantCurve)
			}
			if tt.spec == nil {
				if argMap["--tls-cipher-suites"] != "STALE" {
					t.Fatalf("nil spec must leave stale cipher arg, got %#v", argMap)
				}
			}
		})
	}
}

func TestApplyClusterTLSProfile_adherence(t *testing.T) {
	tests := []struct {
		name               string
		apiServer          *configv1.APIServer
		wantTLSArgs        bool
		wantMinVer         string
		wantCipherKey      bool
		wantCipherContains string
	}{
		{
			name: "strict modern injects tls13 min version without ciphers",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec: configv1.APIServerSpec{
					TLSAdherence: configv1.TLSAdherencePolicyStrictAllComponents,
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileModernType,
					},
				},
			},
			wantTLSArgs:   true,
			wantMinVer:    "VersionTLS13",
			wantCipherKey: false,
		},
		{
			name: "strict old injects min version and ciphers",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec: configv1.APIServerSpec{
					TLSAdherence: configv1.TLSAdherencePolicyStrictAllComponents,
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileOldType,
					},
				},
			},
			wantTLSArgs:   true,
			wantMinVer:    "VersionTLS10",
			wantCipherKey: true,
		},
		{
			name: "strict custom tls12 injects mapped ciphers",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec: configv1.APIServerSpec{
					TLSAdherence: configv1.TLSAdherencePolicyStrictAllComponents,
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileCustomType,
						Custom: &configv1.CustomTLSProfile{
							TLSProfileSpec: configv1.TLSProfileSpec{
								Ciphers: []string{
									"ECDHE-RSA-AES128-GCM-SHA256",
									"TLS_AES_128_GCM_SHA256",
								},
								MinTLSVersion: configv1.VersionTLS12,
							},
						},
					},
				},
			},
			wantTLSArgs:        true,
			wantMinVer:         "VersionTLS12",
			wantCipherKey:      true,
			wantCipherContains: "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
		},
		{
			name: "strict custom tls13 omits cipher suites",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec: configv1.APIServerSpec{
					TLSAdherence: configv1.TLSAdherencePolicyStrictAllComponents,
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileCustomType,
						Custom: &configv1.CustomTLSProfile{
							TLSProfileSpec: configv1.TLSProfileSpec{
								Ciphers:       []string{"TLS_AES_128_GCM_SHA256"},
								MinTLSVersion: configv1.VersionTLS13,
							},
						},
					},
				},
			},
			wantTLSArgs:   true,
			wantMinVer:    "VersionTLS13",
			wantCipherKey: false,
		},
		{
			name: "unknown adherence treated as strict",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec: configv1.APIServerSpec{
					TLSAdherence: configv1.TLSAdherencePolicy("FutureStrictMode"),
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileModernType,
					},
				},
			},
			wantTLSArgs:   true,
			wantMinVer:    "VersionTLS13",
			wantCipherKey: false,
		},
		{
			name: "empty adherence skips injection",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec: configv1.APIServerSpec{
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileModernType,
					},
				},
			},
			wantTLSArgs: false,
		},
		{
			name: "legacy adherence skips injection",
			apiServer: &configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec: configv1.APIServerSpec{
					TLSAdherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly,
					TLSSecurityProfile: &configv1.TLSSecurityProfile{
						Type: configv1.TLSProfileModernType,
					},
				},
			},
			wantTLSArgs: false,
		},
		{
			name:        "missing apiserver skips injection",
			apiServer:   nil,
			wantTLSArgs: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(trustManagerImageNameEnvVarName, testImage)
			r := testReconciler(t)
			r.CtrlClient = fakeCtrlClientWithAPIServer(tt.apiServer)

			tm := testTrustManager().Build()
			dep, err := r.getDeploymentObject(tm, getResourceLabels(tm), getResourceAnnotations(tm), "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			argMap := containerArgMap(dep)
			_, hasMin := argMap["--tls-min-version"]
			_, hasCipher := argMap["--tls-cipher-suites"]
			if _, hasCurves := argMap["--tls-curve-preferences"]; hasCurves {
				t.Fatalf("curve preferences must be left unset, args=%#v", argMap)
			}
			if tt.wantTLSArgs != hasMin {
				t.Fatalf("wantTLSArgs=%v hasMin=%v args=%#v", tt.wantTLSArgs, hasMin, argMap)
			}
			if tt.wantTLSArgs && argMap["--tls-min-version"] != tt.wantMinVer {
				t.Fatalf("min version got %q want %q", argMap["--tls-min-version"], tt.wantMinVer)
			}
			if hasCipher != tt.wantCipherKey {
				t.Fatalf("wantCipherKey=%v hasCipher=%v", tt.wantCipherKey, hasCipher)
			}
			if tt.wantCipherContains != "" && !strings.Contains(argMap["--tls-cipher-suites"], tt.wantCipherContains) {
				t.Fatalf("expected cipher %q in %q", tt.wantCipherContains, argMap["--tls-cipher-suites"])
			}
		})
	}
}

func TestApplyClusterTLSProfile_kindNotServedKeepsDefaultTLS(t *testing.T) {
	t.Setenv(trustManagerImageNameEnvVarName, testImage)
	r := testReconciler(t)
	r.APIServerServed = false
	// A served object must be ignored. Discovery already said the kind is absent,
	// so reconcile keeps default TLS instead of reading APIServer.
	r.CtrlClient = fakeCtrlClientWithAPIServer(&configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
		Spec: configv1.APIServerSpec{
			TLSAdherence: configv1.TLSAdherencePolicyStrictAllComponents,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileModernType,
			},
		},
	})

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "trust-manager", Namespace: "cert-manager"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: trustManagerContainerName,
						Args: []string{"--tls-min-version=VersionTLS13", "--tls-cipher-suites=STALE"},
					}},
				},
			},
		},
	}
	if err := r.applyClusterTLSProfile(dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	argMap := containerArgMap(dep)
	if _, ok := argMap["--tls-min-version"]; ok {
		t.Fatalf("kind-not-served must strip cluster TLS args, got %#v", argMap)
	}
	if _, ok := argMap["--tls-cipher-suites"]; ok {
		t.Fatalf("kind-not-served must strip stale cipher args, got %#v", argMap)
	}
}

func TestApplyClusterTLSProfile_invalidCustomPropagates(t *testing.T) {
	t.Setenv(trustManagerImageNameEnvVarName, testImage)
	apiServer := &configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
		Spec: configv1.APIServerSpec{
			TLSAdherence: configv1.TLSAdherencePolicyStrictAllComponents,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
			},
		},
	}
	r := testReconciler(t)
	r.CtrlClient = fakeCtrlClientWithAPIServer(apiServer)

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: trustManagerDeploymentName, Namespace: operandNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: trustManagerContainerName}},
				},
			},
		},
	}
	if err := r.applyClusterTLSProfile(dep); err == nil {
		t.Fatal("expected error for custom profile missing custom settings")
	}
}

// TestApplyClusterTLSProfile_forbiddenPropagates checks that a Forbidden API error is returned to the caller.
func TestApplyClusterTLSProfile_forbiddenPropagates(t *testing.T) {
	t.Setenv(trustManagerImageNameEnvVarName, testImage)
	r := testReconciler(t)
	mock := &fakes.FakeCtrlClient{}
	mock.GetCalls(func(_ context.Context, key client.ObjectKey, _ client.Object) error {
		return apierrors.NewForbidden(schema.GroupResource{Group: configv1.GroupName, Resource: "apiservers"}, key.Name, errors.New("denied"))
	})
	r.CtrlClient = mock

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: trustManagerDeploymentName, Namespace: operandNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: trustManagerContainerName}},
				},
			},
		},
	}
	if err := r.applyClusterTLSProfile(dep); err == nil {
		t.Fatal("expected Forbidden to propagate")
	}
}

// TestApplyClusterTLSProfile_nilClientIsNoop checks that a nil client leaves the deployment unchanged.
func TestApplyClusterTLSProfile_nilClientIsNoop(t *testing.T) {
	r := testReconciler(t)
	r.CtrlClient = nil
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: trustManagerDeploymentName, Namespace: operandNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: trustManagerContainerName,
						Args: []string{"--webhook-port=6443"},
					}},
				},
			},
		},
	}
	if err := r.applyClusterTLSProfile(dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(dep.Spec.Template.Spec.Containers[0].Args) != 1 {
		t.Fatalf("expected args unchanged, got %#v", dep.Spec.Template.Spec.Containers[0].Args)
	}
}

// TestApplyClusterTLSProfile_legacyStripsStaleArgs checks that Legacy adherence removes leftover profile TLS flags.
func TestApplyClusterTLSProfile_legacyStripsStaleArgs(t *testing.T) {
	t.Setenv(trustManagerImageNameEnvVarName, testImage)
	apiServer := &configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
		Spec: configv1.APIServerSpec{
			TLSAdherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			},
		},
	}
	r := testReconciler(t)
	r.CtrlClient = fakeCtrlClientWithAPIServer(apiServer)

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: trustManagerDeploymentName, Namespace: operandNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: trustManagerContainerName,
						Args: []string{
							"--webhook-port=6443",
							"--tls-min-version=VersionTLS12",
							"--tls-cipher-suites=TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
						},
					}},
				},
			},
		},
	}
	if err := r.applyClusterTLSProfile(dep); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := dep.Spec.Template.Spec.Containers[0].Args
	if len(got) != 1 || got[0] != "--webhook-port=6443" {
		t.Fatalf("expected leftover profile TLS flags stripped, got %#v", got)
	}
}

func TestApplyTrustManagerWebhookTLSArgs_missingContainer(t *testing.T) {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: trustManagerDeploymentName, Namespace: operandNamespace},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "not-trust-manager"}},
				},
			},
		},
	}
	err := applyTrustManagerWebhookTLSArgs(dep, &configv1.TLSProfileSpec{
		MinTLSVersion: configv1.VersionTLS12,
		Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
	})
	if err == nil {
		t.Fatal("expected error for missing container")
	}
}

func TestCreateOrApplyDeployment_legacyStripsStaleTLSArgs(t *testing.T) {
	t.Setenv(trustManagerImageNameEnvVarName, testImage)
	apiServer := &configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
		Spec: configv1.APIServerSpec{
			TLSAdherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			},
		},
	}
	r := testReconciler(t)
	mock := fakeCtrlClientWithAPIServer(apiServer)
	var patched *appsv1.Deployment
	mock.ExistsCalls(func(_ context.Context, _ client.ObjectKey, obj client.Object) (bool, error) {
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: trustManagerDeploymentName, Namespace: operandNamespace},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: trustManagerContainerName,
							Args: []string{
								"--webhook-port=6443",
								"--tls-min-version=VersionTLS12",
								"--tls-cipher-suites=TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
							},
						}},
					},
				},
			},
		}
		withServiceAccountUID(dep, testServiceAccountUID)
		dep.DeepCopyInto(obj.(*appsv1.Deployment))
		return true, nil
	})
	mock.PatchCalls(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
		patched = obj.(*appsv1.Deployment).DeepCopy()
		return nil
	})
	r.CtrlClient = mock

	tm := testTrustManager().Build()
	if err := r.createOrApplyDeployment(tm, getResourceLabels(tm), getResourceAnnotations(tm), ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if patched == nil {
		t.Fatal("expected Patch when leftover profile TLS flags are present under Legacy")
	}
	argMap := containerArgMap(patched)
	if _, ok := argMap["--tls-min-version"]; ok {
		t.Fatalf("patched deployment still has --tls-min-version: %#v", argMap)
	}
	if _, ok := argMap["--tls-cipher-suites"]; ok {
		t.Fatalf("patched deployment still has --tls-cipher-suites: %#v", argMap)
	}
}

func TestApplyClusterTLSProfile_intermediateCiphers(t *testing.T) {
	t.Setenv(trustManagerImageNameEnvVarName, testImage)
	apiServer := &configv1.APIServer{
		ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
		Spec: configv1.APIServerSpec{
			TLSAdherence: configv1.TLSAdherencePolicyStrictAllComponents,
			TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			},
		},
	}
	r := testReconciler(t)
	r.CtrlClient = fakeCtrlClientWithAPIServer(apiServer)

	tm := testTrustManager().Build()
	dep, err := r.getDeploymentObject(tm, getResourceLabels(tm), getResourceAnnotations(tm), "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected, err := tlsprofile.EffectiveSpec(apiServer.Spec.TLSSecurityProfile)
	if err != nil {
		t.Fatal(err)
	}
	want := tlsprofile.TrustManagerWebhookTLSArgs(expected)
	gotArgs := dep.Spec.Template.Spec.Containers[0].Args
	for _, w := range want {
		found := false
		for _, g := range gotArgs {
			if g == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected arg %q in %#v", w, gotArgs)
		}
	}
}

func fakeCtrlClientWithAPIServer(apiServer *configv1.APIServer) *fakes.FakeCtrlClient {
	mock := &fakes.FakeCtrlClient{}
	mock.GetCalls(func(_ context.Context, key client.ObjectKey, obj client.Object) error {
		if sa, ok := obj.(*corev1.ServiceAccount); ok {
			sa.UID = testServiceAccountUID
			return nil
		}
		if key.Name != tlsprofile.APIServerClusterName {
			return apierrors.NewNotFound(schema.GroupResource{Group: configv1.GroupName, Resource: "apiservers"}, key.Name)
		}
		if apiServer == nil {
			return apierrors.NewNotFound(schema.GroupResource{Group: configv1.GroupName, Resource: "apiservers"}, key.Name)
		}
		dst, ok := obj.(*configv1.APIServer)
		if !ok {
			return apierrors.NewBadRequest("unexpected object type")
		}
		apiServer.DeepCopyInto(dst)
		return nil
	})
	return mock
}

func containerArgMap(dep *appsv1.Deployment) map[string]string {
	argMap := map[string]string{}
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != trustManagerContainerName {
			continue
		}
		for _, a := range c.Args {
			parts := strings.SplitN(a, "=", 2)
			if len(parts) == 2 {
				argMap[parts[0]] = parts[1]
			} else {
				argMap[parts[0]] = ""
			}
		}
	}
	return argMap
}

func TestApplyTrustManagerWebhookTLSArgsCurvePreferences(t *testing.T) {
	newDeployment := func(args ...string) *appsv1.Deployment {
		return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: trustManagerContainerName, Args: args}},
		}}}}
	}
	key := tlsprofile.TrustManagerCurveArgKey

	d := newDeployment("--webhook-port=6443")
	if err := applyTrustManagerWebhookTLSArgs(d, &configv1.TLSProfileSpec{
		MinTLSVersion: configv1.VersionTLS13,
		Groups:        []configv1.TLSGroup{configv1.TLSGroupSecP384r1MLKEM1024},
	}); err != nil {
		t.Fatal(err)
	}
	if got := containerArgMap(d)[key]; got != "4589" {
		t.Errorf("%s = %q, want 4589", key, got)
	}

	// Removing groups from the profile must remove the stale flag.
	if err := applyTrustManagerWebhookTLSArgs(d, &configv1.TLSProfileSpec{MinTLSVersion: configv1.VersionTLS13}); err != nil {
		t.Fatal(err)
	}
	if got, ok := containerArgMap(d)[key]; ok {
		t.Errorf("%s after clearing groups = %q, want absent", key, got)
	}

	// Non-honored adherence strips the flag too.
	d = newDeployment(key+"=4589", "--webhook-port=6443")
	stripTrustManagerProfileTLSArgs(d)
	if got, ok := containerArgMap(d)[key]; ok {
		t.Errorf("%s after strip = %q, want absent", key, got)
	}
}

func TestApplyClusterTLSProfile_curvePreferences(t *testing.T) {
	custom := &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
			MinTLSVersion: configv1.VersionTLS13,
			Groups:        []configv1.TLSGroup{configv1.TLSGroupSecP384r1MLKEM1024},
		}},
	}
	tests := []struct {
		name      string
		profile   *configv1.TLSSecurityProfile
		adherence configv1.TLSAdherencePolicy
		wantCurve string
	}{
		{
			name:      "StrictAllComponents Custom groups sets curve preferences",
			profile:   custom,
			adherence: configv1.TLSAdherencePolicyStrictAllComponents,
			wantCurve: "4589",
		},
		{
			name:      "StrictAllComponents Intermediate keeps Go defaults",
			profile:   &configv1.TLSSecurityProfile{Type: configv1.TLSProfileIntermediateType},
			adherence: configv1.TLSAdherencePolicyStrictAllComponents,
		},
		{
			name:      "LegacyAdheringComponentsOnly ignores Custom groups",
			profile:   custom,
			adherence: configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(trustManagerImageNameEnvVarName, testImage)
			r := testReconciler(t)
			r.CtrlClient = fakeCtrlClientWithAPIServer(&configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: tlsprofile.APIServerClusterName},
				Spec:       configv1.APIServerSpec{TLSAdherence: tt.adherence, TLSSecurityProfile: tt.profile},
			})
			tm := testTrustManager().Build()
			dep, err := r.getDeploymentObject(tm, getResourceLabels(tm), getResourceAnnotations(tm), "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got, ok := containerArgMap(dep)[tlsprofile.TrustManagerCurveArgKey]
			switch {
			case tt.wantCurve == "" && ok:
				t.Errorf("curve preferences must be absent, got %q", got)
			case tt.wantCurve != "" && got != tt.wantCurve:
				t.Errorf("curve preferences = %q (present=%v), want %q", got, ok, tt.wantCurve)
			}
		})
	}
}
