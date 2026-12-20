package operator

import (
	"context"
	"fmt"
	"os"
	"time"

	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"

	configv1 "github.com/openshift/api/config/v1"
	configv1client "github.com/openshift/client-go/config/clientset/versioned"
	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	consoleclient "github.com/openshift/client-go/console/clientset/versioned"
	"github.com/openshift/library-go/pkg/controller/controllercmd"
	"github.com/openshift/library-go/pkg/operator/resource/resourceapply"
	"github.com/openshift/library-go/pkg/operator/status"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	v1alpha1 "github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/certmanager"
	"github.com/openshift/cert-manager-operator/pkg/features"
	certmanoperatorclient "github.com/openshift/cert-manager-operator/pkg/operator/clientset/versioned"
	certmanoperatorinformers "github.com/openshift/cert-manager-operator/pkg/operator/informers/externalversions"
	"github.com/openshift/cert-manager-operator/pkg/operator/operatorclient"
	"github.com/openshift/cert-manager-operator/pkg/operator/utils"
	"github.com/openshift/cert-manager-operator/pkg/tlsprofile"
)

const (
	resyncInterval = 10 * time.Minute
)

// apiServerGVR is apiservers.config.openshift.io, the cluster object that
// carries the TLS security profile. MicroShift does not serve this resource.
var apiServerGVR = configv1.GroupVersion.WithResource("apiservers")

// TrustedCAConfigMapName is the trusted ca configmap name
// provided as a runtime arg.
var TrustedCAConfigMapName string

// CloudCredentialSecret is the name of the cloud secret to be
// used in ambient credentials mode, and is provided as a runtime arg.
var CloudCredentialSecret string

// UnsupportedAddonFeatures is the user-specific list of unsupported addon features
// that the operator optionally enables, and is provided as a runtime arg.
var UnsupportedAddonFeatures string

// OperatorTLSWatch is the cluster TLS profile applied (or deliberately skipped)
// on the operator metrics server at process start.
//
// Enabled means the HTTPS metrics server was configured and a baseline was
// captured. That includes the default-TLS path when the APIServer object is
// missing or the kind is not served. It is not the watch gate: an OpenShift
// cluster with a missing object still needs the watch, while MicroShift
// (kind not served) must not register one. startTLSSecurityProfileWatcher
// uses discovery (Applicable) for that decision.
type OperatorTLSWatch struct {
	Resolved tlsprofile.ResolvedProfile
	Enabled  bool
}

// RunOperator starts the cert-manager controllers and restarts the process when the honored cluster TLS profile changes, or when whether that profile is honored changes.
func RunOperator(ctx context.Context, cc *controllercmd.ControllerContext, tlsWatch OperatorTLSWatch) error {
	// Set controller-runtime logger before any ctrl.Log usage (e.g. NewControllerManager).
	// Uses klog so --v flag controls verbosity for both library-go and controller-runtime.
	ctrl.SetLogger(klog.NewKlogr())

	kubeClient, err := kubernetes.NewForConfig(cc.ProtoKubeConfig)
	if err != nil {
		return err
	}

	certManagerOperatorClient, err := certmanoperatorclient.NewForConfig(cc.KubeConfig)
	if err != nil {
		return err
	}

	apiExtensionsClient, err := apiextensionsclient.NewForConfig(cc.KubeConfig)
	if err != nil {
		return err
	}

	certManagerInformers := certmanoperatorinformers.NewSharedInformerFactory(certManagerOperatorClient, resyncInterval)

	operatorClient := &operatorclient.OperatorClient{
		Informers: certManagerInformers,
		Client:    certManagerOperatorClient.OperatorV1alpha1(),
		Clock:     cc.Clock,
	}

	// perform version changes to the version getter prior to tying it up in the status controller
	// via change-notification channel so that it only updates operator version in status once
	// either of the workloads syncs.
	versionRecorder := status.NewVersionGetter()
	versionRecorder.SetVersion("operator", status.VersionForOperatorFromEnv())

	kubeInformersForNamespaces := v1helpers.NewKubeInformersForNamespaces(kubeClient,
		"",
		"kube-system",
		operatorclient.TargetNamespace,
	)

	configClient, err := configv1client.NewForConfig(cc.KubeConfig)
	if err != nil {
		return err
	}

	infraGVR := configv1.GroupVersion.WithResource("infrastructures")
	optInfraInformer, err := utils.InitInformerIfAvailable(
		utils.NewResourceDiscoverer(infraGVR, configClient.Discovery()),
		func() configinformers.SharedInformerFactory {
			return configinformers.NewSharedInformerFactory(configClient, resyncInterval)
		},
	)
	if err != nil {
		return fmt.Errorf("failed to discover Infrastructure presence: %w", err)
	}

	optAPIServerInformer, err := utils.InitInformerIfAvailable(
		utils.NewResourceDiscoverer(apiServerGVR, configClient.Discovery()),
		func() configinformers.SharedInformerFactory {
			return configinformers.NewSharedInformerFactory(configClient, resyncInterval)
		},
	)
	if err != nil {
		return fmt.Errorf("failed to discover APIServer presence: %w", err)
	}

	if err := startTLSSecurityProfileWatcher(*optAPIServerInformer, tlsWatch); err != nil {
		return err
	}

	consoleDiscoverer := utils.NewResourceDiscoverer(certmanager.ConsoleYAMLSampleGVR, configClient.Discovery())
	consoleAvailable, err := consoleDiscoverer.Discover()
	if err != nil {
		return fmt.Errorf("failed to discover Console CRD presence: %w", err)
	}

	var consoleClient consoleclient.Interface
	if consoleAvailable {
		consoleClient, err = consoleclient.NewForConfig(cc.KubeConfig)
		if err != nil {
			return err
		}
	}

	certManagerControllerSet := certmanager.NewCertManagerControllerSet(
		kubeClient,
		kubeInformersForNamespaces,
		kubeInformersForNamespaces.InformersFor(operatorclient.TargetNamespace),
		certmanager.ClusterConfigInformers{
			Infrastructure: *optInfraInformer,
			APIServer:      *optAPIServerInformer,
		},
		operatorClient,
		certManagerInformers,
		certManagerOperatorClient.OperatorV1alpha1(),
		resourceapply.NewKubeClientHolder(kubeClient).WithAPIExtensionsClient(apiExtensionsClient),
		consoleClient,
		cc.EventRecorder,
		status.VersionForOperandFromEnv(),
		versionRecorder,
		TrustedCAConfigMapName,
		CloudCredentialSecret,
	)
	controllersToStart := certManagerControllerSet.ToArray()

	defaultCertManagerController := certmanager.NewDefaultCertManagerController(
		operatorClient,
		certManagerOperatorClient.OperatorV1alpha1(),
		cc.EventRecorder,
	)

	controllersToStart = append(controllersToStart, defaultCertManagerController)

	for _, informer := range []interface{ Start(<-chan struct{}) }{
		certManagerInformers,
		kubeInformersForNamespaces,
	} {
		informer.Start(ctx.Done())
	}

	// only start the informer if Infrastructure is found applicable
	if optInfraInformer.Applicable() {
		(*optInfraInformer.InformerFactory).Start(ctx.Done())
	}
	if optAPIServerInformer.Applicable() {
		(*optAPIServerInformer.InformerFactory).Start(ctx.Done())
	}

	for _, controller := range controllersToStart {
		go controller.Run(ctx, 1)
	}

	if err := setupFeatureGates(); err != nil {
		return err
	}
	controllerConfig := newOperatorControllerConfig(*optAPIServerInformer)
	if controllerConfig.EnableIstioCSR {
		controllerConfig.IstioCSRAdmissionPolicy, err = resolveIstioCSRAdmissionPolicyConfig(kubeClient.Discovery(), os.LookupEnv)
		if err != nil {
			return fmt.Errorf("failed to resolve IstioCSR admission policy configuration: %w", err)
		}
	}
	if controllerConfig.enabled() {
		// Create unified manager for all enabled operand controllers
		manager, err := NewControllerManager(controllerConfig)
		if err != nil {
			return fmt.Errorf("failed to create unified controller manager: %w", err)
		}

		go func() {
			if err := manager.Start(ctx); err != nil {
				ctrl.Log.Error(err, "failed to start unified controller manager")
			}
		}()
	}

	<-ctx.Done()
	return nil
}

