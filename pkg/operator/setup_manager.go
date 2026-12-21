package operator

import (
	"context"
	"fmt"
	"reflect"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	policyv1alpha1 "github.com/cert-manager/approver-policy/pkg/apis/policy/v1alpha1"
	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"

	configv1 "github.com/openshift/api/config/v1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	operatorv1 "github.com/openshift/api/operator/v1"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"

	v1alpha1 "github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/approverpolicy"
	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/controller/http01proxy"
	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr"
	"github.com/openshift/cert-manager-operator/pkg/controller/trustmanager"
	"github.com/openshift/cert-manager-operator/pkg/tlsprofile"
	"github.com/openshift/cert-manager-operator/pkg/version"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup-manager")
)

// ConfigMap is intentionally excluded from both istioCSRManagedResources and
// trustManagerManagedResources. Multiple controllers need to watch ConfigMaps
// that do not carry the managed-resource label:
//
//  1. TrustManager watches both its managed ConfigMaps (e.g., the default CA
//     package ConfigMap, which carries the managed-resource label) and the
//     cert-manager-operator-trusted-ca-bundle ConfigMap (added in the OLM bundle manifest).
//     The latter does not carry the managed-resource label.
//
//  2. IstioCSR watches both its managed ConfigMaps (with the managed-resource
//     label) and user-created ConfigMaps identified by the
//     istiocsr.openshift.operator.io/watched-by label — a different label key
//     entirely from the managed-resource label (app).
//
// The cache uses a single labels.Selector per GVK. The In operator can match
// multiple values for the same key (e.g., app in (value1, value2)), but
// requirements on different keys are always ANDed. There is no way to express
// "app in (...) OR watched-by exists" in a single selector. A shared app label
// value could solve case 1, but case 2 requires matching across different label
// keys, which the Kubernetes label selector spec does not support.
//
// ConfigMaps therefore use the default unfiltered informer, and each controller
// applies predicate-level filtering to select only the events it cares about.

// istioCSRManagedResources defines the resources managed by the IstioCSR controller.
// These resources will be watched with a label selector filter.
var istioCSRManagedResources = []client.Object{
	&certmanagerv1.Certificate{},
	&appsv1.Deployment{},
	&rbacv1.ClusterRole{},
	&rbacv1.ClusterRoleBinding{},
	&rbacv1.Role{},
	&rbacv1.RoleBinding{},
	&corev1.Service{},
	&corev1.ServiceAccount{},
	&networkingv1.NetworkPolicy{},
}

// istioCSRAdmissionPolicyResources are the admission policy types managed for IstioCSR. They are
// cached with the managed-resource label filter only when the cluster serves them.
var istioCSRAdmissionPolicyResources = []client.Object{
	&admissionregistrationv1.ValidatingAdmissionPolicy{},
	&admissionregistrationv1.ValidatingAdmissionPolicyBinding{},
}

// trustManagerManagedResources defines the resources managed by the TrustManager controller.
// These resources will be watched with a label selector filter.
//
// cert-manager Issuer (and ClusterIssuer, which is never listed here) must not use a
// managed-resource label selector: IstioCSR reconciles user-created Issuers referenced
// from the spec, which are not labeled by the operator. Those types are left out of
// ByObject so they use the manager cache's default unfiltered informer per GVK.
//
// corev1.Namespace is also absent. TrustManager watches namespaces named in
// targetNamespaces, and those namespaces are not labeled by the operator. The
// watch predicate filters the default informer.
var trustManagerManagedResources = []client.Object{
	&certmanagerv1.Certificate{},
	&appsv1.Deployment{},
	&rbacv1.ClusterRole{},
	&rbacv1.ClusterRoleBinding{},
	&rbacv1.Role{},
	&rbacv1.RoleBinding{},
	&corev1.Service{},
	&corev1.ServiceAccount{},
	&admissionregistrationv1.ValidatingWebhookConfiguration{},
	&networkingv1.NetworkPolicy{},
}

