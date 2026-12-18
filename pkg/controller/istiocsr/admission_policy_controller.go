package istiocsr

import (
	"context"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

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
// create/update admission policy and ConfigMap-create policy opt-out cleanup.
const AdmissionPolicyControllerName = istiocsrCommonName + "-admission-policy-controller"

// AdmissionPolicyReconciler keeps the IstioCSR create/update ValidatingAdmissionPolicy and its
// binding in the desired state. The policy is cluster-wide and must exist before any IstioCSR
// is created, so it is managed outside the IstioCSR reconcile loop. When the write policy is
// turned off with DisableIstioCSRWritePolicyEnvVarName, or the ConfigMap create policy is
// turned off with DisableIstioCSRConfigMapCreatePolicyEnvVarName, the reconciler removes the
// corresponding operator-managed objects (including when no IstioCSR exists).
type AdmissionPolicyReconciler struct {
	common.CtrlClient

	log    logr.Logger
	config AdmissionPolicyConfig
	// apiReader reads objects directly from the API server, bypassing the label-filtered cache.
	apiReader objectReader
}

// NewAdmissionPolicyReconciler returns a reconciler for IstioCSR admission policy opt-outs and
// the IstioCSR create/update policy.
func NewAdmissionPolicyReconciler(mgr ctrl.Manager, config AdmissionPolicyConfig) (*AdmissionPolicyReconciler, error) {
	c, err := common.NewClient(mgr)
	if err != nil {
		return nil, err
	}
	return &AdmissionPolicyReconciler{
		CtrlClient: c,
		log:        ctrl.Log.WithName(AdmissionPolicyControllerName),
		config:     config,
		apiReader:  mgr.GetAPIReader(),
	}, nil
}

// SetupWithManager registers the reconciler. A one-time event reconciles when the manager
// starts. Watches on both managed policy names restore the write policy after drift or remove
// the ConfigMap create policy when that opt-out is set.
func (r *AdmissionPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	requests := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Name: IstioCSRWritePolicyName}},
		{NamespacedName: types.NamespacedName{Name: ConfigMapCreatePolicyName}},
	}
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return requests
	})
	policyObjects := builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
		name := obj.GetName()
		return name == IstioCSRWritePolicyName || name == ConfigMapCreatePolicyName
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

// Reconcile applies or removes the IstioCSR create/update policy, and removes the ConfigMap
// create policy when that opt-out is set.
func (r *AdmissionPolicyReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if err := r.reconcileWritePolicy(ctx); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.reconcileConfigMapCreatePolicyOptOut(ctx)
}

func (r *AdmissionPolicyReconciler) reconcileWritePolicy(ctx context.Context) error {
	if r.config.WritePolicyDisabled {
		r.log.V(1).Info("IstioCSR create/update admission policy is disabled, removing operator-managed policy objects",
			"envVar", DisableIstioCSRWritePolicyEnvVarName)
		return r.removePolicyObjects(ctx, IstioCSRWritePolicyName)
	}
	return r.applyWritePolicy(ctx)
}

// reconcileConfigMapCreatePolicyOptOut removes the ConfigMap create policy when disabled.
// When enabled, the IstioCSR reconciler owns create/update because the match condition needs
// the processed IstioCSR service account.
func (r *AdmissionPolicyReconciler) reconcileConfigMapCreatePolicyOptOut(ctx context.Context) error {
	if !r.config.ConfigMapCreatePolicyDisabled {
		return nil
	}
	r.log.V(1).Info("ConfigMap create admission policy is disabled, removing operator-managed policy objects",
		"envVar", DisableIstioCSRConfigMapCreatePolicyEnvVarName)
	return r.removePolicyObjects(ctx, ConfigMapCreatePolicyName)
}

func (r *AdmissionPolicyReconciler) applyWritePolicy(ctx context.Context) error {
	if err := ensureWritePolicyObject(ctx, r, istioCSRWritePolicyObject(r.config.OperatorUsername),
		func() *admissionregistrationv1.ValidatingAdmissionPolicy {
			return &admissionregistrationv1.ValidatingAdmissionPolicy{}
		},
		validatingAdmissionPolicyKind, admissionPolicySpecModified,
		func(dst, src *admissionregistrationv1.ValidatingAdmissionPolicy) { dst.Spec = *src.Spec.DeepCopy() }); err != nil {
		return err
	}
	// The binding references the policy by name, so it is reconciled after the policy.
	return ensureWritePolicyObject(ctx, r, istioCSRWritePolicyBindingObject(),
		func() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
			return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		},
		validatingAdmissionPolicyBindingKind, admissionPolicyBindingSpecModified,
		func(dst, src *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
			dst.Spec = *src.Spec.DeepCopy()
		})
}

