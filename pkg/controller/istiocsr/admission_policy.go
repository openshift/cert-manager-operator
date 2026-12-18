package istiocsr

import (
	"fmt"
	"maps"
	"reflect"
	"strconv"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
)

// The policy names below are also listed in the resourceNames of the admissionregistration
// RBAC marker in controller.go; keep both in sync.
const (
	// IstioCSRWritePolicyName is the name of the ValidatingAdmissionPolicy and its binding that
	// limit IstioCSR create and update requests to cluster administrators.
	IstioCSRWritePolicyName = "cert-manager-istiocsr-cluster-admin-writes"

	// ConfigMapCreatePolicyName is the name of the ValidatingAdmissionPolicy and its binding that
	// limit the ConfigMaps the istio-csr operand service account can create.
	ConfigMapCreatePolicyName = "cert-manager-istio-csr-configmap-create"

	// DisableIstioCSRWritePolicyEnvVarName is the operator environment variable that turns off
	// the IstioCSR create/update admission policy. It can be set on the OLM Subscription with
	// spec.config.env. It does not affect the ConfigMap create policy.
	DisableIstioCSRWritePolicyEnvVarName = "DISABLE_ISTIOCSR_ADMISSION_POLICY"

	// DisableIstioCSRConfigMapCreatePolicyEnvVarName turns off the ConfigMap create admission
	// policy that limits the istio-csr service account to creating istio-ca-root-cert.
	DisableIstioCSRConfigMapCreatePolicyEnvVarName = "DISABLE_ISTIOCSR_CONFIGMAP_CREATE_POLICY"

	// DisableIstioCSRNamespacedRBACEnvVarName turns off namespace-scoped ConfigMap RBAC when
	// istioDataPlaneNamespaceSelector is set. Cluster-wide ConfigMap create stays on the
	// operand ClusterRole.
	DisableIstioCSRNamespacedRBACEnvVarName = "DISABLE_ISTIOCSR_NAMESPACED_RBAC"

	// admissionPolicyFieldOwner is the field manager used when applying the IstioCSR
	// create/update admission policy with Server-Side Apply.
	admissionPolicyFieldOwner = AdmissionPolicyControllerName

	validatingAdmissionPolicyKind        = "validatingadmissionpolicy"
	validatingAdmissionPolicyBindingKind = "validatingadmissionpolicybinding"
)

// AdmissionPolicyConfig holds the admission policy and related IstioCSR opt-out settings
// resolved once at operator startup.
type AdmissionPolicyConfig struct {
	// APIAvailable is true when the cluster serves both validatingadmissionpolicies and
	// validatingadmissionpolicybindings in admissionregistration.k8s.io/v1. No admission policy
	// is installed and no informer is started for these types when it is false.
	APIAvailable bool

	// WritePolicyDisabled is true when DisableIstioCSRWritePolicyEnvVarName is set to a true value.
	WritePolicyDisabled bool

	// ConfigMapCreatePolicyDisabled is true when DisableIstioCSRConfigMapCreatePolicyEnvVarName
	// is set to a true value.
	ConfigMapCreatePolicyDisabled bool

	// NamespacedRBACDisabled is true when DisableIstioCSRNamespacedRBACEnvVarName is set to a
	// true value. The operand still receives --configmap-namespace-selector when the CR sets
	// istioDataPlaneNamespaceSelector; only the RBAC narrowing is skipped.
	NamespacedRBACDisabled bool

	// OperatorUsername is the user name of the operator's own service account. The operator
	// updates IstioCSR objects (finalizer, processed annotation), so the IstioCSR create/update
	// policy does not apply to it.
	OperatorUsername string
}

// WritePolicyDisabledFromEnv reports whether DisableIstioCSRWritePolicyEnvVarName turns off the
// IstioCSR create/update admission policy. An unset or empty value keeps the policy enabled.
// A value strconv.ParseBool cannot parse also keeps the policy enabled, and the parse error
// is returned so the caller can log it.
func WritePolicyDisabledFromEnv(lookupEnv func(string) (string, bool)) (bool, error) {
	return boolEnvDisabled(lookupEnv, DisableIstioCSRWritePolicyEnvVarName)
}

// ConfigMapCreatePolicyDisabledFromEnv reports whether
// DisableIstioCSRConfigMapCreatePolicyEnvVarName turns off the ConfigMap create admission policy.
func ConfigMapCreatePolicyDisabledFromEnv(lookupEnv func(string) (string, bool)) (bool, error) {
	return boolEnvDisabled(lookupEnv, DisableIstioCSRConfigMapCreatePolicyEnvVarName)
}

// NamespacedRBACDisabledFromEnv reports whether DisableIstioCSRNamespacedRBACEnvVarName turns
// off namespace-scoped ConfigMap RBAC.
func NamespacedRBACDisabledFromEnv(lookupEnv func(string) (string, bool)) (bool, error) {
	return boolEnvDisabled(lookupEnv, DisableIstioCSRNamespacedRBACEnvVarName)
}

