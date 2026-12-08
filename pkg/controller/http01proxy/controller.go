package http01proxy

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/go-logr/logr"
	configv1 "github.com/openshift/api/config/v1"

	v1alpha1 "github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/common"
)

// Reconciler reconciles HTTP01Proxy objects and manages the nftables MachineConfig on baremetal clusters.
type Reconciler struct {
	common.CtrlClient

	// mcReader reads the managed MachineConfig directly from the API server.
	// MachineConfigs are deliberately kept out of the manager cache: a cached
	// Get would start a cluster-wide informer over every MachineConfig
	// (including the large rendered-* objects) and would require list/watch
	// on all MachineConfigs, while an uncached Get only needs get on the one
	// object named machineConfigName.
	mcReader client.Reader

	eventRecorder record.EventRecorder
	log           logr.Logger
}

// +kubebuilder:rbac:groups=operator.openshift.io,resources=http01proxies,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=operator.openshift.io,resources=http01proxies/status,verbs=get;update
// +kubebuilder:rbac:groups=operator.openshift.io,resources=http01proxies/finalizers,verbs=update
// +kubebuilder:rbac:groups=config.openshift.io,resources=infrastructures,verbs=get;list;watch
// create cannot be restricted by resourceNames; every other MachineConfig verb is
// scoped to the single MachineConfig this controller owns. list/watch are not
// granted because MachineConfigs are read with an uncached client (see mcReader).
// +kubebuilder:rbac:groups=machineconfiguration.openshift.io,resources=machineconfigs,verbs=create
// +kubebuilder:rbac:groups=machineconfiguration.openshift.io,resources=machineconfigs,resourceNames=98-nftables-crtmgr-http01-dnat,verbs=get;update;delete
// The MachineConfiguration is read once per cleanUp, uncached, to check node
// disruption policies before removing the MachineConfig (see machineConfigRemovalBlocker).
// +kubebuilder:rbac:groups=operator.openshift.io,resources=machineconfigurations,resourceNames=cluster,verbs=get

func New(mgr ctrl.Manager) (*Reconciler, error) {
	c, err := common.NewClient(mgr)
	if err != nil {
		return nil, err
	}
	return &Reconciler{
		CtrlClient:    c,
		mcReader:      mgr.GetAPIReader(),
		eventRecorder: mgr.GetEventRecorderFor(ControllerName),
		log:           ctrl.Log.WithName(ControllerName),
	}, nil
}

// SetupWithManager registers the controller with the manager and sets up watches for HTTP01Proxy and Infrastructure resources.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	infrastructureMapFunc := func(ctx context.Context, obj client.Object) []reconcile.Request {
		if obj.GetName() != infrastructureObjectName {
			return []reconcile.Request{}
		}
		return []reconcile.Request{
			{
				NamespacedName: types.NamespacedName{
					Name: http01proxyObjectName,
				},
			},
		}
	}

	builder := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.HTTP01Proxy{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Named(ControllerName)

	// Only watch Infrastructure if the CRD exists (MicroShift does not serve config.openshift.io).
	if _, err := mgr.GetRESTMapper().RESTMapping(infrastructureGVK.GroupKind(), infrastructureGVK.Version); err == nil {
		builder = builder.Watches(&configv1.Infrastructure{}, handler.EnqueueRequestsFromMapFunc(infrastructureMapFunc))
	} else {
		r.log.V(1).Info("Infrastructure CRD not available, skipping watch")
	}

	return builder.Complete(r)
}

// Reconcile handles a single reconciliation loop for an HTTP01Proxy resource.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.log.V(1).Info("reconciling", "request", req)

	proxy := &v1alpha1.HTTP01Proxy{}
	if err := r.Get(ctx, req.NamespacedName, proxy); err != nil {
		if errors.IsNotFound(err) {
			r.log.V(1).Info("http01proxy object not found, skipping reconciliation", "request", req)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to fetch http01proxy %q during reconciliation: %w", req.NamespacedName, err)
	}

	if !proxy.DeletionTimestamp.IsZero() {
		r.log.V(1).Info("http01proxy is marked for deletion", "name", req.Name)

		if err := r.cleanUp(ctx, proxy); err != nil {
			if isRemovalBlocked(err) {
				// Keep the finalizer and report why in the Ready condition,
				// then check again after defaultRequeueTime.
				if err := r.setCleanUpBlockedCondition(ctx, proxy, err); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{RequeueAfter: defaultRequeueTime}, nil
			}
			return ctrl.Result{}, fmt.Errorf("clean up failed for %q http01proxy deletion: %w", req.NamespacedName, err)
		}

		if err := r.removeFinalizer(ctx, proxy); err != nil {
			return ctrl.Result{}, err
		}

		r.log.V(1).Info("removed finalizer, cleanup complete", "request", req.NamespacedName)
		return ctrl.Result{}, nil
	}

	if err := r.addFinalizer(ctx, proxy); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update %q http01proxy with finalizers: %w", req.NamespacedName, err)
	}

	return r.processReconcileRequest(ctx, proxy, req.NamespacedName)
}

func (r *Reconciler) processReconcileRequest(ctx context.Context, proxy *v1alpha1.HTTP01Proxy, req types.NamespacedName) (ctrl.Result, error) {
	if !common.ContainsAnnotation(proxy, controllerProcessedAnnotation) && len(proxy.Status.Conditions) == 0 {
		r.log.V(1).Info("starting reconciliation of newly created http01proxy", "name", proxy.GetName())
	}

	reconcileErr := r.reconcileHTTP01ProxyDeployment(ctx, proxy)
	if reconcileErr != nil {
		r.log.Error(reconcileErr, "failed to reconcile HTTP01Proxy deployment", "request", req)
	}

	return common.HandleReconcileResult(
		&proxy.Status.ConditionalStatus,
		reconcileErr,
		r.log.WithValues("name", proxy.GetName()),
		func(prependErr error) error {
			return r.updateCondition(ctx, proxy, prependErr)
		},
		defaultRequeueTime,
	)
}

// cleanUp removes the MachineConfig, unless a node disruption policy would
// make the removal degrade the MachineConfigPool. In that case it leaves the
// MachineConfig in place and returns an error wrapping
// errRemovalBlockedByNodeDisruptionPolicy, so the caller retries until the
// admin removes the policy entries.
func (r *Reconciler) cleanUp(ctx context.Context, proxy *v1alpha1.HTTP01Proxy) error {
	r.log.V(1).Info("cleaning up http01proxy resources", "name", proxy.GetName())

	// Only a removal can degrade the pool, so check the policies only when
	// there is a MachineConfig to remove.
	exists, err := r.machineConfigExists(ctx)
	if err != nil {
		return err
	}
	if exists {
		blocker, err := r.machineConfigRemovalBlocker(ctx)
		if err != nil {
			return err
		}
		if blocker != "" {
			r.eventRecorder.Event(proxy, corev1.EventTypeWarning, "CleanUpBlocked", blocker)
			return fmt.Errorf("%w: %s", errRemovalBlockedByNodeDisruptionPolicy, blocker)
		}
	}

	r.eventRecorder.Eventf(proxy, corev1.EventTypeNormal, "CleanUp", "cleaning up resources for http01proxy %s", proxy.GetName())

	if err := r.deleteMachineConfig(ctx); err != nil {
		return fmt.Errorf("failed to delete MachineConfig: %w", err)
	}

	return nil
}