// ensureWritePolicyObject creates desired when it does not exist. When the live object's spec
// differs, or labels the operator sets are missing, it replaces the whole spec with an update
// so entries added by other writers are removed as well; a server-side apply would keep list
// entries owned by another field manager. Other metadata on the live object is kept. Each
// update attempt reads the object directly, so a conflict is retried against the latest
// version. An object with the same name that lacks the managed-resource label is reported and
// left unchanged.
func ensureWritePolicyObject[T client.Object](ctx context.Context, r *AdmissionPolicyReconciler, desired T, newObject func() T, kind string,
	specModified func(desired, existing T) bool, setSpec func(dst, src T)) error {
	key := client.ObjectKeyFromObject(desired)
	inSync := func(existing T) bool {
		return !specModified(desired, existing) && labelsContain(existing.GetLabels(), desired.GetLabels())
	}

	existing := newObject()
	exists, err := lookupObject(ctx, r.CtrlClient, r.apiReader, key, existing)
	if err != nil {
		return common.FromClientError(err, "failed to check if %s %q exists", kind, key.Name)
	}
	switch {
	case !exists:
		err := r.Create(ctx, desired)
		if err == nil {
			r.log.V(1).Info("created object", "kind", kind, "name", key.Name)
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return common.FromClientError(err, "failed to create %s %q", kind, key.Name)
		}
		r.log.V(1).Info("object was created concurrently, reconciling the existing object", "kind", kind, "name", key.Name)
	case !isOperatorManaged(existing):
		return unmanagedObjectError(kind, key.Name)
	case inSync(existing):
		return nil
	}

	updated := false
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := newObject()
		if err := r.apiReader.Get(ctx, key, current); err != nil {
			return err
		}
		if !isOperatorManaged(current) {
			return unmanagedObjectError(kind, key.Name)
		}
		if inSync(current) {
			return nil
		}
		setSpec(current, desired)
		current.SetLabels(mergeLabels(current.GetLabels(), desired.GetLabels()))
		if err := r.Update(ctx, current); err != nil {
			return err
		}
		updated = true
		return nil
	})
	if err != nil {
		if common.IsRetryRequiredError(err) {
			return err
		}
		return common.FromClientError(err, "failed to restore %s %q", kind, key.Name)
	}
	if updated {
		r.log.V(1).Info("restored object to desired state", "kind", kind, "name", key.Name)
	}
	return nil
}

// removePolicyObjects deletes the binding first so the policy stops being enforced, then the
// policy. The operator cache holds only objects with the managed-resource label, so objects
// with the same name that lack it are not seen and are left in place; the label is checked
// again before deleting.
func (r *AdmissionPolicyReconciler) removePolicyObjects(ctx context.Context, name string) error {
	if err := r.deleteManagedObject(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, validatingAdmissionPolicyBindingKind, name); err != nil {
		return err
	}
	return r.deleteManagedObject(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{}, validatingAdmissionPolicyKind, name)
}

func (r *AdmissionPolicyReconciler) deleteManagedObject(ctx context.Context, obj client.Object, kind, name string) error {
	key := client.ObjectKey{Name: name}
	exists, err := r.Exists(ctx, key, obj)
	if err != nil {
		return common.FromClientError(err, "failed to check if %s %q exists", kind, key.Name)
	}
	if !exists {
		return nil
	}
	if !isOperatorManaged(obj) {
		r.log.Info("not deleting object that is not managed by the operator", "kind", kind, "name", key.Name)
		return nil
	}
	var opts []client.DeleteOption
	uid := obj.GetUID()
	rv := obj.GetResourceVersion()
	if uid != "" || rv != "" {
		preconditions := client.Preconditions{}
		if uid != "" {
			preconditions.UID = ptr.To(uid)
		}
		if rv != "" {
			preconditions.ResourceVersion = ptr.To(rv)
		}
		opts = append(opts, preconditions)
	}
	if err := r.Delete(ctx, obj, opts...); err != nil && !apierrors.IsNotFound(err) {
		// A conflict means the object changed after the Exists read; requeue so ownership is
		// checked again against the live object.
		return common.FromClientError(err, "failed to delete %s %q", kind, key.Name)
	}
	r.log.V(1).Info("deleted object", "kind", kind, "name", key.Name)
	return nil
}