// boolEnvDisabled reports whether envName is set to a true value. An unset or empty value keeps
// the feature enabled. A value strconv.ParseBool cannot parse also keeps it enabled, and the
// parse error is returned so the caller can log it.
func boolEnvDisabled(lookupEnv func(string) (string, bool), envName string) (bool, error) {
	value, ok := lookupEnv(envName)
	if !ok || value == "" {
		return false, nil
	}
	disabled, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("invalid %s value %q: %w", envName, value, err)
	}
	return disabled, nil
}

// istioCSRWritePolicyObject returns the ValidatingAdmissionPolicy that allows IstioCSR create and
// update requests only from users the API server authorizes for every verb on every resource
// at cluster scope, which is what a cluster-admin ClusterRoleBinding (or system:masters) grants.
// Namespace-scoped bindings, including a RoleBinding to cluster-admin, do not pass the check.
// Requests from operatorUsername are not matched, so the operator can keep managing the
// finalizer and annotations. Status updates use the istiocsrs/status subresource, which the
// policy does not match. Updates to an IstioCSR that is already being deleted are not matched
// when they leave spec unchanged, so finalizers can still be removed (for example by the
// garbage collector during foreground or orphan deletion).
func istioCSRWritePolicyObject(operatorUsername string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	policy := newValidatingAdmissionPolicy(IstioCSRWritePolicyName, controllerDefaultResourceLabels)
	policy.Spec.MatchConstraints.ResourceRules = []admissionregistrationv1.NamedRuleWithOperations{
		namedRule(
			[]admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
			v1alpha1.SchemeGroupVersion.Group, "istiocsrs", admissionregistrationv1.NamespacedScope,
		),
	}
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{
		{
			Name:       "exclude-operator-service-account",
			Expression: fmt.Sprintf("request.userInfo.username != %s", strconv.Quote(operatorUsername)),
		},
		{
			Name:       "exclude-metadata-updates-during-deletion",
			Expression: "!(request.operation == 'UPDATE' && has(oldObject.metadata.deletionTimestamp) && object.spec == oldObject.spec)",
		},
	}
	policy.Spec.Validations = []admissionregistrationv1.Validation{
		{
			Expression: "authorizer.group('*').resource('*').check('*').allowed()",
			Message:    "IstioCSR create and update requests are restricted to cluster administrators",
			Reason:     ptr.To(metav1.StatusReasonForbidden),
		},
	}
	return policy
}

// istioCSRWritePolicyBindingObject returns the binding that enforces istioCSRWritePolicyObject.
func istioCSRWritePolicyBindingObject() *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return newValidatingAdmissionPolicyBinding(IstioCSRWritePolicyName, controllerDefaultResourceLabels)
}

// configMapCreatePolicyObject returns the ValidatingAdmissionPolicy that allows the istio-csr
// operand service account, identified by serviceAccountUsername, to create only the
// istio-ca-root-cert ConfigMap. Requests from every other user are not matched.
func configMapCreatePolicyObject(serviceAccountUsername string, resourceLabels map[string]string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	policy := newValidatingAdmissionPolicy(ConfigMapCreatePolicyName, resourceLabels)
	policy.Spec.MatchConstraints.ResourceRules = []admissionregistrationv1.NamedRuleWithOperations{
		namedRule(
			[]admissionregistrationv1.OperationType{admissionregistrationv1.Create},
			"", "configmaps", admissionregistrationv1.NamespacedScope,
		),
	}
	policy.Spec.MatchConditions = []admissionregistrationv1.MatchCondition{
		{
			Name:       "istio-csr-service-account",
			Expression: fmt.Sprintf("request.userInfo.username == %s", strconv.Quote(serviceAccountUsername)),
		},
	}
	policy.Spec.Validations = []admissionregistrationv1.Validation{
		{
			Expression: fmt.Sprintf("object.metadata.name == %s", strconv.Quote(istioCARootCertConfigMapName)),
			Message:    fmt.Sprintf("the istio-csr service account may only create the %s ConfigMap", istioCARootCertConfigMapName),
			Reason:     ptr.To(metav1.StatusReasonForbidden),
		},
	}
	return policy
}

// configMapCreatePolicyBindingObject returns the binding that enforces configMapCreatePolicyObject.
func configMapCreatePolicyBindingObject(resourceLabels map[string]string) *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return newValidatingAdmissionPolicyBinding(ConfigMapCreatePolicyName, resourceLabels)
}

// newValidatingAdmissionPolicy returns a policy skeleton with every field the API server
// defaults set explicitly, so a policy read back from the server compares equal to the
// desired object and does not trigger needless updates.
func newValidatingAdmissionPolicy(name string, labels map[string]string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	return &admissionregistrationv1.ValidatingAdmissionPolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
			Kind:       "ValidatingAdmissionPolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: maps.Clone(labels),
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionregistrationv1.Fail),
			MatchConstraints: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{},
				ObjectSelector:    &metav1.LabelSelector{},
				MatchPolicy:       ptr.To(admissionregistrationv1.Equivalent),
			},
		},
	}
}

