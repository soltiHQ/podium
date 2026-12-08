package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/soltiHQ/control-plane/internal/cluster"
	"github.com/soltiHQ/control-plane/internal/config"
	"golang.org/x/crypto/bcrypt"
)

const (
	agentAuthDisabledWarning = "agent authentication disabled: any host that reaches the agents' gRPC listener can register agents"
	openDiscoveryWarning     = "agent authentication covers enrolled agents only: the first request of an unknown agent ID enrolls it, so set SOLTI_AGENT_AUTH_ENROLL_SECRET or tls.server.client_ca_file, or keep the agents' gRPC listener reachable only from agent networks"
	// plaintextForwardingWarning is the startup warning of a raft node that
	// forwards to the leader in plaintext.
	plaintextForwardingWarning = "raft forwarding runs plaintext: without tls.server a follower forwards the writes it gets, logins, cookies and tokens included, to the leader over plain HTTP and gRPC; set tls.server on every node, tls.forward.ca_file to the CA of the nodes' server certificates, and tls.forward.server_name to a name every one of them carries when the nodes' addresses change"
)

// forwardingWarnings returns the messages of the startup warnings about
// plaintext forwards, of any backend, found in a JSON log.
func forwardingWarnings(t *testing.T, logs []byte) []string {
	t.Helper()
	var out []string
	for _, line := range bytes.Split(bytes.TrimSpace(logs), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) != nil || entry["level"] != "warn" {
			continue
		}
		if msg, _ := entry["message"].(string); strings.Contains(msg, " forwarding runs plaintext: ") {
			out = append(out, msg)
		}
	}
	return out
}

// A raft node and a replica of the database mode say at start, once, that
// without tls.server a follower forwards the writes it gets, logins, cookies and
// tokens included, to the leader in plaintext. With tls.server there is nothing
// to say.
func TestElectedNodesWarnOfPlaintextForwarding(t *testing.T) {
	for _, tc := range []struct {
		name      string
		backend   cluster.Backend
		serverTLS bool
		want      []string
	}{
		{name: "raft plaintext", backend: cluster.BackendRaft, want: []string{plaintextForwardingWarning}},
		{name: "raft tls", backend: cluster.BackendRaft, serverTLS: true},
		{name: "database plaintext", backend: cluster.BackendDatabase, want: []string{databaseForwardingWarning}},
		{name: "database tls", backend: cluster.BackendDatabase, serverTLS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			if tc.serverTLS {
				cfg.TLS.Server.CertFile, cfg.TLS.Server.KeyFile = "server.crt", "server.key"
			}
			var logs bytes.Buffer
			warnForwarding(zerolog.New(&logs), cfg, tc.backend)
			if got := forwardingWarnings(t, logs.Bytes()); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("warnings %q, want %q", got, tc.want)
			}
		})
	}
}

// Memory forwards nothing, and says nothing about forwards: a node without
// TLS, which warns in raft mode, starts without the warning.
func TestMemoryWarnsOfNoForwarding(t *testing.T) {
	var logs bytes.Buffer
	cfg := config.Default()
	cfg.Auth.JWTSecret = strings.Repeat("memory-forwarding-secret", 2)
	a, err := New(context.Background(), cfg, zerolog.New(&logs), WithPasswordCost(bcrypt.MinCost))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := forwardingWarnings(t, logs.Bytes()); len(got) != 0 {
		t.Fatalf("memory warned %q", got)
	}
}

// discoveryWarnings returns the startup warnings about who can register
// agents, found in a JSON log.
func discoveryWarnings(t *testing.T, logs []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(logs), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) != nil || entry["level"] != "warn" {
			continue
		}
		if msg := entry["message"]; msg == agentAuthDisabledWarning || msg == openDiscoveryWarning {
			out = append(out, entry)
		}
	}
	return out
}

// Startup says who can register agents. With agent auth off, any host that
// reaches the agents' gRPC listener. With it on, enrolled agents must present
// their token, but any host can still enroll a new agent ID unless an enrollment
// secret or client certificates keep it out.
func TestNewWarnsWhoCanRegisterAgents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		require bool
		want    string
	}{{"required", true, openDiscoveryWarning}, {"disabled", false, agentAuthDisabledWarning}} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := config.Default()
			cfg.Auth.JWTSecret = strings.Repeat("agent-auth-test-secret", 2)
			cfg.AgentAuth.Require = tc.require
			a, err := New(context.Background(), cfg, zerolog.New(&logs), WithPasswordCost(bcrypt.MinCost))
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Shutdown(context.Background()); err != nil {
				t.Fatal(err)
			}
			warnings := discoveryWarnings(t, logs.Bytes())
			if len(warnings) != 1 || warnings[0]["message"] != tc.want {
				t.Fatalf("discovery warnings %v, want one: %q", warnings, tc.want)
			}
			if tc.require && warnings[0]["grpc_addr"] != ":50051" {
				t.Fatalf("warning %v does not name the agents' gRPC listener :50051", warnings[0])
			}
		})
	}
}

// Client certificates keep hosts without one out of enrollment, so with agent
// auth on there is nothing to warn about.
func TestOpenDiscoveryWarningSkipsClientCertificates(t *testing.T) {
	cfg := config.Default()
	cfg.TLS.Server.ClientCAFile = "agents-ca.pem"
	var logs bytes.Buffer
	warnOpenDiscovery(zerolog.New(&logs), cfg)
	if warnings := discoveryWarnings(t, logs.Bytes()); len(warnings) != 0 {
		t.Fatalf("discovery warnings with client certificates required: %v", warnings)
	}

	cfg.AgentAuth.Require = false
	warnOpenDiscovery(zerolog.New(&logs), cfg)
	if warnings := discoveryWarnings(t, logs.Bytes()); len(warnings) != 1 || warnings[0]["message"] != agentAuthDisabledWarning {
		t.Fatalf("discovery warnings with agent auth off: %v, want %q", warnings, agentAuthDisabledWarning)
	}
}

// An enrollment secret keeps hosts without a derived token out of enrollment
// as client certificates keep out hosts without one: with agent auth on there
// is nothing to warn about. With agent auth off the secret does nothing, and
// the warning says so.
func TestOpenDiscoveryWarnSilencedBySecret(t *testing.T) {
	secret := strings.Repeat("s", 32)
	for _, tc := range []struct {
		name, secret, clientCA string
		require                bool
		want                   string // the one warning, or "" for none
	}{
		{name: "neither", require: true, want: openDiscoveryWarning},
		{name: "secret", secret: secret, require: true},
		{name: "client CA", clientCA: "agents-ca.pem", require: true},
		{name: "secret and client CA", secret: secret, clientCA: "agents-ca.pem", require: true},
		{name: "secret with agent auth off", secret: secret, want: agentAuthDisabledWarning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.AgentAuth.Require = tc.require
			cfg.AgentAuth.EnrollSecret = tc.secret
			cfg.TLS.Server.ClientCAFile = tc.clientCA
			var logs bytes.Buffer
			warnOpenDiscovery(zerolog.New(&logs), cfg)
			warnings := discoveryWarnings(t, logs.Bytes())
			switch {
			case tc.want == "" && len(warnings) != 0:
				t.Fatalf("discovery warnings %v, want none", warnings)
			case tc.want != "" && (len(warnings) != 1 || warnings[0]["message"] != tc.want):
				t.Fatalf("discovery warnings %v, want one: %q", warnings, tc.want)
			}
			if strings.Contains(logs.String(), secret) {
				t.Fatalf("startup log shows the secret: %s", logs.String())
			}
		})
	}
}
