package istiocsr

import (
	"context"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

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
// create/update admission policy and removes the ConfigMap create policy when it is disabled.
const AdmissionPolicyControllerName = istiocsrCommonName + "-admission-policy-controller"

// AdmissionPolicyReconciler keeps the IstioCSR create/update ValidatingAdmissionPolicy and its
// binding in the desired state. The policy is cluster-wide and must exist before any IstioCSR
// is created, so it is managed outside the IstioCSR reconcile loop. When the policy is turned
// off with DisableIstioCSRWritePolicyEnvVarName, the reconciler removes the operator-managed
// policy and binding instead.
//
// The ConfigMap create policy is installed by the IstioCSR reconcile loop, which needs the
// IstioCSR namespace. When that policy is turned off with
// DisableConfigMapCreatePolicyEnvVarName, this reconciler removes the operator-managed
// ConfigMap policy and binding, so they are removed even when no IstioCSR is reconciled.
type AdmissionPolicyReconciler struct {
	common.CtrlClient

	log    logr.Logger
	config AdmissionPolicyConfig
	// apiReader reads objects directly from the API server, bypassing the label-filtered cache.
	apiReader objectReader
}

// NewAdmissionPolicyReconciler returns a reconciler for the IstioCSR create/update policy that
// also removes the operator-managed ConfigMap create policy when it is disabled.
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

// SetupWithManager registers the reconciler. A one-time event reconciles the policy when the
// manager starts. Watches on the policy and binding restore them after drift or deletion. The
// cache holds only objects with the managed-resource label, so an object that loses the label
// is observed as deleted and reconciled again, and the reconciler reads it directly.
func (r *AdmissionPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	request := reconcile.Request{NamespacedName: types.NamespacedName{Name: IstioCSRWritePolicyName}}
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{request}
	})
	policyObjects := builder.WithPredicates(predicate.NewPredicateFuncs(r.watchedObject))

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

// Reconcile applies or removes the IstioCSR create/update policy and binding, and removes the
// operator-managed ConfigMap create policy and binding while that policy is disabled. The two
// policies are handled independently: a failure for one does not stop the other.
func (r *AdmissionPolicyReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var writePolicyErr error
	if r.config.WritePolicyDisabled {
		r.log.V(1).Info("IstioCSR create/update admission policy is disabled, removing operator-managed policy objects",
			"envVar", DisableIstioCSRWritePolicyEnvVarName)
		writePolicyErr = r.removeManagedPolicy(ctx, IstioCSRWritePolicyName)
	} else {
		writePolicyErr = r.applyWritePolicy(ctx)
	}

	var configMapPolicyErr error
	if r.config.ConfigMapPolicyDisabled {
		r.log.V(1).Info("ConfigMap create admission policy is disabled, removing operator-managed policy objects",
			"envVar", DisableConfigMapCreatePolicyEnvVarName)
		configMapPolicyErr = r.removeManagedPolicy(ctx, ConfigMapCreatePolicyName)
	}
	return ctrl.Result{}, joinReconcileErrors(writePolicyErr, configMapPolicyErr)
}

// watchedObject reports whether events for obj are reconciled: the IstioCSR create/update
// policy and binding always, and the ConfigMap create policy and binding while that policy is
// disabled.
func (r *AdmissionPolicyReconciler) watchedObject(obj client.Object) bool {
	switch obj.GetName() {
	case IstioCSRWritePolicyName:
		return true
	case ConfigMapCreatePolicyName:
		return r.config.ConfigMapPolicyDisabled
	default:
		return false
	}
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
// version.
//
// The IstioCSR create/update policy and binding have a fixed name reserved for them, so an
// existing object with that name is adopted even when it lacks the managed-resource label: it
// is updated in place, not deleted and created again, so the name is never left unenforced.
// An object with any other name that lacks the label is reported and left unchanged.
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
	case inSync(existing):
		return nil
	}

	updated := false
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := newObject()
		if err := r.apiReader.Get(ctx, key, current); err != nil {
			return err
		}
		if inSync(current) {
			return nil
		}
		if !isOperatorManaged(current) {
			if key.Name != IstioCSRWritePolicyName {
				return unmanagedObjectError(kind, key.Name)
			}
			r.log.Info("adopting existing object without the managed-resource label and replacing its spec",
				"kind", kind, "name", key.Name)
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

// removeManagedPolicy deletes the binding named name first so the policy stops being enforced,
// then the policy. The operator cache holds only objects with the managed-resource label, so
// objects with the same name that lack it, including a policy or binding the operator has not
// adopted yet, are not seen and are left in place; the label is checked again before deleting.
func (r *AdmissionPolicyReconciler) removeManagedPolicy(ctx context.Context, name string) error {
	if err := r.deleteManagedObject(ctx, name, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, validatingAdmissionPolicyBindingKind); err != nil {
		return err
	}
	return r.deleteManagedObject(ctx, name, &admissionregistrationv1.ValidatingAdmissionPolicy{}, validatingAdmissionPolicyKind)
}

func (r *AdmissionPolicyReconciler) deleteManagedObject(ctx context.Context, name string, obj client.Object, kind string) error {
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
	// The cached copy can be stale. The preconditions make the API server refuse the delete
	// when the object changed since it was cached, for example when the managed-resource label
	// was just removed, so the decision is made again after the cache catches up.
	var preconditions client.Preconditions
	if uid := obj.GetUID(); uid != "" {
		preconditions.UID = &uid
	}
	if resourceVersion := obj.GetResourceVersion(); resourceVersion != "" {
		preconditions.ResourceVersion = &resourceVersion
	}
	if err := r.Delete(ctx, obj, preconditions); err != nil && !apierrors.IsNotFound(err) {
		return common.FromClientError(err, "failed to delete %s %q", kind, key.Name)
	}
	r.log.V(1).Info("deleted object", "kind", kind, "name", key.Name)
	return nil
}
