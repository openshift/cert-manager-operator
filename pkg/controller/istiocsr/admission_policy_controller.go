package istiocsr

import (
	"context"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/go-logr/logr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openshift/cert-manager-operator/pkg/controller/common"
)

// AdmissionPolicyControllerName is the name of the controller that manages the IstioCSR
// create/update admission policy.
const AdmissionPolicyControllerName = istiocsrCommonName + "-admission-policy-controller"

// AdmissionPolicyReconciler keeps the IstioCSR create/update ValidatingAdmissionPolicy and its
// binding in the desired state. The policy is cluster-wide and must exist before any IstioCSR
// is created, so it is managed outside the IstioCSR reconcile loop. When the policy is turned
// off with DisableIstioCSRWritePolicyEnvVarName, the reconciler removes the operator-managed
// policy and binding instead.
type AdmissionPolicyReconciler struct {
	common.CtrlClient

	log    logr.Logger
	config AdmissionPolicyConfig
}

// NewAdmissionPolicyReconciler returns a reconciler for the IstioCSR create/update policy.
func NewAdmissionPolicyReconciler(mgr ctrl.Manager, config AdmissionPolicyConfig) (*AdmissionPolicyReconciler, error) {
	c, err := common.NewClient(mgr)
	if err != nil {
		return nil, err
	}
	return &AdmissionPolicyReconciler{
		CtrlClient: c,
		log:        ctrl.Log.WithName(AdmissionPolicyControllerName),
		config:     config,
	}, nil
}

// SetupWithManager registers the reconciler. A one-time event reconciles the policy when the
// manager starts. Watches on the policy and binding restore them after drift or deletion.
func (r *AdmissionPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: IstioCSRWritePolicyName}}
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{request}
	})
	policyObjects := builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == IstioCSRWritePolicyName
	}))

	startup := make(chan event.GenericEvent, 1)
	startup <- event.GenericEvent{Object: &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: IstioCSRWritePolicyName},
	}}

	return ctrl.NewControllerManagedBy(mgr).
		Named(AdmissionPolicyControllerName).
		WatchesRawSource(source.Channel(startup, enqueue)).
		Watches(&admissionregistrationv1.ValidatingAdmissionPolicy{}, enqueue, policyObjects).
		Watches(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, enqueue, policyObjects).
		Complete(r)
}

// Reconcile applies or removes the IstioCSR create/update policy and binding.
func (r *AdmissionPolicyReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if r.config.WritePolicyDisabled {
		r.log.V(1).Info("IstioCSR create/update admission policy is disabled, removing operator-managed policy objects",
			"envVar", DisableIstioCSRWritePolicyEnvVarName)
		return ctrl.Result{}, r.removeWritePolicy(ctx)
	}
	return ctrl.Result{}, r.applyWritePolicy(ctx)
}

func (r *AdmissionPolicyReconciler) applyWritePolicy(ctx context.Context) error {
	if err := applyIfModified(ctx, r, istioCSRWritePolicyObject(r.config.OperatorUsername),
		&admissionregistrationv1.ValidatingAdmissionPolicy{}, validatingAdmissionPolicyKind, admissionPolicySpecModified); err != nil {
		return err
	}
	// The binding references the policy by name, so it is applied after the policy.
	return applyIfModified(ctx, r, istioCSRWritePolicyBindingObject(),
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, validatingAdmissionPolicyBindingKind, admissionPolicyBindingSpecModified)
}

// applyIfModified applies desired with Server-Side Apply when it does not exist, when
// specModified reports drift against the live object, or when labels it manages changed.
// existing must be an empty object of the same type as desired.
func applyIfModified[T client.Object](ctx context.Context, r *AdmissionPolicyReconciler, desired, existing T, kind string, specModified func(desired, existing T) bool) error {
	exists, err := r.Exists(ctx, client.ObjectKeyFromObject(desired), existing)
	if err != nil {
		return common.FromClientError(err, "failed to check if %s %q exists", kind, desired.GetName())
	}
	if exists && !specModified(desired, existing) && !common.ManagedMetadataModified(desired, existing, admissionPolicyFieldOwner) {
		return nil
	}
	if err := r.Patch(ctx, desired, client.Apply, client.FieldOwner(admissionPolicyFieldOwner), client.ForceOwnership); err != nil {
		return common.FromClientError(err, "failed to apply %s %q", kind, desired.GetName())
	}
	r.log.V(1).Info("applied object", "kind", kind, "name", desired.GetName())
	return nil
}

// removeWritePolicy deletes the binding first so the policy stops being enforced, then the
// policy. The operator cache holds only objects with the managed-resource label, so objects
// with the same name that lack it are not seen and are left in place; the label is checked
// again before deleting.
func (r *AdmissionPolicyReconciler) removeWritePolicy(ctx context.Context) error {
	if err := r.deleteManagedObject(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, validatingAdmissionPolicyBindingKind); err != nil {
		return err
	}
	return r.deleteManagedObject(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{}, validatingAdmissionPolicyKind)
}

func (r *AdmissionPolicyReconciler) deleteManagedObject(ctx context.Context, obj client.Object, kind string) error {
	key := client.ObjectKey{Name: IstioCSRWritePolicyName}
	exists, err := r.Exists(ctx, key, obj)
	if err != nil {
		return common.FromClientError(err, "failed to check if %s %q exists", kind, key.Name)
	}
	if !exists {
		return nil
	}
	if obj.GetLabels()[common.ManagedResourceLabelKey] != RequestEnqueueLabelValue {
		r.log.Info("not deleting object that is not managed by the operator", "kind", kind, "name", key.Name)
		return nil
	}
	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return common.FromClientError(err, "failed to delete %s %q", kind, key.Name)
	}
	r.log.V(1).Info("deleted object", "kind", kind, "name", key.Name)
	return nil
}
