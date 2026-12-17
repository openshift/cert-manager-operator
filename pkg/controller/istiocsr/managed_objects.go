package istiocsr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/pkg/controller/common"
)

// objectReader reads objects directly from the API server. The operator cache only holds
// objects with the managed-resource label, so a named read through objectReader is used to
// confirm that an object the cache does not return is really absent.
type objectReader interface {
	Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
}

// isOperatorManaged reports whether obj carries the managed-resource label the IstioCSR
// controllers set on the objects they own.
func isOperatorManaged(obj client.Object) bool {
	return obj.GetLabels()[common.ManagedResourceLabelKey] == RequestEnqueueLabelValue
}

// readDirect reads key into obj with reader and reports whether it exists.
func readDirect(ctx context.Context, reader objectReader, key client.ObjectKey, obj client.Object) (bool, error) {
	if err := reader.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// lookupObject reads key into obj from the cache and, when the cache reports it absent,
// confirms the absence with a direct named read.
func lookupObject(ctx context.Context, cached common.CtrlClient, reader objectReader, key client.ObjectKey, obj client.Object) (bool, error) {
	exists, err := cached.Exists(ctx, key, obj)
	if err != nil || exists {
		return exists, err
	}
	return readDirect(ctx, reader, key, obj)
}

// unmanagedObjectError reports an object with the name of a managed object that does not carry
// the managed-resource label. The object is left unchanged; reconciliation is retried so the
// error stays visible until the object is removed or labeled.
func unmanagedObjectError(kind, name string) error {
	return common.NewRetryRequiredError(
		fmt.Errorf("%s %s exists without the %s=%s label", kind, name, common.ManagedResourceLabelKey, RequestEnqueueLabelValue),
		"not changing %s %s that is not managed by the operator", kind, name)
}

// labelsContain reports whether every key in want has the same value in have.
func labelsContain(have, want map[string]string) bool {
	for key, value := range want {
		if actual, ok := have[key]; !ok || actual != value {
			return false
		}
	}
	return true
}

// mergeLabels returns existing with the keys from desired added or overwritten.
func mergeLabels(existing, desired map[string]string) map[string]string {
	merged := make(map[string]string, len(existing)+len(desired))
	maps.Copy(merged, existing)
	maps.Copy(merged, desired)
	return merged
}

// maxJoinedErrors bounds how many errors joinReconcileErrors includes in full, so the combined
// message stays well within the size of a status condition message.
const maxJoinedErrors = 5

// joinReconcileErrors combines the non-nil errors. With more than one error the result is
// retried unless every error is irrecoverable. Only the first maxJoinedErrors errors are
// included in full; the rest are counted.
func joinReconcileErrors(errs ...error) error {
	var nonNil []error
	for _, err := range errs {
		if err != nil {
			nonNil = append(nonNil, err)
		}
	}
	switch len(nonNil) {
	case 0:
		return nil
	case 1:
		return nonNil[0]
	}
	shown := nonNil
	if len(shown) > maxJoinedErrors {
		shown = append(shown[:maxJoinedErrors:maxJoinedErrors], fmt.Errorf("and %d more errors", len(nonNil)-maxJoinedErrors))
	}
	joined := errors.Join(shown...)
	for _, err := range nonNil {
		if !common.IsIrrecoverableError(err) {
			return common.NewRetryRequiredError(joined, "%d errors occurred", len(nonNil))
		}
	}
	return common.NewIrrecoverableError(joined, "%d errors occurred", len(nonNil))
}

// displayName returns namespace/name for namespaced objects and name otherwise.
func displayName(obj client.Object) string {
	if obj.GetNamespace() != "" {
		return obj.GetNamespace() + "/" + obj.GetName()
	}
	return obj.GetName()
}

// newObjectLike returns an empty object of the same type as obj.
func newObjectLike(obj client.Object) client.Object {
	empty, ok := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(client.Object)
	if !ok {
		panic(fmt.Sprintf("unsupported object type %T", obj))
	}
	return empty
}

// createOrUpdateObject creates desired when it does not exist and updates it when
// hasObjectChanged reports drift, and reports whether it created or updated the object.
// fetched must be an empty object of the same type as desired.
//
// The cache only returns labeled objects, so an apparent absence is confirmed with a direct
// named read, and a create that races with another writer falls back to an update. Objects
// with the same name that lack the managed-resource label are reported and left unchanged.
// RoleBinding.RoleRef is immutable, so a managed RoleBinding with a different roleRef is
// deleted, guarded by its UID and resourceVersion, and created again.
func (r *Reconciler) createOrUpdateObject(desired, fetched client.Object, kind string) (bool, error) {
	name := displayName(desired)
	exist, err := lookupObject(r.ctx, r.CtrlClient, r.apiReader, client.ObjectKeyFromObject(desired), fetched)
	if err != nil {
		return false, common.FromClientError(err, "failed to check %s %s resource already exists", name, kind)
	}
	if exist && !isOperatorManaged(fetched) {
		return false, unmanagedObjectError(kind, name)
	}
	if exist && roleBindingRefChanged(desired, fetched) {
		preconditions := client.Preconditions{UID: ptr.To(fetched.GetUID()), ResourceVersion: ptr.To(fetched.GetResourceVersion())}
		if err := r.Delete(r.ctx, fetched, preconditions); err != nil && !apierrors.IsNotFound(err) {
			return false, common.FromClientError(err, "failed to delete %s %s to replace roleRef", name, kind)
		}
		exist = false
	}
	if !exist {
		err := r.Create(r.ctx, desired)
		if err == nil {
			r.log.V(1).Info("created resource", "kind", kind, "name", name)
			return true, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return false, common.FromClientError(err, "failed to create %s %s resource", name, kind)
		}
		r.log.V(1).Info("resource was created concurrently, reconciling the existing object", "kind", kind, "name", name)
	} else if !hasObjectChanged(desired, fetched) {
		r.log.V(4).Info("resource already exists and is in expected state", "kind", kind, "name", name)
		return false, nil
	}
	return r.updateManagedObject(desired, kind, name)
}

// updateManagedObject replaces the live object, including its labels and annotations, with
// desired, following the IstioCSR controller's create-and-update convention. It reads the
// object directly before every attempt so a conflict is retried against the latest version,
// and reports whether it updated. A RoleBinding whose immutable roleRef differs, or an object
// that is being deleted, is retried in a later reconcile instead of being updated.
func (r *Reconciler) updateManagedObject(desired client.Object, kind, name string) (bool, error) {
	updated := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := newObjectLike(desired)
		if err := r.apiReader.Get(r.ctx, client.ObjectKeyFromObject(desired), current); err != nil {
			return err
		}
		if !isOperatorManaged(current) {
			return unmanagedObjectError(kind, name)
		}
		if !current.GetDeletionTimestamp().IsZero() || roleBindingRefChanged(desired, current) {
			return common.NewRetryRequiredError(fmt.Errorf("%s %s was replaced concurrently", kind, name),
				"waiting to reconcile %s %s", kind, name)
		}
		if !hasObjectChanged(desired, current) {
			return nil
		}
		desired.SetResourceVersion(current.GetResourceVersion())
		if err := r.Update(r.ctx, desired); err != nil {
			return err
		}
		updated = true
		return nil
	})
	if err != nil {
		if common.IsRetryRequiredError(err) {
			return false, err
		}
		return false, common.FromClientError(err, "failed to update %s %s resource", name, kind)
	}
	if updated {
		r.log.V(1).Info("resource reconciled back to desired state", "kind", kind, "name", name)
	}
	return updated, nil
}
