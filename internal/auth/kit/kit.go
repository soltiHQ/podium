// Package kit is the composition root for the authentication subsystem.
//
// It wires together independently-developed pieces (JWT issuance/verification,
// session service, RBAC resolver, password provider, login rate limiter,
// device cookies) into a single [Auth] aggregate ready for use by
// HTTP/transport layers.
//
// Kit lives in a sub-package because providers under internal/auth/providers/*
// import the parent internal/auth package for sentinel errors; placing the
// composition root in the parent would form an import cycle.
package kit

import (
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/internal/auth"
	"github.com/soltiHQ/control-plane/internal/auth/devicecookie"
	"github.com/soltiHQ/control-plane/internal/auth/providers"
	passwordprovider "github.com/soltiHQ/control-plane/internal/auth/providers/password"
	"github.com/soltiHQ/control-plane/internal/auth/ratelimit"
	"github.com/soltiHQ/control-plane/internal/auth/rbac"
	"github.com/soltiHQ/control-plane/internal/auth/session"
	"github.com/soltiHQ/control-plane/internal/auth/token"
	"github.com/soltiHQ/control-plane/internal/auth/token/jwt"
	"github.com/soltiHQ/control-plane/internal/storage"
)

// Auth aggregates fully configured authentication components.
type Auth struct {
	// Clock used by token issuance and verification.
	Clock token.Clock

	// Limiter counts failed logins, and logins in flight, per account and
	// per client IP, or per known device. The agent API gets its own
	// instance from [NewLimiter].
	Limiter *ratelimit.Limiter

	// Devices issues and checks device cookies, which let a browser that
	// logged in before count its login attempts apart from the account.
	Devices *devicecookie.Signer

	// Session provides login, refresh, and revoke operations.
	Session *session.Service

	// Verifier validates incoming access tokens.
	Verifier *jwt.HSVerifier
}

// NewLimiter returns a failure limiter configured from cfg: rate_attempts
// failures, each within rate_window of the previous one, block a key for
// rate_window.
func NewLimiter(cfg auth.Config) *ratelimit.Limiter {
	cfg = cfg.WithDefaults()
	return ratelimit.New(ratelimit.Config{
		MaxAttempts: cfg.RateAttempts,
		Window:      cfg.RateWindow,
		BlockWindow: cfg.RateWindow,
	})
}

// New constructs a fully wired authentication stack. passwordCost is the
// bcrypt cost of the password provider's dummy hash; it must match the cost
// passwords are stored with, so production passes credentials.DefaultBcryptCost.
func New(store storage.Storage, cfg auth.Config, passwordCost int) *Auth {
	cfg = cfg.WithDefaults()

	var (
		clock   = token.RealClock()
		secretb = []byte(cfg.JWTSecret)

		verifier = jwt.NewHSVerifier(cfg.Issuer, cfg.Audience, secretb, clock)
		issuerHS = jwt.NewHSIssuer(secretb, clock)
		resolver = rbac.NewResolver(store)

		sesCfg = session.Config{
			Audience:      cfg.Audience,
			Issuer:        cfg.Issuer,
			AccessTTL:     cfg.AccessTTL,
			RefreshTTL:    cfg.RefreshTTL,
			RotateRefresh: cfg.RotateRefresh,
		}
	)
	return &Auth{
		Clock:    clock,
		Verifier: verifier,
		Session: session.New(
			store,
			issuerHS,
			clock,
			sesCfg,
			resolver,
			map[enum.Auth]providers.Provider{
				enum.Password: passwordprovider.New(store, passwordCost),
			},
		),
		Limiter: NewLimiter(cfg),
		Devices: devicecookie.NewSigner(secretb),
	}
}
