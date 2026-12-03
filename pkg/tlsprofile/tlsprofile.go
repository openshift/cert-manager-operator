// Package tlsprofile maps OpenShift API server TLS security profile settings to
// cert-manager operand command-line flags.
package tlsprofile

import (
	"crypto/fips140"
	"crypto/tls"
	"fmt"
	"slices"
	"strconv"
	"strings"

	configv1 "github.com/openshift/api/config/v1"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
	"k8s.io/klog/v2"
)

// fipsEnabled reports whether the process runs in FIPS 140 mode. It is a
// variable so tests can exercise the FIPS group filtering.
var fipsEnabled = fips140.Enabled

// cloneBuiltinProfileSpec returns a copy of a built-in profile with Groups
// cleared. The built-in group lists (X25519MLKEM768, X25519, P-256, P-384) are
// a subset of Go's default key exchange groups. Applying them as an allow-list
// would drop SecP256r1MLKEM768 and SecP384r1MLKEM1024, the FIPS-approvable
// hybrid post-quantum groups, so operands keep Go's defaults instead. Only an
// explicit Custom profile restricts groups.
func cloneBuiltinProfileSpec(profileType configv1.TLSProfileType) *configv1.TLSProfileSpec {
	spec := *configv1.TLSProfiles[profileType]
	spec.Ciphers = append([]string(nil), spec.Ciphers...)
	spec.Groups = nil
	return &spec
}

// EffectiveSpec resolves apiserver.config.openshift.io/cluster
// spec.tlsSecurityProfile into concrete cipher and minimum TLS version settings.
// A nil or empty profile follows API default semantics (Intermediate).
func EffectiveSpec(profile *configv1.TLSSecurityProfile) (*configv1.TLSProfileSpec, error) {
	if profile == nil || profile.Type == "" {
		return cloneBuiltinProfileSpec(configv1.TLSProfileIntermediateType), nil
	}

	switch profile.Type {
	case configv1.TLSProfileOldType:
		return cloneBuiltinProfileSpec(configv1.TLSProfileOldType), nil
	case configv1.TLSProfileIntermediateType:
		return cloneBuiltinProfileSpec(configv1.TLSProfileIntermediateType), nil
	case configv1.TLSProfileModernType:
		return cloneBuiltinProfileSpec(configv1.TLSProfileModernType), nil
	case configv1.TLSProfileCustomType:
		if profile.Custom == nil {
			return nil, fmt.Errorf("custom TLS profile is missing custom settings")
		}
		custom := profile.Custom.DeepCopy()
		return &custom.TLSProfileSpec, nil
	default:
		return nil, fmt.Errorf("unrecognized TLSSecurityProfile.Type %q", profile.Type)
	}
}

// CurvePreferences maps spec.Groups to Go tls.CurveID values in list order.
// It returns nil when no groups are set, so callers leave Go's default groups
// (including hybrid post-quantum ML-KEM groups) in place. Unrecognized groups
// are dropped with a warning. When the process runs in FIPS 140 mode,
// X25519MLKEM768 is dropped because it is not FIPS-approved; the NIST-curve
// hybrids SecP256r1MLKEM768 and SecP384r1MLKEM1024 are kept. If filtering
// leaves nothing, nil is returned so Go's defaults apply rather than an empty
// list that would fail every handshake.
func CurvePreferences(spec *configv1.TLSProfileSpec) []tls.CurveID {
	if spec == nil || len(spec.Groups) == 0 {
		return nil
	}
	curves, unrecognized := libgocrypto.TLSGroupsToCurveIDs(spec.Groups)
	if len(unrecognized) > 0 {
		klog.Warningf("ignoring unrecognized TLS groups in cluster TLS profile: %v", unrecognized)
	}
	if fipsEnabled() {
		curves = slices.DeleteFunc(curves, func(c tls.CurveID) bool { return c == tls.X25519MLKEM768 })
	}
	if len(curves) == 0 {
		klog.Warningf("cluster TLS profile groups %v leave no usable key exchange groups; using Go defaults", spec.Groups)
		return nil
	}
	return curves
}

// curvePreferencesValue formats CurvePreferences as comma-separated numeric
// CurveIDs, the format of the Kubernetes --tls-curve-preferences flag. It
// returns "" when no groups are configured.
func curvePreferencesValue(spec *configv1.TLSProfileSpec) string {
	curves := CurvePreferences(spec)
	ids := make([]string, 0, len(curves))
	for _, c := range curves {
		ids = append(ids, strconv.Itoa(int(c)))
	}
	return strings.Join(ids, ",")
}

