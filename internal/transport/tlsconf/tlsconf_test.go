package tlsconf

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSelfSigned(t *testing.T) (certPath, keyPath string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	writePEM(t, certPath, "CERTIFICATE", der)
	writePEM(t, keyPath, "PRIVATE KEY", keyDER)
	return certPath, keyPath
}

func writePEM(t *testing.T, path, typ string, der []byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	if err := pem.Encode(f, &pem.Block{Type: typ, Bytes: der}); err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}
}

func TestServerConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     ServerConfig
		wantErr bool
	}{
		{"empty is ok (plaintext)", ServerConfig{}, false},
		{"cert+key ok", ServerConfig{CertFile: "c", KeyFile: "k"}, false},
		{"cert without key", ServerConfig{CertFile: "c"}, true},
		{"key without cert", ServerConfig{KeyFile: "k"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.Validate(); (err != nil) != tt.wantErr {
				t.Fatalf("Validate() err = %v, wantErr = %v", err, tt.wantErr)
			}
		})
	}
}

func TestServerConfigBuildDisabled(t *testing.T) {
	cfg, err := ServerConfig{}.Build()
	if err != nil || cfg != nil {
		t.Fatalf("disabled Build() = (%v, %v), want (nil, nil)", cfg, err)
	}
}

func TestServerConfigBuild(t *testing.T) {
	cert, key := writeSelfSigned(t)
	cfg, err := ServerConfig{CertFile: cert, KeyFile: key}.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(cfg.Certificates) != 1 {
		t.Fatalf("Certificates = %d, want 1", len(cfg.Certificates))
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS1.2", cfg.MinVersion)
	}
	if cfg.ClientAuth != tls.NoClientCert {
		t.Fatalf("ClientAuth = %v, want NoClientCert (no mTLS)", cfg.ClientAuth)
	}
}

// A forward's server name is a host name a certificate can carry, as a DNS
// subject alternative name, or an IP address: anything else fails, so that a
// follower never starts with a name no leader's certificate can match.
func TestForwardConfigValidate(t *testing.T) {
	for _, name := range []string{
		"", "podium", "podium.podium.svc", "podium.podium.svc.cluster.local", "podium-agents.ns-1.svc",
		"10.0.0.1", "::1", "fd00::1", strings.Repeat("a", 63) + ".svc",
	} {
		if err := (ForwardConfig{ServerName: name}).Validate(); err != nil {
			t.Errorf("Validate() of server_name %q = %v, want nil", name, err)
		}
	}
	for _, name := range []string{
		"podium.svc.", ".podium.svc", "podium..svc", "*.podium.svc", "pod_ium.svc", "-podium.svc", "podium-.svc",
		"podium.svc:8080", "[::1]", "https://podium.svc", "podium svc", " podium.svc", strings.Repeat("a", 64) + ".svc",
		strings.Repeat("a.", 127) + "aa",
	} {
		if err := (ForwardConfig{ServerName: name}).Validate(); err == nil {
			t.Errorf("Validate() of server_name %q = nil, want an error", name)
		}
	}
}

// The forwards to the leader verify its certificate against tls.forward's CA,
// or the system roots without one, for its server name, or the leader's host
// without one, and present no client certificate. With neither set there is
// no configuration: nil, the system roots for the leader's host. A CA that
// cannot be read, or holds no certificate, fails.
func TestForwardConfigBuild(t *testing.T) {
	forwardCA, _ := writeSelfSigned(t)
	pool := x509.NewCertPool()
	bundle, err := os.ReadFile(forwardCA)
	if err != nil {
		t.Fatal(err)
	}
	if !pool.AppendCertsFromPEM(bundle) {
		t.Fatal("no certificate in the test CA")
	}

	t.Run("nothing set", func(t *testing.T) {
		if cfg, err := (ForwardConfig{}).Build(); err != nil || cfg != nil {
			t.Fatalf("Build() = (%v, %v), want (nil, nil)", cfg, err)
		}
	})
	for _, tc := range []struct {
		name  string
		cfg   ForwardConfig
		roots *x509.CertPool
	}{
		{"a server name alone", ForwardConfig{ServerName: "podium.podium.svc"}, nil},
		{"a CA alone", ForwardConfig{CAFile: forwardCA}, pool},
		{"a CA and a server name", ForwardConfig{CAFile: forwardCA, ServerName: "podium.podium.svc"}, pool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := tc.cfg.Build()
			switch {
			case err != nil:
				t.Fatal(err)
			case cfg == nil || cfg.MinVersion != tls.VersionTLS12:
				t.Fatalf("Build() = %+v, want TLS 1.2 at least", cfg)
			case tc.roots == nil && cfg.RootCAs != nil, tc.roots != nil && !cfg.RootCAs.Equal(tc.roots):
				t.Fatalf("Build() roots = %v, want those of %q, the system roots without it", cfg.RootCAs, tc.cfg.CAFile)
			case cfg.ServerName != tc.cfg.ServerName:
				t.Fatalf("Build() server name = %q, want %q", cfg.ServerName, tc.cfg.ServerName)
			case len(cfg.Certificates) != 0 || cfg.GetClientCertificate != nil:
				t.Fatal("Build() presents a client certificate, want none")
			}
		})
	}

	empty := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(empty, []byte("-----BEGIN PRIVATE KEY-----\neA==\n-----END PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, file, want string }{
		{"a CA that cannot be read", forwardCA + ".missing", "no such file"},
		{"a CA without a certificate", empty, "no certificates found in " + empty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := (ForwardConfig{CAFile: tc.file}).Build(); err == nil || !strings.Contains(err.Error(), "tls forward: CA") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build() = %v, want an error of the forward CA saying %q", err, tc.want)
			}
		})
	}
}
