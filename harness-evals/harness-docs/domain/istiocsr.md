# IstioCSR

**API Group**: `operator.openshift.io/v1alpha1`  
**Kind**: `IstioCSR`  
**Scope**: Namespaced (singleton name **`default`** in the IstioCSR namespace)

**API Definition**: [api/operator/v1alpha1/istiocsr_types.go](https://github.com/openshift/cert-manager-operator/blob/master/api/operator/v1alpha1/istiocsr_types.go)

## Purpose

Deploys and configures the **cert-manager-istio-csr** operand so Istio mesh workloads can obtain certificates via cert-manager issuers.

**Key Principle**: Enabled by operator feature gate `IstioCSR` (GA, default **true**) via `--unsupported-addon-features`. Controller uses **Create + UpdateWithRetry**, not SSA.

## Spec Structure

Verified in `istiocsr_types.go`:

```go
type IstioCSRSpec struct {
    IstioCSRConfig   IstioCSRConfig    `json:"istioCSRConfig"`
    ControllerConfig *ControllerConfig `json:"controllerConfig,omitempty"` // Labels map
}

type IstioCSRConfig struct {
    LogLevel                           int32
    LogFormat                          string
    IstioDataPlaneNamespaceSelector    string
    CertManager                        CertManagerConfig   // IssuerRef; optional IstioCACertificate ConfigMapReference
    IstiodTLSConfig                    IstiodTLSConfig     // CN, TrustDomain, DNSNames, durations, key algo/size, MaxCertificateDuration
    Server                             *ServerConfig       // ClusterID, Port
    Istio                              IstioConfig         // Revisions, Namespace
    Resources                          corev1.ResourceRequirements
    Affinity                           *corev1.Affinity
    Tolerations                        []corev1.Toleration
    NodeSelector                       map[string]string
}
```

`CertManagerConfig.IssuerRef` uses cert-manager `ObjectReference` / `IssuerReference` (`Name`, `Kind`, `Group`).  
`ConfigMapReference`: `Name`, `Namespace`, `Key` (`meta.go`).

## Status

```go
type IstioCSRStatus struct {
    ConditionalStatus `json:",inline,omitempty"` // Conditions []metav1.Condition
    IstioCSRImage         string
    IstioCSRGRPCEndpoint  string
    ServiceAccount        string
    ClusterRole           string
    ClusterRoleBinding    string
}
```

Condition types (`conditions.go`): `Ready`, `Degraded`. Reasons: `Failed`, `Ready`, `Progressing`.

## Lifecycle

1. **Enable**: Feature gate on → `setup_manager.go` registers `pkg/controller/istiocsr` on the unified controller-runtime manager.
2. **Reconcile**: Get CR → finalizer → install pipeline (SA, RBAC, Services, Certificates, Deployment, NetworkPolicies, …) → `common.HandleReconcileResult`.
3. **Delete**: Finalizer present; GA cleanup of operands is **TODO** (warn-only) — see `istiocsr/controller.go`.

## Component-Specific Behavior

| Concern | Behavior | Code |
|---------|----------|------|
| Image | `RELATED_IMAGE_CERT_MANAGER_ISTIOCSR` | `istiocsr/constants.go` |
| Apply | Exists? update via `UpdateWithRetry`; else Create | e.g. `services.go`, `deployments.go` |
| Singleton | Disallows multiple IstioCSR instances | `disallowMultipleIstioCSRInstances` |
| Watches | Certificate, Deployment, RBAC, Service, SA, ConfigMap, Secret (metadata), NetworkPolicy, Issuer, ClusterIssuer, Namespace (create/label changes; not watched when namespace-scoped ConfigMap RBAC is disabled), VAP/VAPB when served | `controller.go` |
| Labels | Managed label value `cert-manager-istio-csr`; watch label `istiocsr.openshift.operator.io/watched-by` | `constants.go` |
| Finalizer | `istiocsr.openshift.operator.io/cert-manager-istio-csr-controller` | `constants.go` |
| IstioCSR write policy | `cert-manager-istiocsr-placement` VAP/VAPB, installed only when VAP v1 is served (startup discovery): IstioCSR create/update limited to cluster admins. Own reconciler; drift restored with a full-spec update, not SSA; an existing policy/binding with that name is adopted in place even without operator labels, only while enabled. Opt-out `DISABLE_ISTIOCSR_ADMISSION_POLICY` (removes labeled objects only). Operator SA (`OPERATOR_NAMESPACE`/`OPERATOR_SERVICE_ACCOUNT_NAME`) and finalizer removal during deletion are not matched | `admission_policy*.go`, `pkg/operator/istiocsr_admission_policy.go` |
| ConfigMap create policy | `cert-manager-istio-csr-configmap-create`: operand SA may create only `istio-ca-root-cert`. Create+Update in the IstioCSR reconcile, ownership-checked. Opt-out `DISABLE_ISTIOCSR_CONFIGMAP_ADMISSION_POLICY`; the admission policy reconciler removes the labeled objects | `admission_policy*.go`, `install_istiocsr.go` |
| ConfigMap RBAC | Selector unset: ClusterRole grants ConfigMap create. Selector set: ClusterRole keeps cluster-wide list/watch; per-namespace `cert-manager-istio-csr-configmap` Role/RoleBinding in matching namespaces, created before the ClusterRole is narrowed; stale grants removed. Opt-out `DISABLE_ISTIOCSR_NAMESPACED_CONFIGMAP_RBAC` behaves like an unset selector for RBAC only (selector still passed to the operand) and skips the Namespace watch | `namespaced_rbac.go`, `rbacs.go` |

## Common Mistakes

1. Copying IstioCSR’s Create+Update path for new features — prefer TrustManager SSA.
2. Assuming cluster FeatureSet is required — IstioCSR is internal-gate only (`pkg/features/features.go`).
3. Filtering Issuer/ClusterIssuer cache by managed labels — `setup_manager.go` forbids this.

## Related Concepts

- [CertManager](./certmanager.md) | [TrustManager](./trustmanager.md) | [Enhancement](https://github.com/openshift/enhancements/blob/master/enhancements/cert-manager/istio-csr-controller.md)