// TrustManagerCurveArgKey is the trust-manager webhook key exchange group flag.
const TrustManagerCurveArgKey = "--tls-curve-preferences"

// IstioCSRCurveArgKey is the cert-manager-istio-csr serving key exchange group flag.
const IstioCSRCurveArgKey = "--serving-tls-curve-preferences"

// CertManagerCipherSuiteArgKeys are operand flags that must not be set when the
// effective minimum TLS version is 1.3 (Go does not honor cipher configuration for TLS 1.3).
var CertManagerCipherSuiteArgKeys = []string{
	"--tls-cipher-suites",
	"--metrics-tls-cipher-suites",
}

// CertManagerWebhookProfileTLSArgKeys are cluster-profile-managed TLS flags on
// cert-manager-webhook. They must be absent when tlsAdherence does not honor
// the cluster profile (LegacyAdheringComponentsOnly / unset).
var CertManagerWebhookProfileTLSArgKeys = []string{
	"--tls-min-version",
	"--tls-cipher-suites",
	"--metrics-tls-min-version",
	"--metrics-tls-cipher-suites",
}

// CertManagerOperandMetricsProfileTLSArgKeys are cluster-profile-managed TLS
// flags on cert-manager controller and cainjector metrics listeners.
var CertManagerOperandMetricsProfileTLSArgKeys = []string{
	"--metrics-tls-min-version",
	"--metrics-tls-cipher-suites",
}

// TrustManagerCipherSuiteArgKeys are trust-manager webhook flags that must not be
// set when the effective minimum TLS version is 1.3 (Go does not honor cipher
// configuration for TLS 1.3).
var TrustManagerCipherSuiteArgKeys = []string{
	"--tls-cipher-suites",
}

// TrustManagerProfileTLSArgKeys are cluster-profile-managed TLS flags on
// trust-manager. They must be absent when tlsAdherence does not honor the
// cluster profile.
var TrustManagerProfileTLSArgKeys = []string{
	"--tls-min-version",
	"--tls-cipher-suites",
	TrustManagerCurveArgKey,
}

// CertManagerWebhookTLSArgs returns cert-manager-webhook flags for the main HTTPS
// listener and the metrics TLS listener when TLS is enabled for metrics.
func CertManagerWebhookTLSArgs(spec *configv1.TLSProfileSpec) []string {
	if spec == nil {
		return []string{}
	}
	minVersion := string(spec.MinTLSVersion)
	if spec.MinTLSVersion == configv1.VersionTLS13 {
		return []string{
			"--tls-min-version=" + minVersion,
			"--metrics-tls-min-version=" + minVersion,
		}
	}
	ciphers := joinIANACiphers(spec.Ciphers)
	return []string{
		"--tls-min-version=" + minVersion,
		"--tls-cipher-suites=" + ciphers,
		"--metrics-tls-min-version=" + minVersion,
		"--metrics-tls-cipher-suites=" + ciphers,
	}
}

// CertManagerOperandMetricsTLSArgs returns flags for cert-manager controller and
// cainjector metrics servers when TLS is configured for metrics.
func CertManagerOperandMetricsTLSArgs(spec *configv1.TLSProfileSpec) []string {
	if spec == nil {
		return []string{}
	}
	minVersion := string(spec.MinTLSVersion)
	if spec.MinTLSVersion == configv1.VersionTLS13 {
		return []string{
			"--metrics-tls-min-version=" + minVersion,
		}
	}
	ciphers := joinIANACiphers(spec.Ciphers)
	return []string{
		"--metrics-tls-min-version=" + minVersion,
		"--metrics-tls-cipher-suites=" + ciphers,
	}
}

// TrustManagerWebhookTLSArgs returns trust-manager webhook TLS flags for the
// cluster TLS security profile. Metrics remain plain HTTP upstream and are out
// of scope.
//
// --tls-curve-preferences is set only when spec.Groups is non-empty (a Custom
// profile); otherwise trust-manager keeps Go's default groups, which include
// the hybrid post-quantum ML-KEM groups. Unlike cipher suites, curve
// preferences also apply to TLS 1.3. Cipher-suite flags are omitted for TLS 1.3.
func TrustManagerWebhookTLSArgs(spec *configv1.TLSProfileSpec) []string {
	if spec == nil {
		return []string{}
	}
	args := []string{"--tls-min-version=" + string(spec.MinTLSVersion)}
	if spec.MinTLSVersion != configv1.VersionTLS13 {
		args = append(args, "--tls-cipher-suites="+joinIANACiphers(spec.Ciphers))
	}
	if curves := curvePreferencesValue(spec); curves != "" {
		args = append(args, TrustManagerCurveArgKey+"="+curves)
	}
	return args
}