// startTLSSecurityProfileWatcher restarts the process when the honored cluster
// TLS profile changes, or when whether that profile is honored changes. The
// metrics HTTPS server is configured only at process start, so it cannot pick
// up either change in place. A profile edit that stays on Legacy does not restart.
func startTLSSecurityProfileWatcher(optAPIServerInformer utils.OptionalInformer[configinformers.SharedInformerFactory], tlsWatch OperatorTLSWatch) error {
	if !tlsWatch.Enabled {
		return nil
	}
	if !optAPIServerInformer.Applicable() {
		// Kind is not served. Do not register a watch that cannot list.
		// newControllerManager logs this skip once at manager setup.
		return nil
	}

	tlsWatcher := &tlsprofile.SecurityProfileWatcher{
		InitialTLSProfileSpec:     tlsWatch.Resolved.Spec,
		InitialTLSAdherencePolicy: tlsWatch.Resolved.Adherence,
		InitialUnresolvable:       tlsWatch.Resolved.Unresolvable,
		OnChange: func() {
			// HTTPS cannot be reconfigured in place. RequestShutdown follows the
			// SIGTERM path already wired in the start command; os.Exit(0) is only
			// a fallback if that signal handler is missing.
			klog.Info("TLS security profile or adherence changed; requesting graceful operator restart")
			if !apiserver.RequestShutdown() {
				klog.Warning("failed to request a graceful shutdown, exiting directly")
				os.Exit(0)
			}
		},
	}
	factory := *optAPIServerInformer.InformerFactory
	if err := tlsWatcher.Start(factory.Config().V1().APIServers()); err != nil {
		return fmt.Errorf("failed to start TLS security profile watcher: %w", err)
	}
	return nil
}

// newOperatorControllerConfig copies the single APIServer discovery result
// into ControllerConfig. Applicable false (MicroShift) fail-closes the
// cache entry and watches.
func newOperatorControllerConfig(optAPIServerInformer utils.OptionalInformer[configinformers.SharedInformerFactory]) ControllerConfig {
	return ControllerConfig{
		EnableIstioCSR:              features.IsIstioCSRFeatureGateEnabled(),
		EnableTrustManager:          features.IsTrustManagerFeatureGateEnabled(),
		EnableHTTP01Proxy:           features.DefaultFeatureGate.Enabled(v1alpha1.FeatureHTTP01Proxy),
		EnableApproverPolicyManager: features.IsApproverPolicyManagerFeatureGateEnabled(),
		APIServerServed:             optAPIServerInformer.Applicable(),
	}
}

// setupFeatureGates applies operator feature flags from UnsupportedAddonFeatures
// (--unsupported-addon-features). Optional controllers are gated only by those internal
// flags; cluster FeatureSet is not consulted. Returns an error only for invalid addon
// feature syntax.
func setupFeatureGates() error {
	if err := features.SetupWithFlagValue(UnsupportedAddonFeatures); err != nil {
		return fmt.Errorf("failed to parse addon features: %w", err)
	}
	return nil
}
