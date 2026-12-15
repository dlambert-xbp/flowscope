package settings

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/dlambert-xbp/flowscope/internal/snmpx"
	"github.com/dlambert-xbp/flowscope/internal/ssopolicy"
)

const oidcSingletonID = "singleton"

// LoginFlowStatusPhase2 is the user-visible message we attach to OIDC
// reads. Centralised here so the api and the UI agree on the wording
// without one hard-coding it.
const LoginFlowStatusPhase2 = "Phase 2 — login flow not yet active. Configure here so it's ready for the rollout."

func newOIDCStore(conn driver.Conn, crypter *snmpx.Crypter) OIDCStore {
	return &chOIDCStore{conn: conn, crypter: crypter}
}

type chOIDCStore struct {
	conn    driver.Conn
	crypter *snmpx.Crypter
}

// DefaultOIDCConfig is the config of an install that has never saved
// one: disabled, nobody allowed, scope read, verified email required.
func DefaultOIDCConfig() *OIDCConfig {
	verified := true
	return &OIDCConfig{
		AllowedDomains:       []string{},
		DefaultScope:         ssopolicy.ScopeRead,
		AdminEmails:          []string{},
		RequireEmailVerified: &verified,
		LoginFlowStatus:      LoginFlowStatusPhase2,
	}
}

// NormalizeOIDC validates c and rewrites it into the form that is
// stored: connection fields trimmed, allowed domains and admin emails
// lower-cased and de-duplicated (never nil), an empty default scope
// set to "read", and an absent require_email_verified set to true.
//
// It refuses, with a message meant for the operator:
//
//   - a domain that is not a plausible DNS name;
//   - a default scope other than read, write or admin;
//   - an admin email that is not an address in an allowed domain;
//   - enabled without issuer, client id and redirect URI;
//   - enabled without any allowed domain, which would be a login page
//     nobody can pass.
//
// A disabled config may be saved incomplete. NormalizeOIDC is pure and
// idempotent; the api calls it before Set to answer with the stored
// form, and Set calls it again so no caller can store an unchecked row.
func NormalizeOIDC(c *OIDCConfig) error {
	c.Issuer = strings.TrimSpace(c.Issuer)
	c.ClientID = strings.TrimSpace(c.ClientID)
	c.RedirectURI = strings.TrimSpace(c.RedirectURI)

	domains, err := ssopolicy.NormalizeDomains(c.AllowedDomains)
	if err != nil {
		return fmt.Errorf("oidc: allowed_domains: %w", err)
	}
	c.AllowedDomains = domains

	c.DefaultScope = strings.TrimSpace(c.DefaultScope)
	if c.DefaultScope == "" {
		c.DefaultScope = ssopolicy.ScopeRead
	}
	if !ssopolicy.ValidScope(c.DefaultScope) {
		return fmt.Errorf("oidc: default_scope: %q is not one of read, write, admin", c.DefaultScope)
	}

	admins, err := ssopolicy.NormalizeAdminEmails(c.AdminEmails, c.AllowedDomains)
	if err != nil {
		return fmt.Errorf("oidc: admin_emails: %w", err)
	}
	c.AdminEmails = admins

	if c.RequireEmailVerified == nil {
		verified := true
		c.RequireEmailVerified = &verified
	}

	if c.Enabled {
		if c.Issuer == "" || c.ClientID == "" || c.RedirectURI == "" {
			return fmt.Errorf("oidc: enabled requires issuer, client_id, redirect_uri")
		}
		if len(c.AllowedDomains) == 0 {
			return fmt.Errorf("oidc: allowed_domains: add at least one allowed email domain before enabling sign-in; with none, nobody could sign in")
		}
	}
	c.SignInBlocked = false
	return nil
}

func (s *chOIDCStore) Get(ctx context.Context) (*OIDCConfig, error) {
	const q = `
SELECT enabled, issuer, client_id,
       length(client_secret_ct) > 0 AS has_secret,
       redirect_uri, scopes, updated_at, updated_by,
       allowed_domains, default_scope, admin_emails, require_email_verified
FROM oidc_config FINAL WHERE id = ?`
	var (
		c              OIDCConfig
		enabled        uint8
		hasSecret      uint8
		requireVerifed uint8
	)
	err := s.conn.QueryRow(ctx, q, oidcSingletonID).Scan(
		&enabled, &c.Issuer, &c.ClientID, &hasSecret,
		&c.RedirectURI, &c.Scopes, &c.UpdatedAt, &c.UpdatedBy,
		&c.AllowedDomains, &c.DefaultScope, &c.AdminEmails, &requireVerifed,
	)
	if err != nil {
		if err.Error() == "sql: no rows in result set" {
			// Return default empty config so the UI can render a fresh
			// form on first load.
			return DefaultOIDCConfig(), nil
		}
		return nil, fmt.Errorf("oidc: get: %w", err)
	}
	c.Enabled = enabled == 1
	c.HasSecret = hasSecret == 1
	if c.AllowedDomains == nil {
		c.AllowedDomains = []string{}
	}
	if c.AdminEmails == nil {
		c.AdminEmails = []string{}
	}
	// Anything but an explicit 0 requires verification.
	verified := requireVerifed != 0
	c.RequireEmailVerified = &verified
	c.SignInBlocked = c.Enabled && len(c.AllowedDomains) == 0
	c.LoginFlowStatus = LoginFlowStatusPhase2
	return &c, nil
}

func (s *chOIDCStore) Set(ctx context.Context, c OIDCConfig, actor string) error {
	if err := NormalizeOIDC(&c); err != nil {
		return err
	}

	var secretCT string
	switch {
	case c.ClientSecret != "":
		if s.crypter == nil {
			return ErrSecretsDisabled
		}
		ct, err := s.crypter.Encrypt(c.ClientSecret)
		if err != nil {
			return fmt.Errorf("oidc: encrypt secret: %w", err)
		}
		secretCT = ct
	case c.HasSecret:
		// Preserve existing
		const q = `SELECT client_secret_ct FROM oidc_config FINAL WHERE id = ?`
		_ = s.conn.QueryRow(ctx, q, oidcSingletonID).Scan(&secretCT)
	}

	if c.Scopes == "" {
		c.Scopes = "openid email profile"
	}
	enabled := uint8(0)
	if c.Enabled {
		enabled = 1
	}
	requireVerified := uint8(1)
	if !*c.RequireEmailVerified {
		requireVerified = 0
	}
	const ins = `
INSERT INTO oidc_config
   (id, enabled, issuer, client_id, client_secret_ct, redirect_uri, scopes, updated_at, updated_by,
    allowed_domains, default_scope, admin_emails, require_email_verified)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if err := s.conn.Exec(ctx, ins,
		oidcSingletonID, enabled, c.Issuer, c.ClientID, secretCT,
		c.RedirectURI, c.Scopes, time.Now().UTC(), actorOr(actor),
		c.AllowedDomains, c.DefaultScope, c.AdminEmails, requireVerified,
	); err != nil {
		return fmt.Errorf("oidc: insert: %w", err)
	}
	return nil
}
