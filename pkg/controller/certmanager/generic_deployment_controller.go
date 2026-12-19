package certmanager

import (
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"

	configinformers "github.com/openshift/client-go/config/informers/externalversions"
	"github.com/openshift/library-go/pkg/controller/factory"
	"github.com/openshift/library-go/pkg/operator/deploymentcontroller"
	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/openshift/library-go/pkg/operator/resource/resourceread"
	"github.com/openshift/library-go/pkg/operator/status"
	"github.com/openshift/library-go/pkg/operator/v1helpers"

	"github.com/openshift/cert-manager-operator/pkg/controller/common"
	"github.com/openshift/cert-manager-operator/pkg/operator/assets"
	certmanoperatorinformers "github.com/openshift/cert-manager-operator/pkg/operator/informers/externalversions"
	"github.com/openshift/cert-manager-operator/pkg/operator/utils"
)

// ClusterConfigInformers holds optional OpenShift config informers. Each field
// is populated only when discovery serves that resource.
type ClusterConfigInformers struct {
	Infrastructure utils.OptionalInformer[configinformers.SharedInformerFactory]
	APIServer      utils.OptionalInformer[configinformers.SharedInformerFactory]
}

func newGenericDeploymentController(
	controllerName, targetVersion, deploymentFile string,
	operatorClient v1helpers.OperatorClientWithFinalizers,
	certManagerOperatorInformers certmanoperatorinformers.SharedInformerFactory,
	clusterInformers ClusterConfigInformers,
	kubeClient kubernetes.Interface,
	kubeInformersForTargetNamespace informers.SharedInformerFactory,
	eventsRecorder events.Recorder,
	versionRecorder status.VersionGetter,
	trustedCAConfigmapName string,
	cloudCredentialsSecretName string,
) factory.Controller {
	deployment := resourceread.ReadDeploymentV1OrDie(assets.MustAsset(deploymentFile))

	hooks := []deploymentcontroller.DeploymentHookFunc{
		withOperandImageOverrideHook,
		withLogLevel,
		withPodLabelsOverrideHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name, getOverridePodLabelsFor),
		withPodLabelsValidateHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name),
		withContainerArgsOverrideHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name, getOverrideArgsFor),
		withContainerArgsValidateHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name),
		withProxyEnv,
		withContainerEnvOverrideHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name, getOverrideEnvFor),
		withContainerEnvValidateHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name),
		withDeploymentReplicasOverrideHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name, getOverrideReplicasFor),
		withContainerResourcesOverrideHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name, getOverrideResourcesFor),
		withContainerResourcesValidateHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name),
		withPodSchedulingOverrideHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name, getOverrideSchedulingFor),
		withPodSchedulingValidateHook(certManagerOperatorInformers.Operator().V1alpha1().CertManagers(), deployment.Name),
		withCAConfigMap(kubeInformersForTargetNamespace.Core().V1().ConfigMaps(), deployment, trustedCAConfigmapName),
		withSABoundToken,
	}

	informers := []factory.Informer{
		kubeInformersForTargetNamespace.Core().V1().ConfigMaps().Informer(),
		kubeInformersForTargetNamespace.Core().V1().Secrets().Informer(),
	}

	if clusterInformers.Infrastructure.Applicable() {
		infraInformerFactory := (*clusterInformers.Infrastructure.InformerFactory)

		hooks = append(hooks, withCloudCredentials(
			kubeInformersForTargetNamespace.Core().V1().Secrets(),
			infraInformerFactory.Config().V1().Infrastructures(),
			deployment.Name,
			cloudCredentialsSecretName,
		))

		informers = append(informers, infraInformerFactory.Config().V1().Infrastructures().Informer())
	}

	// Gate the APIServer watch on its own discovery. MicroShift serves neither
	// Infrastructure nor APIServer; a cluster that has only one of them must
	// not register the other informer.
	if clusterInformers.APIServer.Applicable() {
		apiServerInformerFactory := (*clusterInformers.APIServer.InformerFactory)
		hooks = append(hooks, common.WithClusterTLSProfileFromAPIServer(apiServerInformerFactory.Config().V1().APIServers()))
		informers = append(informers, apiServerInformerFactory.Config().V1().APIServers().Informer())
	}

	// Enable HTTPS metrics before unsupported overrides so break-glass can still win.
	hooks = append(hooks, withOperandMetricsTLS)

	// unsupportedConfigOverrides must run after cluster TLS so break-glass operand args win.
	hooks = append(hooks, withUnsupportedArgsOverrideHook)

	if deployment.Name == certmanagerControllerDeployment {
		// Keep one writer for the Deployment. Validate the final controller
		// selection after overrides and wait for approval RBAC removal.
		hooks = append(hooks, withAutoApprover(certManagerOperatorInformers, kubeClient))
	}

	return deploymentcontroller.NewDeploymentController(
		controllerName,
		assets.MustAsset(deploymentFile),
		eventsRecorder,
		operatorClient,
		kubeClient,
		kubeInformersForTargetNamespace.Apps().V1().Deployments(),
		informers,
		[]deploymentcontroller.ManifestHookFunc{},
		hooks...,
	)
}
