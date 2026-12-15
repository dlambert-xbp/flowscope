package settings

import (
	"reflect"
	"strings"
	"testing"
)

func boolPtr(b bool) *bool { return &b }

// validOIDC is a config that passes validation as it is.
func validOIDC() OIDCConfig {
	return OIDCConfig{
		Enabled:        true,
		Issuer:         "https://idp.example.com",
		ClientID:       "client-1",
		RedirectURI:    "https://flowscope.example.com/auth/callback",
		AllowedDomains: []string{"example.com"},
		DefaultScope:   "read",
	}
}

func TestNormalizeOIDC_StoredForm(t *testing.T) {
	c := validOIDC()
	c.Issuer = "  https://idp.example.com  "
	c.AllowedDomains = []string{" Example.COM ", "@example.org", "example.com", ""}
	c.AdminEmails = []string{" Root@Example.com", "root@example.com", "ops@EXAMPLE.org", " "}
	c.DefaultScope = ""
	c.RequireEmailVerified = nil
	c.SignInBlocked = true // read-only: a client cannot set it

	if err := NormalizeOIDC(&c); err != nil {
		t.Fatalf("NormalizeOIDC: %v", err)
	}
	if c.Issuer != "https://idp.example.com" {
		t.Errorf("issuer = %q, want it trimmed", c.Issuer)
	}
	if want := []string{"example.com", "example.org"}; !reflect.DeepEqual(c.AllowedDomains, want) {
		t.Errorf("allowed_domains = %v, want %v", c.AllowedDomains, want)
	}
	if want := []string{"root@example.com", "ops@example.org"}; !reflect.DeepEqual(c.AdminEmails, want) {
		t.Errorf("admin_emails = %v, want %v", c.AdminEmails, want)
	}
	if c.DefaultScope != "read" {
		t.Errorf("default_scope = %q, want an omitted scope to be read", c.DefaultScope)
	}
	if c.RequireEmailVerified == nil || !*c.RequireEmailVerified {
		t.Errorf("require_email_verified = %v, want an omitted value to be true", c.RequireEmailVerified)
	}
	if c.SignInBlocked {
		t.Errorf("sign_in_blocked survived normalisation")
	}

	// Idempotent: the stored form normalises to itself.
	again := c
	again.AllowedDomains = append([]string(nil), c.AllowedDomains...)
	again.AdminEmails = append([]string(nil), c.AdminEmails...)
	if err := NormalizeOIDC(&again); err != nil {
		t.Fatalf("second NormalizeOIDC: %v", err)
	}
	if !reflect.DeepEqual(again.AllowedDomains, c.AllowedDomains) || !reflect.DeepEqual(again.AdminEmails, c.AdminEmails) || again.DefaultScope != c.DefaultScope {
		t.Errorf("not idempotent: %+v then %+v", c, again)
	}
}

func TestNormalizeOIDC_KeepsAnExplicitFalse(t *testing.T) {
	c := validOIDC()
	c.RequireEmailVerified = boolPtr(false)
	if err := NormalizeOIDC(&c); err != nil {
		t.Fatalf("NormalizeOIDC: %v", err)
	}
	if c.RequireEmailVerified == nil || *c.RequireEmailVerified {
		t.Errorf("require_email_verified = %v, want the explicit false kept", c.RequireEmailVerified)
	}
}

func TestNormalizeOIDC_Accepts(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*OIDCConfig)
	}{
		{"the base config", func(*OIDCConfig) {}},
		{"scope write", func(c *OIDCConfig) { c.DefaultScope = "write" }},
		{"scope admin", func(c *OIDCConfig) { c.DefaultScope = "admin" }},
		{"admin email in an allowed domain", func(c *OIDCConfig) { c.AdminEmails = []string{"root@example.com"} }},
		{"disabled and empty", func(c *OIDCConfig) { *c = OIDCConfig{} }},
		{"disabled with no domains", func(c *OIDCConfig) { c.Enabled = false; c.AllowedDomains = nil }},
		{"disabled with domains staged", func(c *OIDCConfig) { c.Enabled = false; c.Issuer = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validOIDC()
			tc.mut(&c)
			if err := NormalizeOIDC(&c); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.AllowedDomains == nil || c.AdminEmails == nil {
				t.Errorf("lists must not be nil after normalisation: %+v", c)
			}
		})
	}
}

