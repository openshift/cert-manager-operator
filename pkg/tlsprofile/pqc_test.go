package tlsprofile

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
)

func customProfile(minVersion configv1.TLSProtocolVersion, groups ...configv1.TLSGroup) *configv1.TLSSecurityProfile {
	return &configv1.TLSSecurityProfile{
		Type: configv1.TLSProfileCustomType,
		Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
			Ciphers:       []string{"ECDHE-ECDSA-AES128-GCM-SHA256"},
			MinTLSVersion: minVersion,
			Groups:        groups,
		}},
	}
}

func mustEffectiveSpec(t *testing.T, profile *configv1.TLSSecurityProfile) *configv1.TLSProfileSpec {
	t.Helper()
	spec, err := EffectiveSpec(profile)
	if err != nil {
		t.Fatalf("EffectiveSpec: %v", err)
	}
	return spec
}

// Built-in profiles list a subset of Go's default groups; honoring them would
// drop SecP256r1MLKEM768 and SecP384r1MLKEM1024.
func TestEffectiveSpecBuiltinProfilesDropGroups(t *testing.T) {
	for _, typ := range []configv1.TLSProfileType{
		configv1.TLSProfileOldType, configv1.TLSProfileIntermediateType, configv1.TLSProfileModernType,
	} {
		spec, err := EffectiveSpec(&configv1.TLSSecurityProfile{Type: typ})
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if spec.Groups != nil {
			t.Errorf("%s: Groups = %v, want nil so Go defaults apply", typ, spec.Groups)
		}
		if len(configv1.TLSProfiles[typ].Groups) == 0 {
			t.Errorf("%s: built-in profile Groups was mutated", typ)
		}
	}
	spec := mustEffectiveSpec(t, nil)
	if spec.Groups != nil {
		t.Errorf("nil profile: Groups = %v, want nil", spec.Groups)
	}
}

