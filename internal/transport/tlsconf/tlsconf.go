package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
)

// ServerConfig is the server-side TLS configuration (PEM file paths).
type ServerConfig struct {
	// CertFile is the PEM server certificate chain (leaf first).
	CertFile string `yaml:"cert_file"`
	// KeyFile is the PEM private key for CertFile.
	KeyFile string `yaml:"key_file"`
}

// Enabled reports whether server TLS is configured.
func (c ServerConfig) Enabled() bool { return c.CertFile != "" }

// Validate checks for structurally invalid combinations.
func (c ServerConfig) Validate() error {
	if (c.CertFile == "") != (c.KeyFile == "") {
		return errors.New("tls server: cert_file and key_file must be set together")
	}
	return nil
}

// Build returns the server *tls.Config, or (nil, nil) when TLS is disabled. It
// asks clients for no certificate: browsers and agents alike.
func (c ServerConfig) Build() (*tls.Config, error) {
	if !c.Enabled() {
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("tls server: load keypair: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}, nil
}

// ForwardConfig is how a follower checks the leader it forwards a write to,
// over TLS, as it does with tls.server set. CAFile, when set, holds the roots
// that verify the leader's certificate, in place of the system roots.
// ServerName, when set, is the name the leader's certificate must carry, in
// place of the host of the leader's advertise address: one name, such as the
// Service's, that every replica's certificate carries, where a replica's
// address, a pod IP, changes. A follower presents no client certificate.
type ForwardConfig struct {
	CAFile     string `yaml:"ca_file"`
	ServerName string `yaml:"server_name"`
}

// Enabled reports whether a forward setting is set.
func (c ForwardConfig) Enabled() bool { return c.CAFile != "" || c.ServerName != "" }

// Validate checks ServerName, when set: a DNS name of letters, digits and
// hyphens, without a wildcard or a trailing dot, or an IP address, as a
// certificate names a host. A name that is neither could match no certificate.
func (c ForwardConfig) Validate() error {
	if c.ServerName != "" && !hostName(c.ServerName) {
		return errors.New("tls forward: server_name is neither a DNS name nor an IP address")
	}
	return nil
}

// Build returns the client *tls.Config of the forwards to the leader: the
// certificates of CAFile as its roots when CAFile is set, and ServerName as its
// server name. Without a forward setting it returns (nil, nil): the follower
// verifies the leader against the system roots, for the leader's host.
func (c ForwardConfig) Build() (*tls.Config, error) {
	if !c.Enabled() {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.ServerName}
	if c.CAFile != "" {
		pool, err := loadCAPool(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("tls forward: CA: %w", err)
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

// hostName reports whether name is an IP address, or a DNS name: labels of 1
// to 63 letters, digits and hyphens, none at a label's start or end, joined by
// dots, 253 characters at most.
func hostName(name string) bool {
	if net.ParseIP(name) != nil {
		return true
	}
	if len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !hostNameChar(r) {
				return false
			}
		}
	}
	return true
}

// hostNameChar reports whether r may stand in a label of a DNS name: a letter, a digit or a hyphen.
func hostNameChar(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
}

// loadCAPool reads a PEM CA bundle into a *x509.CertPool.
func loadCAPool(path string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificates found in %s", path)
	}
	return pool, nil
}
