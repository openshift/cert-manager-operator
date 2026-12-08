package tlsprofile

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	configv1 "github.com/openshift/api/config/v1"
	configv1client "github.com/openshift/client-go/config/clientset/versioned"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
)

// APIServerClusterName is the singleton apiserver.config.openshift.io object.
const APIServerClusterName = "cluster"

// FetchAPIServerFunc retrieves apiserver.config.openshift.io/cluster.
type FetchAPIServerFunc func(ctx context.Context) (*configv1.APIServer, error)

// FetchErrorMode controls how ResolveHonoredTLSProfile treats fetch failures.
type FetchErrorMode int

const (
	// FetchErrorPropagateExceptAbsent returns NotFound and NoMatch as a
	// soft skip (object missing, or the kind is not served) and propagates
	// all other fetch errors.
	FetchErrorPropagateExceptAbsent FetchErrorMode = iota
)

// IsAPIServerAbsent reports whether err means apiserver.config.openshift.io is
// unusable: the cluster object is missing, or discovery does not serve the kind.
func IsAPIServerAbsent(err error) bool {
	return err != nil && (apierrors.IsNotFound(err) || meta.IsNoMatchError(err))
}

// ObjectGetter is the Get subset used to fetch APIServer. It matches
// common.CtrlClient's Get signature (no GetOption variadic), which is what
// production callers pass via NewClientReaderAPIServerFetch.
type ObjectGetter interface {
	Get(ctx context.Context, key client.ObjectKey, obj client.Object) error
}

// NewRESTConfigAPIServerFetch returns a client-go fetcher for the cluster APIServer.
func NewRESTConfigAPIServerFetch(restConfig *rest.Config) (FetchAPIServerFunc, error) {
	if restConfig == nil {
		return nil, fmt.Errorf("rest config is nil")
	}
	configClient, err := configv1client.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create config client: %w", err)
	}
	return func(ctx context.Context) (*configv1.APIServer, error) {
		return configClient.ConfigV1().APIServers().Get(ctx, APIServerClusterName, metav1.GetOptions{})
	}, nil
}

// NewClientReaderAPIServerFetch returns a controller-runtime fetcher for the cluster APIServer.
func NewClientReaderAPIServerFetch(r ObjectGetter) FetchAPIServerFunc {
	return func(ctx context.Context) (*configv1.APIServer, error) {
		apiServer := &configv1.APIServer{}
		if err := r.Get(ctx, types.NamespacedName{Name: APIServerClusterName}, apiServer); err != nil {
			return nil, err
		}
		return apiServer, nil
	}
}

// ResolveHonoredTLSProfile fetches the cluster APIServer via fetch and, when
// tlsAdherence requires enforcement, returns EffectiveSpec. A nil profile with
// a nil error means the caller must not inject cluster-profile TLS flags
// (and should strip any previously injected profile flags).
func ResolveHonoredTLSProfile(ctx context.Context, fetch FetchAPIServerFunc, component string, mode FetchErrorMode) (*configv1.TLSProfileSpec, error) {
	if fetch == nil {
		return nil, fmt.Errorf("APIServer fetch function is nil")
	}

	apiServer, err := fetch(ctx)
	if err != nil {
		switch mode {
		case FetchErrorPropagateExceptAbsent:
			if IsAPIServerAbsent(err) {
				klog.V(4).Infof("skipping cluster TLS profile for %s: apiserver.config.openshift.io is not available: %v", component, err)
				return nil, nil
			}
			return nil, fmt.Errorf("failed to get apiserver.config.openshift.io/cluster: %w", err)
		default:
			return nil, fmt.Errorf("failed to get apiserver.config.openshift.io/cluster: %w", err)
		}
	}

	adherence := apiServer.Spec.TLSAdherence
	if !libgocrypto.ShouldHonorClusterTLSProfile(adherence) {
		klog.V(4).Infof("skipping cluster TLS profile for %s: apiserver tlsAdherence=%q", component, adherence)
		return nil, nil
	}
	if adherence != configv1.TLSAdherencePolicyStrictAllComponents {
		klog.Warningf("apiserver.config.openshift.io/cluster has unknown tlsAdherence %q; treating as StrictAllComponents for %s", adherence, component)
	}

	return EffectiveSpec(apiServer.Spec.TLSSecurityProfile)
}