func joinIANACiphers(openSSLNames []string) string {
	iana := libgocrypto.OpenSSLToIANACipherSuites(openSSLNames)
	return strings.Join(iana, ",")
}

// ApplyToHTTPServingInfo sets MinTLSVersion and CipherSuites on serving info from
// a resolved cluster TLS profile. For TLS 1.3, cipher suites are cleared so
// library-go defaults are not re-applied over an intentional empty list when
// callers set MinTLSVersion first; callers should set both fields together and
// rely on WithServer's SetRecommended* only filling empty values.
func ApplyToHTTPServingInfo(serving *configv1.HTTPServingInfo, spec *configv1.TLSProfileSpec) error {
	if serving == nil {
		return fmt.Errorf("HTTPServingInfo is nil")
	}
	if spec == nil {
		return fmt.Errorf("TLS profile spec is nil")
	}
	serving.MinTLSVersion = string(spec.MinTLSVersion)
	if spec.MinTLSVersion == configv1.VersionTLS13 {
		// TLS 1.3 ignores CipherSuites in Go; leave empty so defaults are not
		// forced to Intermediate TLS 1.2 suites after MinTLSVersion is set.
		// Set a single TLS 1.3 suite name placeholder? No - empty means
		// SetRecommended will fill Intermediate ciphers. To prevent that,
		// set Modern profile's TLS 1.3 cipher names explicitly when available.
		serving.CipherSuites = append([]string(nil), libgocrypto.OpenSSLToIANACipherSuites(spec.Ciphers)...)
		if len(serving.CipherSuites) == 0 {
			// Keep a non-empty list so SetRecommendedHTTPServingInfoDefaults does
			// not overwrite with Intermediate defaults; TLS 1.3 ignores these.
			serving.CipherSuites = []string{"TLS_AES_128_GCM_SHA256"}
		}
		return nil
	}
	iana := libgocrypto.OpenSSLToIANACipherSuites(spec.Ciphers)
	if len(spec.Ciphers) > 0 && len(iana) == 0 {
		return fmt.Errorf("no cipher suites after OpenSSL→IANA mapping")
	}
	serving.CipherSuites = iana
	return nil
}

// IstioCSRServingTLSArgs returns cert-manager-istio-csr flags for the gRPC serving
// listener: --serving-tls-min-version and repeated --serving-tls-cipher-suites
// (cert-manager-istio-csr v0.18.0+).
//
// TLS 1.3 omits cipher flags. --serving-tls-curve-preferences is set only when
// spec.Groups is non-empty (a Custom profile); otherwise the operand keeps Go's
// default groups, including hybrid post-quantum ML-KEM exchanges.
//
// cert-manager-istio-csr rejects a serving minimum below TLS 1.2 at startup.
// VersionTLS10 and VersionTLS11, including the built-in Old profile and Custom
// profiles that set those versions, return an error so the caller does not
// roll out a deployment the operand cannot start.
//
// For TLS 1.2, a non-empty cipher list that maps to no IANA names returns an
// error so the operand is not left on Go's default (broader) suites.
func IstioCSRServingTLSArgs(spec *configv1.TLSProfileSpec) ([]string, error) {
	if spec == nil {
		return []string{}, nil
	}
	switch spec.MinTLSVersion {
	case configv1.VersionTLS10, configv1.VersionTLS11:
		return nil, fmt.Errorf("minimum TLS version %s is not supported by istio-csr; VersionTLS12 or higher is required", spec.MinTLSVersion)
	}
	args := []string{"--serving-tls-min-version=" + string(spec.MinTLSVersion)}
	if spec.MinTLSVersion != configv1.VersionTLS13 {
		iana := libgocrypto.OpenSSLToIANACipherSuites(spec.Ciphers)
		if len(spec.Ciphers) > 0 && len(iana) == 0 {
			return nil, fmt.Errorf("no cipher suites after OpenSSL→IANA mapping")
		}
		for _, cipher := range iana {
			args = append(args, "--serving-tls-cipher-suites="+cipher)
		}
	}
	if curves := curvePreferencesValue(spec); curves != "" {
		args = append(args, IstioCSRCurveArgKey+"="+curves)
	}
	return args, nil
}