func newValidatingAdmissionPolicyBinding(name string, labels map[string]string) *admissionregistrationv1.ValidatingAdmissionPolicyBinding {
	return &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		TypeMeta: metav1.TypeMeta{
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
			Kind:       "ValidatingAdmissionPolicyBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: maps.Clone(labels),
		},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
}

func namedRule(operations []admissionregistrationv1.OperationType, group, resource string, scope admissionregistrationv1.ScopeType) admissionregistrationv1.NamedRuleWithOperations {
	return admissionregistrationv1.NamedRuleWithOperations{
		RuleWithOperations: admissionregistrationv1.RuleWithOperations{
			Operations: operations,
			Rule: admissionregistrationv1.Rule{
				APIGroups:   []string{group},
				APIVersions: []string{"*"},
				Resources:   []string{resource},
				Scope:       ptr.To(scope),
			},
		},
	}
}

func admissionPolicySpecModified(desired, fetched *admissionregistrationv1.ValidatingAdmissionPolicy) bool {
	return !reflect.DeepEqual(desired.Spec, fetched.Spec)
}

func admissionPolicyBindingSpecModified(desired, fetched *admissionregistrationv1.ValidatingAdmissionPolicyBinding) bool {
	return !reflect.DeepEqual(desired.Spec, fetched.Spec)
}

// admissionPolicyMetadataModified reports whether labels or annotations on desired differ from
// the live object.
func admissionPolicyMetadataModified(desired, existing client.Object) bool {
	return !reflect.DeepEqual(desired.GetLabels(), existing.GetLabels()) ||
		!reflect.DeepEqual(desired.GetAnnotations(), existing.GetAnnotations())
}

// createOrApplyConfigMapCreatePolicy creates or updates the ConfigMap create policy and binding
// for the operand service account of the processed IstioCSR. The policy and binding are
// cluster-scoped singletons, so a later IstioCSR in another namespace updates them to its own
// service account.
func (r *Reconciler) createOrApplyConfigMapCreatePolicy(istiocsr *v1alpha1.IstioCSR, resourceLabels map[string]string) error {
	username := serviceaccount.MakeUsername(istiocsr.GetNamespace(), operandServiceAccountName())

	policy := configMapCreatePolicyObject(username, resourceLabels)
	updateResourceLabelsWithIstioMapperLabels(policy, istiocsr.GetNamespace(), resourceLabels)
	if err := r.createOrApplyClusterScopedObject(istiocsr, policy, &admissionregistrationv1.ValidatingAdmissionPolicy{}, validatingAdmissionPolicyKind); err != nil {
		return err
	}

	binding := configMapCreatePolicyBindingObject(resourceLabels)
	updateResourceLabelsWithIstioMapperLabels(binding, istiocsr.GetNamespace(), resourceLabels)
	return r.createOrApplyClusterScopedObject(istiocsr, binding, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, validatingAdmissionPolicyBindingKind)
}

// removeConfigMapCreatePolicy deletes the ConfigMap create binding first so the policy stops
// being enforced, then the policy. Objects that lack the managed-resource label are left in place.
func (r *Reconciler) removeConfigMapCreatePolicy() error {
	if err := r.deleteManagedConfigMapCreatePolicyObject(&admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, validatingAdmissionPolicyBindingKind); err != nil {
		return err
	}
	return r.deleteManagedConfigMapCreatePolicyObject(&admissionregistrationv1.ValidatingAdmissionPolicy{}, validatingAdmissionPolicyKind)
}

func (r *Reconciler) deleteManagedConfigMapCreatePolicyObject(obj client.Object, kind string) error {
	key := client.ObjectKey{Name: ConfigMapCreatePolicyName}
	exists, err := r.Exists(r.ctx, key, obj)
	if err != nil {
		return FromClientError(err, "failed to check if %s %q exists", kind, key.Name)
	}
	if !exists {
		return nil
	}
	if !isOperatorManaged(obj) {
		r.log.Info("not deleting object that is not managed by the operator", "kind", kind, "name", key.Name)
		return nil
	}
	if err := r.Delete(r.ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return FromClientError(err, "failed to delete %s %q", kind, key.Name)
	}
	r.log.V(1).Info("deleted object", "kind", kind, "name", key.Name)
	return nil
}

// createOrApplyClusterScopedObject creates or updates desired and records an event when it changed.
func (r *Reconciler) createOrApplyClusterScopedObject(istiocsr *v1alpha1.IstioCSR, desired, fetched client.Object, kind string) error {
	changed, err := r.createOrUpdateObject(desired, fetched, kind)
	if err != nil {
		return err
	}
	if changed {
		r.eventRecorder.Eventf(istiocsr, corev1.EventTypeNormal, "Reconciled", "%s resource %s reconciled to desired state", kind, desired.GetName())
	}
	return nil
}
