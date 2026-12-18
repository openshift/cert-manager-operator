# IstioCSR admission policies and ConfigMap access

When the IstioCSR feature is enabled, the operator restricts who can create and update
`IstioCSR` resources, limits the ConfigMaps the istio-csr agent can create, and scopes the
agent's ConfigMap write access to the namespaces it serves.

## Admission policies

The operator installs the policies below only when the cluster serves
`validatingadmissionpolicies` and `validatingadmissionpolicybindings` in
`admissionregistration.k8s.io/v1`. On a cluster without that API, the operator logs that the
policies are not installed and continues.

| Policy and binding name | Effect |
|---|---|
| `cert-manager-istiocsr-cluster-admin-writes` | Create and update requests for `istiocsrs.operator.openshift.io` are allowed only for cluster administrators. The operator's own updates, status updates, and finalizer removal while an IstioCSR is being deleted are not affected. |
| `cert-manager-istio-csr-configmap-create` | The istio-csr agent service account (`cert-manager-istio-csr` in the IstioCSR namespace) can create only the `istio-ca-root-cert` ConfigMap. Other users are not affected. |

A cluster administrator is a user the API server authorizes for every verb on every resource
at cluster scope, which is what a `ClusterRoleBinding` to the `cluster-admin` ClusterRole grants.
Namespace-scoped grants do not qualify, including project `admin` and a `RoleBinding` to
`cluster-admin`. A denied request returns `Forbidden` with the policy name.

To check the installed policies:

```bash
oc get validatingadmissionpolicy,validatingadmissionpolicybinding -l app.kubernetes.io/managed-by=cert-manager-operator
```

### Opting out of admission policies

Each policy can be disabled independently by setting an environment variable in
`spec.config.env` of the operator's subscription. Keep the entries that are already in the
list: a merge patch that sets `spec.config.env` replaces the whole list and drops other
variables, such as `OPERATOR_LOG_LEVEL`. For example, run
`oc -n cert-manager-operator edit subscription <subscription_name>` and add or update only the
entries you need:

```yaml
spec:
  config:
    env:
    - name: DISABLE_ISTIOCSR_ADMISSION_POLICY
      value: "true"
    - name: DISABLE_ISTIOCSR_CONFIGMAP_CREATE_POLICY
      value: "true"
```

| Environment variable | Effect when `"true"` |
|---|---|
| `DISABLE_ISTIOCSR_ADMISSION_POLICY` | Removes the `cert-manager-istiocsr-cluster-admin-writes` policy and binding. Access to `IstioCSR` is then governed by RBAC alone. The ConfigMap policy stays unless also disabled. |
| `DISABLE_ISTIOCSR_CONFIGMAP_CREATE_POLICY` | Removes the `cert-manager-istio-csr-configmap-create` policy and binding, including when no IstioCSR exists. |

Use `DISABLE_ISTIOCSR_ADMISSION_POLICY` when automation or users without cluster-wide
permissions, for example a GitOps controller, must create or update `IstioCSR` resources.
Remove a variable, or set it to `false`, to install that policy again. A value that is not a
boolean leaves the policy enabled and is reported in the operator log. Opt-outs take effect
after the operator deployment rolls out; the admission-policy controller applies them at
startup even when no IstioCSR is present.

The policies are managed only while the IstioCSR feature is enabled on the operator. If the
feature is turned off later, the operator no longer manages them and they stay in place; a
cluster administrator can delete them with
`oc delete validatingadmissionpolicybinding,validatingadmissionpolicy cert-manager-istiocsr-cluster-admin-writes cert-manager-istio-csr-configmap-create`.

## ConfigMap access for the istio-csr agent

The istio-csr agent creates the `istio-ca-root-cert` ConfigMap in data plane namespaces and
watches ConfigMaps in all namespaces.

- When `spec.istioCSRConfig.istioDataPlaneNamespaceSelector` is not set, the agent's ClusterRole
  grants ConfigMap create in every namespace, as before.
- When the selector is set, the ClusterRole keeps only cluster-wide ConfigMap `list` and `watch`.
  The operator creates a `cert-manager-istio-csr-configmap` Role and RoleBinding in each
  active namespace that matches the selector. These grant ConfigMap `create`, and `get` and
  `update` of `istio-ca-root-cert`. The operator adds or removes them when namespace labels or
  the selector change. If the selector matches no namespace, no namespace-scoped access is
  granted and the operator records a `NoNamespacesSelected` event on the IstioCSR. Removing the
  selector restores the cluster-wide grant and deletes the namespace-scoped Roles and
  RoleBindings. Existing `istio-ca-root-cert` ConfigMaps are not deleted.

To keep cluster-wide ConfigMap create on the ClusterRole even when the selector is set (for
example on OpenShift 4.16 before OLM role aggregation is undone), set
`DISABLE_ISTIOCSR_NAMESPACED_RBAC=true` on the operator subscription. The operand still receives
`--configmap-namespace-selector` from the CR; only the RBAC narrowing is skipped, and any
namespace-scoped Roles and RoleBindings the operator created earlier are removed.

An invalid selector sets the IstioCSR `Degraded` condition, and the operator leaves the
existing access unchanged until the selector is fixed.

Deleting an IstioCSR does not remove the istio-csr agent deployment, and it does not remove the
namespace-scoped `cert-manager-istio-csr-configmap` Roles and RoleBindings either, so the agent
that is still running keeps the access it needs. Remove those Roles and RoleBindings only after
the agent no longer needs them. If an IstioCSR is created again, the operator reconciles the
grants to match its selector.

The ConfigMap-create ValidatingAdmissionPolicy is a cluster-wide singleton that matches the
service account of the **current** IstioCSR. If an old agent is left running after deletion and
a new IstioCSR is created in another namespace, the policy retargets to the new service
account. Until the leftover agent and its RBAC are removed, the old service account is
constrained only by its ClusterRole (and any remaining namespace-scoped grants), not by the
name restriction in the policy. Clean up retained operands before recreating IstioCSR in a
different namespace when that restriction must stay in force for the old agent.