// ResolvedProfile is the cluster TLS state used to configure the operator
// metrics server and to seed SecurityProfileWatcher. Spec is the effective
// profile even when Honor is false. The watcher restarts on a profile change
// only when Honor is true, and whenever Honor flips.
type ResolvedProfile struct {
	// Adherence is the raw tlsAdherence value (may be empty).
	Adherence configv1.TLSAdherencePolicy
	// Spec is the effective TLS profile. Empty when Unresolvable is true.
	Spec configv1.TLSProfileSpec
	// Honor is true when ShouldHonorClusterTLSProfile(Adherence) is true.
	Honor bool
	// Unresolvable is true when the profile could not be resolved and Honor
	// is false, so startup left Controllercmd defaults in place. Spec is then
	// not meaningful.
	Unresolvable bool
}

// ResolveFromAPIServer resolves TLS settings from an already-fetched APIServer.
// A nil APIServer is treated as empty (Intermediate spec, empty adherence).
// Custom profiles with missing settings and unrecognized profile types return
// an error; Adherence and Honor are still populated so callers can decide
// whether that error is fatal.
func ResolveFromAPIServer(apiServer *configv1.APIServer) (ResolvedProfile, error) {
	if apiServer == nil {
		apiServer = &configv1.APIServer{}
	}

	adherence := apiServer.Spec.TLSAdherence
	honor := libgocrypto.ShouldHonorClusterTLSProfile(adherence)
	if adherence != configv1.TLSAdherencePolicyNoOpinion &&
		adherence != configv1.TLSAdherencePolicyLegacyAdheringComponentsOnly &&
		adherence != configv1.TLSAdherencePolicyStrictAllComponents {
		klog.Warningf("apiserver.config.openshift.io/%s has unknown tlsAdherence %q; treating as StrictAllComponents", APIServerClusterName, adherence)
	}

	spec, err := EffectiveSpec(apiServer.Spec.TLSSecurityProfile)
	if err != nil {
		return ResolvedProfile{Adherence: adherence, Honor: honor}, err
	}
	return ResolvedProfile{
		Adherence: adherence,
		Spec:      *spec,
		Honor:     honor,
	}, nil
}

// ClusterAPIServerTLSConfigChanged reports whether TLS fields that this
// operator honors changed between old and new. Status and unrelated spec
// updates are ignored. A nil/non-nil transition is treated as a change.
func ClusterAPIServerTLSConfigChanged(old, new *configv1.APIServer) bool {
	if old == nil || new == nil {
		return old != new
	}
	return old.Spec.TLSAdherence != new.Spec.TLSAdherence ||
		!equality.Semantic.DeepEqual(old.Spec.TLSSecurityProfile, new.Spec.TLSSecurityProfile)
}

// ClusterAPIServerWatchPredicate matches the cluster APIServer on create, delete,
// and generic events, and on updates only when ClusterAPIServerTLSConfigChanged
// is true.
func ClusterAPIServerWatchPredicate() predicate.Funcs {
	isCluster := func(obj client.Object) bool {
		return obj != nil && obj.GetName() == APIServerClusterName
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return isCluster(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return isCluster(e.Object)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return isCluster(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldObj, okOld := e.ObjectOld.(*configv1.APIServer)
			newObj, okNew := e.ObjectNew.(*configv1.APIServer)
			if !okOld || !okNew || !isCluster(newObj) {
				return false
			}
			return ClusterAPIServerTLSConfigChanged(oldObj, newObj)
		},
	}
}
