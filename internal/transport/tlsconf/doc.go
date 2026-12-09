// Package tlsconf builds *tls.Config for the control-plane's servers and for a follower's forwards to the leader from file-based PEM configuration.
//
//   - ServerConfig - the CP's serving identity (cert+key) on the UI and API listener and the agents' gRPC listener; it asks for no client certificate.
//   - ForwardConfig - a follower forwarding a write to the leader: a CA bundle and a server name that verify the leader's certificate
//     in place of the system roots and the leader's host.
//
// The Build methods return (nil, nil) when TLS is not configured;
// callers transparently fall back to plaintext - TLS is opt-in.
package tlsconf