func TestCurvePreferences(t *testing.T) {
	tests := []struct {
		name   string
		groups []configv1.TLSGroup
		want   []tls.CurveID
	}{
		{name: "unset", want: nil},
		{
			name:   "CNSA 2.0",
			groups: []configv1.TLSGroup{configv1.TLSGroupSecP384r1MLKEM1024},
			want:   []tls.CurveID{tls.SecP384r1MLKEM1024},
		},
		{
			name: "order kept",
			groups: []configv1.TLSGroup{
				configv1.TLSGroupSecP256r1MLKEM768, configv1.TLSGroupX25519MLKEM768, configv1.TLSGroupSecP256r1,
			},
			want: []tls.CurveID{tls.SecP256r1MLKEM768, tls.X25519MLKEM768, tls.CurveP256},
		},
		{
			name:   "unrecognized dropped",
			groups: []configv1.TLSGroup{"bogus", configv1.TLSGroupX25519},
			want:   []tls.CurveID{tls.X25519},
		},
		{name: "only unrecognized falls back to defaults", groups: []configv1.TLSGroup{"bogus"}, want: nil},
	}
	// FIPS filtering is covered by TestCurvePreferencesFIPS; pin it off so
	// these expectations hold when the test process runs in FIPS mode.
	orig := fipsEnabled
	fipsEnabled = func() bool { return false }
	t.Cleanup(func() { fipsEnabled = orig })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := EffectiveSpec(customProfile(configv1.VersionTLS12, tt.groups...))
			if err != nil {
				t.Fatal(err)
			}
			got := CurvePreferences(spec)
			if !slices.Equal(got, tt.want) || (tt.want == nil) != (got == nil) {
				t.Errorf("CurvePreferences = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestOperandCurveArgs(t *testing.T) {
	custom := mustEffectiveSpec(t, customProfile(configv1.VersionTLS13,
		configv1.TLSGroupSecP384r1MLKEM1024, configv1.TLSGroupSecP384r1))
	intermediate := mustEffectiveSpec(t, nil)

	// 4589 = SecP384r1MLKEM1024, 24 = P-384.
	const want = "=4589,24"

	tm := TrustManagerWebhookTLSArgs(custom)
	if !slices.Contains(tm, TrustManagerCurveArgKey+want) {
		t.Errorf("trust-manager args %v missing %s%s", tm, TrustManagerCurveArgKey, want)
	}
	ic, err := IstioCSRServingTLSArgs(custom)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ic, IstioCSRCurveArgKey+want) {
		t.Errorf("istio-csr args %v missing %s%s", ic, IstioCSRCurveArgKey, want)
	}

	tm = TrustManagerWebhookTLSArgs(intermediate)
	ic, _ = IstioCSRServingTLSArgs(intermediate)
	for _, a := range append(tm, ic...) {
		if strings.Contains(a, "curve-preferences") {
			t.Errorf("built-in profile must not set curve flags, got %q", a)
		}
	}
}

// handshake returns the key exchange negotiated between a server and client
// built from the given configs over an in-memory pipe.
func handshake(t *testing.T, server, client *tls.Config) tls.CurveID {
	t.Helper()
	curve, err := tryHandshake(t, server, client)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	return curve
}

// tryHandshake is handshake without failing the test on a handshake error.
func tryHandshake(t *testing.T, server, client *tls.Config) (tls.CurveID, error) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		DNSNames:              []string{"localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	server.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	client.RootCAs = roots
	client.ServerName = "localhost"

	sc, cc := net.Pipe()
	defer sc.Close()
	defer cc.Close()
	errc := make(chan error, 1)
	go func() { errc <- tls.Server(sc, server).Handshake() }()
	conn := tls.Client(cc, client)
	clientErr := conn.Handshake()
	if clientErr != nil {
		// Unblock the server side, which may be waiting on the pipe.
		cc.Close()
	}
	serverErr := <-errc
	if clientErr != nil {
		return 0, clientErr
	}
	if serverErr != nil {
		return 0, serverErr
	}
	return conn.ConnectionState().CurveID, nil
}

// TestPQCKeyExchangeRegression fails if the default profile stops negotiating a
// hybrid post-quantum group, for example after a go directive downgrade,
// GODEBUG=tlsmlkem=0, or a hard-coded CurvePreferences list.
func TestPQCKeyExchangeRegression(t *testing.T) {
	intermediate := mustEffectiveSpec(t, nil)
	client, err := ClientTLSConfig(intermediate, nil)
	if err != nil {
		t.Fatal(err)
	}
	if client.CurvePreferences != nil {
		t.Fatalf("default profile CurvePreferences = %v, want nil (Go defaults)", client.CurvePreferences)
	}
	if got := handshake(t, &tls.Config{}, client); got != tls.X25519MLKEM768 {
		t.Errorf("default profile negotiated %v, want X25519MLKEM768", got)
	}

	// A Custom CNSA 2.0 style profile must negotiate ML-KEM-1024.
	cnsa := mustEffectiveSpec(t, customProfile(configv1.VersionTLS13, configv1.TLSGroupSecP384r1MLKEM1024))
	client, err = ClientTLSConfig(cnsa, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := handshake(t, &tls.Config{}, client); got != tls.SecP384r1MLKEM1024 {
		t.Errorf("CNSA 2.0 profile negotiated %v, want SecP384r1MLKEM1024", got)
	}
}

// TestPQCCustomGroupsEnforced checks the negative side of a Custom profile: a
// client restricted to ML-KEM-1024 must not fall back to a classical group
// when the peer offers only X25519.
func TestPQCCustomGroupsEnforced(t *testing.T) {
	cnsa := mustEffectiveSpec(t, customProfile(configv1.VersionTLS13, configv1.TLSGroupSecP384r1MLKEM1024))
	client, err := ClientTLSConfig(cnsa, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}}
	if curve, err := tryHandshake(t, server, client); err == nil {
		t.Fatalf("handshake succeeded with %v; want failure when the peer lacks SecP384r1MLKEM1024", curve)
	}
}

func TestCurvePreferencesFIPS(t *testing.T) {
	tests := []struct {
		name   string
		fips   bool
		groups []configv1.TLSGroup
		want   []tls.CurveID
	}{
		{
			name:   "FIPS drops X25519MLKEM768 and keeps NIST hybrids",
			fips:   true,
			groups: []configv1.TLSGroup{configv1.TLSGroupX25519MLKEM768, configv1.TLSGroupSecP384r1MLKEM1024},
			want:   []tls.CurveID{tls.SecP384r1MLKEM1024},
		},
		{
			name:   "FIPS with only X25519MLKEM768 falls back to Go defaults",
			fips:   true,
			groups: []configv1.TLSGroup{configv1.TLSGroupX25519MLKEM768},
			want:   nil,
		},
		{
			name:   "non-FIPS keeps X25519MLKEM768",
			fips:   false,
			groups: []configv1.TLSGroup{configv1.TLSGroupX25519MLKEM768},
			want:   []tls.CurveID{tls.X25519MLKEM768},
		},
	}
	orig := fipsEnabled
	t.Cleanup(func() { fipsEnabled = orig })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fipsEnabled = func() bool { return tt.fips }
			spec, err := EffectiveSpec(customProfile(configv1.VersionTLS13, tt.groups...))
			if err != nil {
				t.Fatal(err)
			}
			got := CurvePreferences(spec)
			if !slices.Equal(got, tt.want) || (tt.want == nil) != (got == nil) {
				t.Errorf("CurvePreferences = %#v, want %#v", got, tt.want)
			}
		})
	}
}