func TestNormalizeOIDC_Refuses(t *testing.T) {
	cases := []struct {
		name    string
		mut     func(*OIDCConfig)
		wantErr string
	}{
		{"enabled with no domains", func(c *OIDCConfig) { c.AllowedDomains = nil }, "allowed_domains: add at least one"},
		{"enabled with only blank domains", func(c *OIDCConfig) { c.AllowedDomains = []string{"", "  "} }, "allowed_domains: add at least one"},
		{"enabled without issuer", func(c *OIDCConfig) { c.Issuer = " " }, "enabled requires issuer"},
		{"enabled without client id", func(c *OIDCConfig) { c.ClientID = "" }, "enabled requires issuer"},
		{"enabled without redirect uri", func(c *OIDCConfig) { c.RedirectURI = "" }, "enabled requires issuer"},
		{"invalid domain", func(c *OIDCConfig) { c.AllowedDomains = []string{"example.com", "exa mple.org"} }, "allowed_domains:"},
		{"wildcard domain", func(c *OIDCConfig) { c.AllowedDomains = []string{"*.example.com"} }, "allowed_domains:"},
		{"domain with trailing dot", func(c *OIDCConfig) { c.AllowedDomains = []string{"example.com."} }, "allowed_domains:"},
		{"invalid domain even while disabled", func(c *OIDCConfig) { c.Enabled = false; c.AllowedDomains = []string{"localhost"} }, "allowed_domains:"},
		{"unknown scope", func(c *OIDCConfig) { c.DefaultScope = "root" }, "default_scope:"},
		{"scope in the wrong case", func(c *OIDCConfig) { c.DefaultScope = "Admin" }, "default_scope:"},
		{"admin email outside the allowed domains", func(c *OIDCConfig) { c.AdminEmails = []string{"root@example.net"} }, "admin_emails:"},
		{"admin email in a subdomain", func(c *OIDCConfig) { c.AdminEmails = []string{"root@sub.example.com"} }, "admin_emails:"},
		{"admin email that is not an address", func(c *OIDCConfig) { c.AdminEmails = []string{"root"} }, "admin_emails:"},
		{"admin email while no domain is allowed", func(c *OIDCConfig) {
			c.Enabled = false
			c.AllowedDomains = nil
			c.AdminEmails = []string{"root@example.com"}
		}, "admin_emails:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validOIDC()
			tc.mut(&c)
			err := NormalizeOIDC(&c)
			if err == nil {
				t.Fatalf("no error, config accepted: %+v", c)
			}
			if !strings.HasPrefix(err.Error(), "oidc: ") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to start with \"oidc: \" and contain %q", err, tc.wantErr)
			}
		})
	}
}

// The config of an install that never saved one allows nobody and
// gives no more than read.
func TestDefaultOIDCConfig(t *testing.T) {
	c := DefaultOIDCConfig()
	if c.Enabled || c.SignInBlocked {
		t.Errorf("default config enabled=%v blocked=%v, want both false", c.Enabled, c.SignInBlocked)
	}
	if c.AllowedDomains == nil || len(c.AllowedDomains) != 0 || c.AdminEmails == nil || len(c.AdminEmails) != 0 {
		t.Errorf("default lists = %v / %v, want empty and non-nil", c.AllowedDomains, c.AdminEmails)
	}
	if c.DefaultScope != "read" {
		t.Errorf("default scope = %q, want read", c.DefaultScope)
	}
	if c.RequireEmailVerified == nil || !*c.RequireEmailVerified {
		t.Errorf("require_email_verified = %v, want true", c.RequireEmailVerified)
	}
}
