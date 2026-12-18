# IstioCSR admission policies and ConfigMap access

When the IstioCSR feature is enabled, the operator restricts who can create and update
`IstioCSR` resources, limits the ConfigMaps the istio-csr agent can create, and scopes the
agent's ConfigMap write access to the namespaces it serves. Each of these protections is on by
default and can be turned off separately; see [Turning off a protection](#turning-off-a-protection).

## Admission policies

The operator installs the policies below only when the cluster serves
`validatingadmissionpolicies` and `validatingadmissionpolicybindings` in
`admissionregistration.k8s.io/v1`. On a cluster without that API, the operator logs that the
policies are not installed and continues.

| Policy and binding name | Effect |
|---|---|
| `cert-manager-istiocsr-placement` | Create and update requests for `istiocsrs.operator.openshift.io` in any namespace are allowed only for cluster administrators. The operator's own updates, status updates, and finalizer removal while an IstioCSR is being deleted are not affected. |
| `cert-manager-istio-csr-configmap-create` | The istio-csr agent service account (`cert-manager-istio-csr` in the IstioCSR namespace) can create only the `istio-ca-root-cert` ConfigMap. Other users are not affected. |

A cluster administrator is a user the API server authorizes for every verb on every resource
at cluster scope, which is what a `ClusterRoleBinding` to the `cluster-admin` ClusterRole grants.
Namespace-scoped grants do not qualify, including project `admin` and a `RoleBinding` to
`cluster-admin`. A denied request returns `Forbidden` with the policy name.

To check the installed policies:

```bash
oc get validatingadmissionpolicy,validatingadmissionpolicybinding -l app.kubernetes.io/managed-by=cert-manager-operator
```

### Existing policies with these names

While the IstioCSR policy is enabled, the operator manages the
`cert-manager-istiocsr-placement` policy and binding even if it did not create them. If either
already exists, for example a policy created by hand that limits `IstioCSR` to one namespace,
the operator adds its labels and replaces the spec in place with the policy described above,
which applies in every namespace. The binding spec is replaced the same way. Other labels and
annotations are kept, and later changes to either spec are reverted. To keep an extra
restriction on `IstioCSR`, define it in a policy and binding with a different name.

Taking over a policy cannot be undone: the previous spec is not kept, and turning the IstioCSR
policy off afterwards deletes the policy and binding, because they now carry the operator's
labels. While the IstioCSR policy is turned off, the operator does not take over a policy or
binding with that name that lacks its labels, and leaves it unchanged.

The operator manages only the `cert-manager-istio-csr-configmap-create` policy and binding that
carry its labels. While that policy is enabled, a policy or binding with that name that lacks
the labels is left unchanged, and the IstioCSR `Ready` condition reports it.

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

An invalid selector sets the IstioCSR `Degraded` condition, and the operator leaves the
existing access unchanged until the selector is fixed.

Deleting an IstioCSR does not remove the istio-csr agent deployment, and it does not remove the
namespace-scoped `cert-manager-istio-csr-configmap` Roles and RoleBindings either, so the agent
that is still running keeps the access it needs. Remove those Roles and RoleBindings only after
the agent no longer needs them. If an IstioCSR is created again, the operator reconciles the
grants to match its selector.

## Turning off a protection

Each protection has its own environment variable, set in `spec.config.env` of the operator's
subscription. Setting one to `true` changes only that protection.

| Variable | Effect of `true` | Trade-off |
|---|---|---|
| `DISABLE_ISTIOCSR_ADMISSION_POLICY` | The operator removes the `cert-manager-istiocsr-placement` policy and binding that it manages. | Access to `IstioCSR` is governed by RBAC alone. Use this when automation or users without cluster-wide permissions, such as a GitOps controller, must create or update `IstioCSR`. |
| `DISABLE_ISTIOCSR_CONFIGMAP_ADMISSION_POLICY` | The operator removes the `cert-manager-istio-csr-configmap-create` policy and binding that it manages, and does not install them. | The agent can create any ConfigMap that its RBAC allows. |
| `DISABLE_ISTIOCSR_NAMESPACED_CONFIGMAP_RBAC` | The agent's ClusterRole keeps ConfigMap create, and `get` and `update` of `istio-ca-root-cert`, in every namespace, as when no selector is set. The operator creates no `cert-manager-istio-csr-configmap` Roles or RoleBindings, and the IstioCSR controller does not watch namespaces. | The agent has ConfigMap write access in all namespaces. The selector still decides where the agent creates the ConfigMap. |

An unset or empty variable, or `false`, keeps the protection. A value that is not a boolean also
keeps it and is reported in the operator log.

Keep the entries that are already in the list: a merge patch that sets `spec.config.env`
replaces the whole list and drops other variables, such as `OPERATOR_LOG_LEVEL`. For example,
run `oc -n cert-manager-operator edit subscription <subscription_name>` and add or update only
the entry you need:

```yaml
spec:
  config:
    env:
    - name: DISABLE_ISTIOCSR_ADMISSION_POLICY
      value: "true"
```

The change applies after the operator deployment rolls out. With
`DISABLE_ISTIOCSR_NAMESPACED_CONFIGMAP_RBAC`, the operator first restores the ClusterRole and its
binding, then deletes the `cert-manager-istio-csr-configmap` Roles and RoleBindings that it
created, so the agent keeps access throughout.

Remove the variable, or set it to `false`, to turn the protection on again. The operator
installs the policy again, or creates the namespace-scoped grants before it narrows the
ClusterRole.

The policies are managed only while the IstioCSR feature is enabled on the operator. If the
feature is turned off later, the operator no longer manages them and they stay in place; a
cluster administrator can delete them with
`oc delete validatingadmissionpolicybinding,validatingadmissionpolicy cert-manager-istiocsr-placement cert-manager-istio-csr-configmap-create`.