var approverPolicyManagedResources = []client.Object{
	&appsv1.Deployment{},
	&rbacv1.ClusterRole{},
	&rbacv1.ClusterRoleBinding{},
	&rbacv1.Role{},
	&rbacv1.RoleBinding{},
	&corev1.Service{},
	&corev1.ServiceAccount{},
	&admissionregistrationv1.ValidatingWebhookConfiguration{},
}

func init() {
	utilruntime.Must(clientscheme.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(networkingv1.AddToScheme(scheme))
	utilruntime.Must(rbacv1.AddToScheme(scheme))
	utilruntime.Must(admissionregistrationv1.AddToScheme(scheme))
	utilruntime.Must(certmanagerv1.AddToScheme(scheme))
	utilruntime.Must(policyv1alpha1.AddToScheme(scheme))
	utilruntime.Must(configv1.Install(scheme))
	utilruntime.Must(mcfgv1.Install(scheme))
	utilruntime.Must(operatorv1.Install(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// Manager holds the manager resource for the controller-runtime based controllers.
type Manager struct {
	manager manager.Manager
}

// ControllerConfig specifies which controllers to enable in the unified manager.
type ControllerConfig struct {
	EnableIstioCSR              bool
	EnableTrustManager          bool
	EnableHTTP01Proxy           bool
	EnableApproverPolicyManager bool

	// IstioCSRAdmissionPolicy holds the IstioCSR admission policy settings. It is used only
	// when EnableIstioCSR is true.
	IstioCSRAdmissionPolicy istiocsr.AdmissionPolicyConfig

	// APIServerServed is set from a single discovery pass in RunOperator.
	// False (the zero value) skips APIServer cache entries and watches.
	APIServerServed bool
}

func (config ControllerConfig) enabled() bool {
	return config.EnableIstioCSR || config.EnableTrustManager || config.EnableHTTP01Proxy || config.EnableApproverPolicyManager
}

// NewControllerManager creates a unified manager for all enabled operand controllers.
// It shares a single metrics server, cache, and client across all controllers.
func NewControllerManager(config ControllerConfig) (*Manager, error) {
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get rest config: %w", err)
	}
	return newControllerManager(restConfig, config, managerOptions{})
}

// managerOptions carries listen addresses overridden by tests. Zero values
// keep the production ports.
type managerOptions struct {
	metricsBindAddress string
	webhookPort        int
}

func newControllerManager(restConfig *rest.Config, config ControllerConfig, opts managerOptions) (*Manager, error) {
	setupLog.Info("setting up unified operator manager")
	setupLog.Info("controller", "version", version.Get())
	setupLog.Info("enabled controllers", "istioCSR", config.EnableIstioCSR, "trustManager", config.EnableTrustManager,
		"http01Proxy", config.EnableHTTP01Proxy, "approverPolicyManager", config.EnableApproverPolicyManager)

	if !config.APIServerServed {
		setupLog.Info("apiserver.config.openshift.io is not served; skipping the APIServer cache entry and watches, using default TLS settings")
	}

	cacheBuilder := newUnifiedCacheBuilder(config)

	metricsBindAddress := opts.metricsBindAddress
	if metricsBindAddress == "" {
		metricsBindAddress = ":8085"
	}
	managerOpts := ctrl.Options{
		Scheme:   scheme,
		NewCache: cacheBuilder,
		Logger:   ctrl.Log.WithName("operator-manager"),
		// Use a separate port for the controller-runtime metrics server to avoid
		// conflicting with the library-go metrics server on :8080.
		Metrics: metricsserver.Options{BindAddress: metricsBindAddress},
		// CertificateRequestPolicy is optional. A typed read would use the cache, and
		// starting an informer fails when the approver-policy CRD is not installed.
		// DisableFor keeps the lookup on the API server, as the unstructured object did.
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{
					&policyv1alpha1.CertificateRequestPolicy{},
				},
			},
		},
	}
	if !config.APIServerServed {
		// A cached Get would start an informer for a kind discovery does not
		// serve. Uncached Gets still fail with NoMatch; TLS helpers treat that
		// as default TLS.
		managerOpts.Client.Cache.DisableFor = append(managerOpts.Client.Cache.DisableFor, &configv1.APIServer{})
	}
	if opts.webhookPort != 0 {
		managerOpts.WebhookServer = webhook.NewServer(webhook.Options{Port: opts.webhookPort})
	}
	mgr, err := ctrl.NewManager(restConfig, managerOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to create manager: %w", err)
	}

	// Setup enabled controllers
	if config.EnableIstioCSR {
		if err := setupIstioCSRController(mgr, config.IstioCSRAdmissionPolicy); err != nil {
			return nil, err
		}
	}

	if config.EnableTrustManager {
		if err := setupTrustManagerController(mgr, config.APIServerServed); err != nil {
			return nil, err
		}
	}
	if config.EnableApproverPolicyManager {
		if err := setupApproverPolicyManagerController(mgr); err != nil {
			return nil, err
		}
	}

	if config.EnableHTTP01Proxy {
		if err := setupHTTP01ProxyController(mgr); err != nil {
			return nil, err
		}
	}

	return &Manager{
		manager: mgr,
	}, nil
}

// setupIstioCSRController creates and registers the IstioCSR controller with the manager.
// It reads the cluster TLS profile once at startup; subsequent changes trigger an
// operator restart via SecurityProfileWatcher. When the ValidatingAdmissionPolicy API is
// served, it also registers the controller for the IstioCSR create/update admission policy.
func setupIstioCSRController(mgr ctrl.Manager, admissionPolicy istiocsr.AdmissionPolicyConfig) error {
	setupLog.Info("setting up controller", "name", istiocsr.ControllerName)

	tlsConfig, err := resolveIstioCSRTLSConfig(mgr.GetAPIReader())
	if err != nil {
		return fmt.Errorf("failed to resolve TLS config for %s: %w", istiocsr.ControllerName, err)
	}

	r, err := istiocsr.New(mgr, tlsConfig, admissionPolicy)
	if err != nil {
		return fmt.Errorf("failed to create %s reconciler object: %w", istiocsr.ControllerName, err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to create %s controller: %w", istiocsr.ControllerName, err)
	}

	if !admissionPolicy.APIAvailable {
		return nil
	}
	setupLog.Info("setting up controller", "name", istiocsr.AdmissionPolicyControllerName)
	policyReconciler, err := istiocsr.NewAdmissionPolicyReconciler(mgr, admissionPolicy)
	if err != nil {
		return fmt.Errorf("failed to create %s reconciler object: %w", istiocsr.AdmissionPolicyControllerName, err)
	}
	if err := policyReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to create %s controller: %w", istiocsr.AdmissionPolicyControllerName, err)
	}
	return nil
}

// resolveIstioCSRTLSConfig reads apiserver.config.openshift.io/cluster and returns
// the TLS config for the IstioCSR controller. This is called once at controller
// startup; subsequent changes to the cluster TLS profile trigger an operator restart.
func resolveIstioCSRTLSConfig(reader client.Reader) (istiocsr.TLSConfig, error) {
	ctx := context.Background()
	apiServer := &configv1.APIServer{}
	if err := reader.Get(ctx, client.ObjectKey{Name: "cluster"}, apiServer); err != nil {
		if tlsprofile.IsAPIServerAbsent(err) {
			setupLog.V(4).Info("apiserver.config.openshift.io is not available; using default TLS config", "error", err)
			return istiocsr.TLSConfig{}, nil
		}
		return istiocsr.TLSConfig{}, fmt.Errorf("failed to get apiserver.config.openshift.io/cluster: %w", err)
	}

	adherence := apiServer.Spec.TLSAdherence
	honor := libgocrypto.ShouldHonorClusterTLSProfile(adherence)

	if !honor {
		setupLog.V(4).Info("cluster TLS profile not honored for istio-csr", "tlsAdherence", adherence)
		return istiocsr.TLSConfig{Adherence: adherence, Honor: false}, nil
	}

	if adherence != configv1.TLSAdherencePolicyStrictAllComponents {
		setupLog.Info("apiserver.config.openshift.io/cluster has unknown tlsAdherence; treating as StrictAllComponents for istio-csr", "tlsAdherence", adherence)
	}

	spec, err := tlsprofile.EffectiveSpec(apiServer.Spec.TLSSecurityProfile)
	if err != nil {
		return istiocsr.TLSConfig{}, fmt.Errorf("failed to resolve effective TLS profile: %w", err)
	}

	setupLog.Info("resolved cluster TLS profile for istio-csr", "minTLSVersion", spec.MinTLSVersion, "ciphers", len(spec.Ciphers))
	return istiocsr.TLSConfig{Adherence: adherence, Spec: spec, Honor: true}, nil
}

// setupTrustManagerController creates and registers the TrustManager controller with the manager.
func setupTrustManagerController(mgr ctrl.Manager, apiServerServed bool) error {
	setupLog.Info("setting up controller", "name", trustmanager.ControllerName)
	r, err := trustmanager.New(mgr, apiServerServed)
	if err != nil {
		return fmt.Errorf("failed to create %s reconciler object: %w", trustmanager.ControllerName, err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to create %s controller: %w", trustmanager.ControllerName, err)
	}
	return nil
}

// setupHTTP01ProxyController creates and registers the HTTP01Proxy controller with the manager.
func setupHTTP01ProxyController(mgr ctrl.Manager) error {
	setupLog.Info("setting up controller", "name", http01proxy.ControllerName)
	r, err := http01proxy.New(mgr)
	if err != nil {
		return fmt.Errorf("failed to create %s reconciler object: %w", http01proxy.ControllerName, err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to create %s controller: %w", http01proxy.ControllerName, err)
	}
	return nil
}

// setupApproverPolicyManagerController registers the approver-policy controller.
func setupApproverPolicyManagerController(mgr ctrl.Manager) error {
	setupLog.Info("setting up controller", "name", approverpolicy.ControllerName)
	r, err := approverpolicy.New(mgr)
	if err != nil {
		return fmt.Errorf("failed to create %s reconciler object: %w", approverpolicy.ControllerName, err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("failed to create %s controller: %w", approverpolicy.ControllerName, err)
	}
	return nil
}

// newUnifiedCacheBuilder creates a cache builder that combines cache configurations
// for all enabled controllers into a single unified cache.
func newUnifiedCacheBuilder(config ControllerConfig) cache.NewCacheFunc {
	return func(restConfig *rest.Config, opts cache.Options) (cache.Cache, error) {
		objectList, err := buildCacheObjectList(config)
		if err != nil {
			return nil, err
		}
		opts.ByObject = objectList
		return cache.New(restConfig, opts)
	}
}

// buildCacheObjectList creates the cache configuration with label selectors
// for managed resources based on enabled controllers.
// All controllers use common.ManagedResourceLabelKey as the label key.
func buildCacheObjectList(config ControllerConfig) (map[client.Object]cache.ByObject, error) {
	objectList := make(map[client.Object]cache.ByObject)

	if config.EnableIstioCSR {
		if err := addControllerCacheConfig(objectList, istiocsr.RequestEnqueueLabelValue, istioCSRManagedResources); err != nil {
			return nil, fmt.Errorf("failed to configure IstioCSR cache: %w", err)
		}
		// Informers for the admission policy types start only when the API is served;
		// otherwise the cache would fail to sync. Opt-out env vars that disable installing
		// a policy still need these informers so the controllers can delete managed objects.
		if config.IstioCSRAdmissionPolicy.APIAvailable {
			if err := addControllerCacheConfig(objectList, istiocsr.RequestEnqueueLabelValue, istioCSRAdmissionPolicyResources); err != nil {
				return nil, fmt.Errorf("failed to configure IstioCSR admission policy cache: %w", err)
			}
		}
		// IstioCSR CR - no label filter needed
		objectList[&v1alpha1.IstioCSR{}] = cache.ByObject{}
	}

	if config.EnableTrustManager {
		if err := addControllerCacheConfig(objectList, trustmanager.RequestEnqueueLabelValue, trustManagerManagedResources); err != nil {
			return nil, fmt.Errorf("failed to configure TrustManager cache: %w", err)
		}
		// TrustManager CR - no label filter needed
		objectList[&v1alpha1.TrustManager{}] = cache.ByObject{}
		// Cluster APIServer is unlabelled; a dedicated informer keeps TLS
		// profile/adherence Gets aligned with the controller watch.
		// Skip it when discovery does not serve the kind. Putting it in
		// ByObject makes cache construction REST-map the type, which fails
		// on MicroShift before the manager starts.
		if config.APIServerServed {
			objectList[&configv1.APIServer{}] = cache.ByObject{}
		}
	}

	if config.EnableHTTP01Proxy {
		objectList[&v1alpha1.HTTP01Proxy{}] = cache.ByObject{}
	}
	if config.EnableApproverPolicyManager {
		if err := addControllerCacheConfig(objectList, approverpolicy.RequestEnqueueLabelValue, approverPolicyManagedResources); err != nil {
			return nil, fmt.Errorf("failed to configure ApproverPolicyManager cache: %w", err)
		}
		objectList[&v1alpha1.ApproverPolicyManager{}] = cache.ByObject{}
	}

	return objectList, nil
}

// addControllerCacheConfig adds cache configuration for a controller's managed resources.
// All controllers use common.ManagedResourceLabelKey as the label key.
// If a resource type already exists (from another controller), the label selector is updated
// to use the 'In' operator to match resources from either controller.
func addControllerCacheConfig(objectList map[client.Object]cache.ByObject, labelValue string, resources []client.Object) error {
	labelKey := common.ManagedResourceLabelKey

	for _, res := range resources {
		resType := fmt.Sprintf("%T", res)

		if existingKey, existing, found := findExistingCacheEntry(objectList, res); found {
			// Resource already configured by another controller
			// Merge label values using 'In' operator: app in (value1, value2)
			existingReqs, _ := existing.Label.Requirements()
			var existingValues []string
			for _, req := range existingReqs {
				if req.Key() == labelKey {
					existingValues = req.Values().List()
					break
				}
			}

			// Create new requirement with both values
			mergedValues := append(existingValues, labelValue)
			mergedReq, err := labels.NewRequirement(labelKey, selection.In, mergedValues)
			if err != nil {
				return fmt.Errorf("failed to create merged label requirement for key %q with values %v: %w", labelKey, mergedValues, err)
			}
			objectList[existingKey] = cache.ByObject{Label: labels.NewSelector().Add(*mergedReq)}
			setupLog.V(4).Info("merged label selector for shared resource", "type", resType, "values", mergedValues)
		} else {
			// First controller to configure this resource
			labelReq, err := labels.NewRequirement(labelKey, selection.Equals, []string{labelValue})
			if err != nil {
				return fmt.Errorf("failed to create label requirement for key %q with value %q: %w", labelKey, labelValue, err)
			}
			objectList[res] = cache.ByObject{Label: labels.NewSelector().Add(*labelReq)}
		}
	}
	return nil
}

// findExistingCacheEntry looks up an entry in the cache object map by Go type
// rather than pointer identity, since map[client.Object] uses interface comparison
// which compares pointers, not types.
func findExistingCacheEntry(objectList map[client.Object]cache.ByObject, target client.Object) (client.Object, cache.ByObject, bool) {
	targetType := reflect.TypeOf(target)
	for key, val := range objectList {
		if reflect.TypeOf(key) == targetType {
			return key, val, true
		}
	}
	return nil, cache.ByObject{}, false
}

// Start starts the unified controller manager synchronously until ctx is cancelled.
func (mgr *Manager) Start(ctx context.Context) error {
	return mgr.manager.Start(ctx)
}
