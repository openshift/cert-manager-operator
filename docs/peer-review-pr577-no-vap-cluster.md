# Peer-review verification: IstioCSR admission + ConfigMap RBAC (no VAP cluster)

**Date:** 2026-12-17  
**Cluster:** OpenShift development cluster that does **not** serve ValidatingAdmissionPolicy  
**Operator mode:** local-run with `--unsupported-addon-features=IstioCSR=true`  
**Branch under test:** backport of [openshift/cert-manager-operator#577](https://github.com/openshift/cert-manager-operator/pull/577) onto `cert-manager-1.17`

## Scope of this review

This cluster does **not** serve ValidatingAdmissionPolicy. Therefore:

| Area | Result |
|------|--------|
| Admission policies (cluster-admin IstioCSR writes, ConfigMap create name restriction) | **Not exercisable** — correctly skipped |
| Namespace-scoped ConfigMap RBAC + `--configmap-namespace-selector` | **Validated** |
| Bundle still installs / operator runs without VAP | **Validated** |

---

## 1. User-provided VAP / startup evidence (accepted)

Local operator log:

```text
I1217 14:58:42.675943   21300 istiocsr_admission_policy.go:59] "ValidatingAdmissionPolicy API is not served, IstioCSR admission policies will not be installed" logger="setup-manager" groupVersion="admissionregistration.k8s.io/v1"

I1217 14:58:42.821624   21300 controller.go:183] "Starting Controller" logger="operator-manager" controller="cert-manager-istio-csr-controller" controllerGroup="operator.openshift.io" controllerKind="IstioCSR"
```

Notes:

- Expected “API is not served” message is present.
- IstioCSR controller starts.
- **No** `cert-manager-istio-csr-admission-policy-controller` start line (correct when VAP is absent).

User discovery checks:

```text
> oc api-resources | grep validatingadmissionpolicy
(no output)

> oc get validatingadmissionpolicy
error: the server doesn't have a resource type "validatingadmissionpolicy"

> oc get validatingadmissionpolicybinding
error: the server doesn't have a resource type "validatingadmissionpolicybinding"
```

---

## 2. Re-check VAP discovery (agent)

```bash
oc whoami
oc api-resources 2>&1 | grep validatingadmissionpolicy || echo '(no matching api-resources)'
oc get --raw /apis/admissionregistration.k8s.io/v1 | jq -r '.resources[]?.name // empty' | grep validatingadmissionpolicy || echo '(none)'
oc get validatingadmissionpolicy
oc get validatingadmissionpolicybinding
```

**Output:**

```text
(authenticated as cluster-admin)
(no matching api-resources)
(none)
error: the server doesn't have a resource type "validatingadmissionpolicy"
error: the server doesn't have a resource type "validatingadmissionpolicybinding"
```

**Local operator process:**

```text
./cert-manager-operator start --config=./hack/local-run-config.yaml \
  --kubeconfig=<path> --namespace=cert-manager-operator \
  --unsupported-addon-features=IstioCSR=true --v=5
```

In-cluster operator Deployment replicas were `0` (expected for local-run).

**PASS** — VAP unavailable; operator continues with IstioCSR only.

---

## 3. Test fixture setup

### Namespaces

```bash
oc create ns istio-system
oc create ns peer-review-dp-a
oc create ns peer-review-dp-b
oc create ns peer-review-unlabeled
oc label ns peer-review-dp-a cert-manager.io/peer-review-ca=enabled --overwrite
oc label ns peer-review-dp-b cert-manager.io/peer-review-ca=enabled --overwrite
```

### CA chain (cert-manager)

- `ClusterIssuer/selfsigned-issuer`
- `Certificate/my-selfsigned-ca` in `istio-system` → Secret `root-secret` (Ready)
- `Issuer/istio-ca` in `istio-system` (Ready: Signing CA verified)

### IstioCSR

```yaml
apiVersion: operator.openshift.io/v1alpha1
kind: IstioCSR
metadata:
  name: default
  namespace: istio-system
spec:
  istioCSRConfig:
    istioDataPlaneNamespaceSelector: cert-manager.io/peer-review-ca=enabled
    certManager:
      issuerRef:
        name: istio-ca
        kind: Issuer
        group: cert-manager.io
    istiodTLSConfig:
      trustDomain: cluster.local
    istio:
      namespace: istio-system
```

**Status after create:**

```text
Ready=True reason=Ready message=reconciliation successful
clusterRole: cert-manager-istio-csr-pdhjp
serviceAccount: cert-manager-istio-csr
istioCSRImage: quay.io/jetstack/cert-manager-istio-csr:v0.14.0
```

**PASS** — IstioCSR reconciles to Ready with selector set.

---

## 4. ClusterRole narrowed (selector set)

```bash
oc get clusterrole cert-manager-istio-csr-pdhjp -o json \
  | jq '[.rules[] | select(.resources!=null and (.resources|index("configmaps")))]'
```

**Output:**

```json
[
  {
    "apiGroups": [""],
    "resources": ["configmaps"],
    "verbs": ["list", "watch"]
  }
]
```

**PASS** — cluster-wide ConfigMap create/get/update removed; list/watch retained.

---

## 5. Namespaced ConfigMap Role / RoleBinding

| Namespace | Expected | Observed |
|-----------|----------|----------|
| `peer-review-dp-a` (labeled) | Role + RoleBinding `cert-manager-istio-csr-configmap` | Present |
| `peer-review-dp-b` (labeled) | same | Present |
| `peer-review-unlabeled` | absent | Absent |
| `istio-system` | no configmap grant Role | Only operand Role/leases Roles |

Role rules in labeled namespace:

```yaml
rules:
- apiGroups: [""]
  resources: [configmaps]
  verbs: [create]
- apiGroups: [""]
  resources: [configmaps]
  resourceNames: [istio-ca-root-cert]
  verbs: [get, update]
```

RoleBinding subject: `istio-system/cert-manager-istio-csr`.

**PASS**

---

## 6. Deployment arg

```bash
oc get deploy cert-manager-istio-csr -n istio-system \
  -o jsonpath='{.spec.template.spec.containers[0].args}' | jq -r '.[]' \
  | grep configmap-namespace-selector
```

**Output:**

```text
--configmap-namespace-selector=cert-manager.io/peer-review-ca=enabled
```

**PASS**

---

## 7. Namespace label add → grants appear

```bash
oc label ns peer-review-unlabeled cert-manager.io/peer-review-ca=enabled --overwrite
```

Role/RoleBinding appeared on first poll (~2s) in `peer-review-unlabeled`.

**PASS**

---

## 8. Namespace label remove → grants removed

Clean recheck on a fresh namespace `peer-review-recheck` (no IstioCSR spec/annotation patch):

```bash
oc create ns peer-review-recheck
oc label ns peer-review-recheck cert-manager.io/peer-review-ca=enabled --overwrite
# Role appears ~2s
oc label ns peer-review-recheck cert-manager.io/peer-review-ca-
# Role removed ~2s; IstioCSR .metadata.generation unchanged
```

Second add/remove cycle on the same namespace also succeeded within ~2s each time.

Auth after remove (earlier cycle on `peer-review-dp-b` once cleaned):

```text
peer-review-dp-b create configmaps as operand SA → no
peer-review-dp-a create configmaps as operand SA → yes
```

**PASS** — namespace label watch enqueues IstioCSR; stale grants are deleted without manual reconcile.

---

## 9. Auth checks (operand SA) while selector set

```bash
oc auth can-i create configmaps -n peer-review-dp-a \
  --as=system:serviceaccount:istio-system:cert-manager-istio-csr   # yes
oc auth can-i get configmap/istio-ca-root-cert -n peer-review-dp-a \
  --as=system:serviceaccount:istio-system:cert-manager-istio-csr   # yes
oc auth can-i update configmap/istio-ca-root-cert -n peer-review-dp-a \
  --as=system:serviceaccount:istio-system:cert-manager-istio-csr   # yes
oc auth can-i create configmaps --all-namespaces \
  --as=system:serviceaccount:istio-system:cert-manager-istio-csr   # no
oc auth can-i list configmaps --all-namespaces \
  --as=system:serviceaccount:istio-system:cert-manager-istio-csr   # yes
```

**PASS** — write scoped; list/watch remain cluster-wide.

---

## 10. Clear selector

Set `istioDataPlaneNamespaceSelector: ""`.

**ClusterRole ConfigMap rules restored to bindata shape:**

```json
[
  {"apiGroups":[""],"resources":["configmaps"],"verbs":["create","list","watch"]},
  {"apiGroups":[""],"resourceNames":["istio-ca-root-cert"],"resources":["configmaps"],"verbs":["get","update"]}
]
```

- Namespaced `cert-manager-istio-csr-configmap` Roles: **none**
- Deploy arg `--configmap-namespace-selector`: **absent**

**PASS**

---

## 11. Invalid selector

```bash
oc patch istiocsr default -n istio-system --type=merge \
  -p '{"spec":{"istioCSRConfig":{"istioDataPlaneNamespaceSelector":"!!!invalid!!!"}}}'
```

**Status:**

```text
Degraded=True reason=Failed
msg=... irrecoverable error ... istioDataPlaneNamespaceSelector is not a valid label selector: unable to parse requirement: found '!', expected: identifier
Ready=False
```

ClusterRole ConfigMap rules **unchanged** vs pre-patch. No namespaced configmap Roles created.

**PASS**

---

## 12. Operand behavior / ConfigMaps (informational)

After restoring a valid selector and waiting for the istio-csr pod Ready:

- Operand Deployment Available `1/1`.
- `istio-ca-root-cert` ConfigMaps existed in selected namespaces and also in several `openshift-*` namespaces.

Interpretation:

- While the selector was cleared (step 10), ClusterRole create was restored and the operand’s default is “all namespaces”, so ConfigMaps appeared broadly.
- The PR does **not** delete leftover ConfigMaps when the selector is re-applied; only RBAC grants are reconciled.
- This matches the intended RBAC design; leftover CMs are expected after a clear→restore cycle.

Still **no** ValidatingAdmissionPolicy API / objects (cannot test name-restriction admission).

---

## 13. Bundle / CSV (install-time, no VAP required)

From `bundle/manifests/cert-manager-operator.clusterserviceversion.yaml`:

- RBAC verbs for `validatingadmissionpolicies` / `validatingadmissionpolicybindings` are present.
- Env: `OPERATOR_NAMESPACE`, `DISABLE_ISTIOCSR_ADMISSION_POLICY` present.

Operator ran successfully on this cluster despite VAP absence → those CSV permissions do not block install/runtime.

**PASS**

---

## Summary

| Check | Status |
|-------|--------|
| VAP absent discovery + log message | PASS (user + agent) |
| No admission-policy controller started | PASS |
| IstioCSR Ready with selector | PASS |
| ClusterRole ConfigMap list/watch only when selector set | PASS |
| Namespaced Role/RoleBinding only in matching NS | PASS |
| `--configmap-namespace-selector` on Deployment | PASS |
| Label add creates grants | PASS |
| Label remove deletes grants | PASS |
| SA can-i matches RBAC intent | PASS |
| Clear selector restores ClusterRole + removes grants + drops arg | PASS |
| Invalid selector → Degraded, RBAC unchanged | PASS |
| Admission policies / DISABLE_ISTIOCSR_ADMISSION_POLICY | **NOT TESTED** (no VAP) |

### Recommended follow-up on a VAP-capable cluster

1. Confirm `setting up controller name=cert-manager-istio-csr-admission-policy-controller`.
2. Dry-run IstioCSR create as non–cluster-admin → denied; as cluster-admin → allowed.
3. ConfigMap create policy: operand SA denied for names other than `istio-ca-root-cert`.
4. `DISABLE_ISTIOCSR_ADMISSION_POLICY=true` removes only the write policy; ConfigMap policy remains.
