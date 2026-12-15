package ssopolicy

import (
	"reflect"
	"strings"
	"testing"
)

func TestDecide(t *testing.T) {
	base := Policy{
		AllowedDomains:       []string{"example.com", "example.org"},
		RequireEmailVerified: true,
		DefaultScope:         ScopeRead,
		AdminEmails:          []string{"root@example.com"},
	}
	with := func(mut func(*Policy)) Policy {
		p := base
		p.AllowedDomains = append([]string(nil), base.AllowedDomains...)
		p.AdminEmails = append([]string(nil), base.AdminEmails...)
		mut(&p)
		return p
	}

	cases := []struct {
		name       string
		policy     Policy
		id         Identity
		allowed    bool
		reason     Reason
		scope      string
		wantDomain string
	}{
		// Allowed.
		{name: "allowed, default scope read", policy: base,
			id:      Identity{Email: "alice@example.com", EmailVerified: true},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "allowed, second domain", policy: base,
			id:      Identity{Email: "bob@example.org", EmailVerified: true},
			allowed: true, scope: ScopeRead, wantDomain: "example.org"},
		{name: "allowed, email case is ignored", policy: base,
			id:      Identity{Email: "Alice@EXAMPLE.Com", EmailVerified: true},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "allowed, hd present and allowed", policy: base,
			id:      Identity{Email: "alice@example.com", EmailVerified: true, HostedDomain: "example.com"},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "allowed, hd case is ignored", policy: base,
			id:      Identity{Email: "alice@example.com", EmailVerified: true, HostedDomain: "Example.COM"},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "allowed, hd is a different allowed domain", policy: base,
			id:      Identity{Email: "alice@example.com", EmailVerified: true, HostedDomain: "example.org"},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},

		// Scope.
		{name: "default scope write", policy: with(func(p *Policy) { p.DefaultScope = ScopeWrite }),
			id:      Identity{Email: "alice@example.com", EmailVerified: true},
			allowed: true, scope: ScopeWrite, wantDomain: "example.com"},
		{name: "default scope admin", policy: with(func(p *Policy) { p.DefaultScope = ScopeAdmin }),
			id:      Identity{Email: "alice@example.com", EmailVerified: true},
			allowed: true, scope: ScopeAdmin, wantDomain: "example.com"},
		{name: "empty default scope falls back to read", policy: with(func(p *Policy) { p.DefaultScope = "" }),
			id:      Identity{Email: "alice@example.com", EmailVerified: true},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "unknown default scope falls back to read", policy: with(func(p *Policy) { p.DefaultScope = "root" }),
			id:      Identity{Email: "alice@example.com", EmailVerified: true},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "admin email gets admin over default read", policy: base,
			id:      Identity{Email: "root@example.com", EmailVerified: true},
			allowed: true, scope: ScopeAdmin, wantDomain: "example.com"},
		{name: "admin email matches case-insensitively", policy: base,
			id:      Identity{Email: "Root@Example.com", EmailVerified: true},
			allowed: true, scope: ScopeAdmin, wantDomain: "example.com"},
		{name: "admin email is exact: same local part, other domain", policy: base,
			id:      Identity{Email: "root@example.org", EmailVerified: true},
			allowed: true, scope: ScopeRead, wantDomain: "example.org"},
		{name: "admin email is exact: plus-suffix is another address", policy: base,
			id:      Identity{Email: "root+x@example.com", EmailVerified: true},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "admin email does not lower a default of admin", policy: with(func(p *Policy) { p.DefaultScope = ScopeAdmin }),
			id:      Identity{Email: "root@example.com", EmailVerified: true},
			allowed: true, scope: ScopeAdmin, wantDomain: "example.com"},

		// no_allowed_domains wins over everything else.
		{name: "no allowed domains", policy: with(func(p *Policy) { p.AllowedDomains = nil }),
			id:     Identity{Email: "alice@example.com", EmailVerified: true},
			reason: ReasonNoAllowedDomains},
		{name: "no allowed domains, admin email listed", policy: with(func(p *Policy) { p.AllowedDomains = []string{} }),
			id:     Identity{Email: "root@example.com", EmailVerified: true},
			reason: ReasonNoAllowedDomains},
		{name: "no allowed domains, no email either", policy: with(func(p *Policy) { p.AllowedDomains = nil }),
			id:     Identity{},
			reason: ReasonNoAllowedDomains},

		// no_email.
		{name: "no email", policy: base, id: Identity{EmailVerified: true}, reason: ReasonNoEmail},
		{name: "no email but an allowed hd", policy: base,
			id: Identity{EmailVerified: true, HostedDomain: "example.com"}, reason: ReasonNoEmail},
		{name: "email without @", policy: base,
			id: Identity{Email: "example.com", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "email with empty local part", policy: base,
			id: Identity{Email: "@example.com", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "email with empty domain", policy: base,
			id: Identity{Email: "alice@", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "two @, allowed domain last", policy: base,
			id: Identity{Email: "mallory@example.net@example.com", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "two @, allowed domain first", policy: base,
			id: Identity{Email: "alice@example.com@example.net", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "quoted local part with @", policy: base,
			id: Identity{Email: `"a@b"@example.com`, EmailVerified: true}, reason: ReasonNoEmail},
		{name: "email with a space", policy: base,
			id: Identity{Email: "alice @example.com", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "email with trailing newline", policy: base,
			id: Identity{Email: "alice@example.com\n", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "email with the cookie separator", policy: base,
			id: Identity{Email: "a|admin@example.com", EmailVerified: true}, reason: ReasonNoEmail},
		{name: "over-long email", policy: base,
			id: Identity{Email: strings.Repeat("a", 250) + "@example.com", EmailVerified: true}, reason: ReasonNoEmail},

		// email_unverified.
		{name: "unverified email", policy: base,
			id:     Identity{Email: "alice@example.com"},
			reason: ReasonEmailUnverified, wantDomain: "example.com"},
		{name: "unverified admin email", policy: base,
			id:     Identity{Email: "root@example.com"},
			reason: ReasonEmailUnverified, wantDomain: "example.com"},
		{name: "unverified is reported before a domain mismatch", policy: base,
			id:     Identity{Email: "mallory@example.net"},
			reason: ReasonEmailUnverified, wantDomain: "example.net"},
		{name: "unverified allowed when the config does not require it",
			policy:  with(func(p *Policy) { p.RequireEmailVerified = false }),
			id:      Identity{Email: "alice@example.com"},
			allowed: true, scope: ScopeRead, wantDomain: "example.com"},
		{name: "not requiring verification does not relax the domain check",
			policy: with(func(p *Policy) { p.RequireEmailVerified = false }),
			id:     Identity{Email: "mallory@example.net"},
			reason: ReasonDomainNotAllowed, wantDomain: "example.net"},

		// domain_not_allowed: exact match only.
		{name: "other domain", policy: base,
			id:     Identity{Email: "mallory@example.net", EmailVerified: true},
			reason: ReasonDomainNotAllowed, wantDomain: "example.net"},
		{name: "subdomain of an allowed domain", policy: base,
			id:     Identity{Email: "mallory@sub.example.com", EmailVerified: true},
			reason: ReasonDomainNotAllowed, wantDomain: "sub.example.com"},
		{name: "allowed domain as a suffix", policy: base,
			id:     Identity{Email: "mallory@notexample.com", EmailVerified: true},
			reason: ReasonDomainNotAllowed, wantDomain: "notexample.com"},
		{name: "allowed domain as a prefix", policy: base,
			id:     Identity{Email: "mallory@example.com.example.net", EmailVerified: true},
			reason: ReasonDomainNotAllowed, wantDomain: "example.com.example.net"},
		{name: "trailing dot", policy: base,
			id:     Identity{Email: "alice@example.com.", EmailVerified: true},
			reason: ReasonDomainNotAllowed, wantDomain: "example.com."},
		{name: "allowed hd does not rescue another email domain", policy: base,
			id:     Identity{Email: "mallory@example.net", EmailVerified: true, HostedDomain: "example.com"},
			reason: ReasonDomainNotAllowed, wantDomain: "example.net"},

		// hd_not_allowed.
		{name: "hd mismatched", policy: base,
			id:     Identity{Email: "alice@example.com", EmailVerified: true, HostedDomain: "example.net"},
			reason: ReasonHDNotAllowed, wantDomain: "example.com"},
		{name: "hd is a subdomain", policy: base,
			id:     Identity{Email: "alice@example.com", EmailVerified: true, HostedDomain: "sub.example.com"},
			reason: ReasonHDNotAllowed, wantDomain: "example.com"},
		{name: "hd mismatched for an admin email", policy: base,
			id:     Identity{Email: "root@example.com", EmailVerified: true, HostedDomain: "example.net"},
			reason: ReasonHDNotAllowed, wantDomain: "example.com"},
	}

	covered := map[Reason]bool{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Decide(c.policy, c.id)
			if got.Allowed != c.allowed {
				t.Fatalf("Allowed = %v, want %v (decision %+v)", got.Allowed, c.allowed, got)
			}
			if got.Reason != c.reason {
				t.Errorf("Reason = %q, want %q", got.Reason, c.reason)
			}
			if got.Scope != c.scope {
				t.Errorf("Scope = %q, want %q", got.Scope, c.scope)
			}
			if got.Domain != c.wantDomain {
				t.Errorf("Domain = %q, want %q", got.Domain, c.wantDomain)
			}
			if !got.Allowed && got.Scope != "" {
				t.Errorf("a rejected login carries scope %q", got.Scope)
			}
		})
		covered[c.reason] = true
	}
	for _, r := range Reasons {
		if !covered[r] {
			t.Errorf("no case rejects with %q", r)
		}
	}
}

// Unicode case folding maps some non-ASCII characters onto ASCII
// letters (U+0130 to "i", U+212A KELVIN SIGN to "k"). A token whose
// email or hd uses one must not match an allowed domain or an admin
// address spelled with the ASCII letter.
func TestDecideRefusesNonASCIILookAlikes(t *testing.T) {
	p := Policy{
		AllowedDomains:       []string{"wiki.example.com"},
		RequireEmailVerified: true,
		DefaultScope:         ScopeRead,
		AdminEmails:          []string{"nick@wiki.example.com"},
	}
	// The policy itself works for the plain spellings.
	if d := Decide(p, Identity{Email: "Nick@Wiki.Example.com", EmailVerified: true, HostedDomain: "WIKI.example.com"}); !d.Allowed || d.Scope != ScopeAdmin {
		t.Fatalf("plain ASCII admin refused: %+v", d)
	}

	cases := []struct {
		name   string
		id     Identity
		reason Reason
	}{
		{"dotted capital I in the domain", Identity{Email: "a@w\u0130ki.example.com", EmailVerified: true}, ReasonNoEmail},
		{"kelvin sign in the domain", Identity{Email: "a@wi\u212Ai.example.com", EmailVerified: true}, ReasonNoEmail},
		{"dotted capital I in the local part", Identity{Email: "n\u0130ck@wiki.example.com", EmailVerified: true}, ReasonNoEmail},
		{"kelvin sign in the local part", Identity{Email: "nic\u212A@wiki.example.com", EmailVerified: true}, ReasonNoEmail},
		{"other non-ASCII local part", Identity{Email: "j\u00fcrgen@wiki.example.com", EmailVerified: true}, ReasonNoEmail},
		{"non-breaking space", Identity{Email: "a\u00a0b@wiki.example.com", EmailVerified: true}, ReasonNoEmail},
		{"invalid UTF-8", Identity{Email: "a\xff@wiki.example.com", EmailVerified: true}, ReasonNoEmail},
		{"dotted capital I in hd", Identity{Email: "a@wiki.example.com", EmailVerified: true, HostedDomain: "w\u0130ki.example.com"}, ReasonHDNotAllowed},
		{"kelvin sign in hd", Identity{Email: "a@wiki.example.com", EmailVerified: true, HostedDomain: "wi\u212Ai.example.com"}, ReasonHDNotAllowed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Decide(p, c.id)
			if got.Allowed {
				t.Fatalf("allowed with scope %q (decision %+v)", got.Scope, got)
			}
			if got.Reason != c.reason {
				t.Errorf("Reason = %q, want %q", got.Reason, c.reason)
			}
			if got.Scope != "" {
				t.Errorf("a rejected login carries scope %q", got.Scope)
			}
		})
	}
}

// The stored lists are refused, not folded, when an entry is not
// ASCII: "w\u0130ki" must not be saved as "wiki".
func TestNormalizeRefusesNonASCIILookAlikes(t *testing.T) {
	for _, in := range []string{"w\u0130ki.example.com", "wi\u212Ai.example.com", "@w\u0130ki.example.com"} {
		if got, err := NormalizeDomains([]string{in}); err == nil {
			t.Errorf("NormalizeDomains(%q) = %v, want an error", in, got)
		} else if !strings.Contains(err.Error(), "not a valid domain") {
			t.Errorf("NormalizeDomains(%q) error %q does not say the domain is invalid", in, err)
		}
	}
	domains := []string{"wiki.example.com"}
	for _, in := range []string{"n\u0130ck@wiki.example.com", "nic\u212A@wiki.example.com", "nick@w\u0130ki.example.com", "j\u00fcrgen@wiki.example.com"} {
		if got, err := NormalizeAdminEmails([]string{in}, domains); err == nil {
			t.Errorf("NormalizeAdminEmails(%q) = %v, want an error", in, got)
		} else if !strings.Contains(err.Error(), "not a valid email") {
			t.Errorf("NormalizeAdminEmails(%q) error %q does not say the email is invalid", in, err)
		}
	}
}

// The zero Policy allows nobody: a config row that could not be read
// in full must not open the door.
func TestDecideZeroPolicyAllowsNobody(t *testing.T) {
	got := Decide(Policy{}, Identity{Email: "alice@example.com", EmailVerified: true, HostedDomain: "example.com"})
	if got.Allowed || got.Reason != ReasonNoAllowedDomains {
		t.Fatalf("zero policy: %+v, want rejected with %q", got, ReasonNoAllowedDomains)
	}
}

func TestNormalizeDomains(t *testing.T) {
	ok := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, []string{}},
		{"blanks dropped", []string{"", "  ", "\t"}, []string{}},
		{"trimmed and lower-cased", []string{"  Example.COM  "}, []string{"example.com"}},
		{"leading @ removed", []string{"@example.com"}, []string{"example.com"}},
		{"duplicates removed, order kept", []string{"example.org", "example.com", "EXAMPLE.ORG", "@example.com"}, []string{"example.org", "example.com"}},
		{"subdomain is its own entry", []string{"sub.example.com"}, []string{"sub.example.com"}},
		{"hyphen and digits", []string{"my-org2.example"}, []string{"my-org2.example"}},
		{"punycode", []string{"xn--bcher-kva.example"}, []string{"xn--bcher-kva.example"}},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			got, err := NormalizeDomains(c.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got == nil {
				t.Fatalf("result is nil, want an empty slice")
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}

	bad := []struct{ name, in string }{
		{"single label", "localhost"},
		{"trailing dot", "example.com."},
		{"leading dot", ".example.com"},
		{"empty label", "example..com"},
		{"space inside", "exa mple.com"},
		{"underscore", "my_org.example.com"},
		{"wildcard", "*.example.com"},
		{"url", "https://example.com"},
		{"email address", "alice@example.com"},
		{"two leading @", "@@example.com"},
		{"label starts with hyphen", "-example.com"},
		{"label ends with hyphen", "example-.com"},
		{"ip address", "192.0.2.1"},
		{"non-ascii", "bücher.example"},
		{"label too long", strings.Repeat("a", 64) + ".example.com"},
		{"name too long", strings.Repeat("a.", 127) + "example.com"},
	}
	for _, c := range bad {
		t.Run("rejects "+c.name, func(t *testing.T) {
			got, err := NormalizeDomains([]string{"example.org", c.in})
			if err == nil {
				t.Fatalf("no error for %q (got %v)", c.in, got)
			}
			if !strings.Contains(err.Error(), "not a valid domain") {
				t.Errorf("error %q does not say the domain is invalid", err)
			}
		})
	}

	t.Run("rejects too many", func(t *testing.T) {
		in := make([]string, 0, MaxAllowedDomains+1)
		for i := 0; i <= MaxAllowedDomains; i++ {
			in = append(in, "d"+itoa(i)+".example.com")
		}
		if _, err := NormalizeDomains(in); err == nil {
			t.Fatalf("no error for %d domains", len(in))
		}
	})
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestNormalizeAdminEmails(t *testing.T) {
	domains := []string{"example.com", "example.org"}

	ok := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, []string{}},
		{"blanks dropped", []string{"", " "}, []string{}},
		{"trimmed and lower-cased", []string{"  Root@Example.COM "}, []string{"root@example.com"}},
		{"duplicates removed, order kept", []string{"b@example.org", "a@example.com", "B@example.org"}, []string{"b@example.org", "a@example.com"}},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			got, err := NormalizeAdminEmails(c.in, domains)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got == nil {
				t.Fatalf("result is nil, want an empty slice")
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}

	bad := []struct{ name, in, wantErr string }{
		{"domain not allowed", "root@example.net", "not in an allowed domain"},
		{"subdomain of an allowed domain", "root@sub.example.com", "not in an allowed domain"},
		{"trailing dot", "root@example.com.", "not in an allowed domain"},
		{"bare domain", "example.com", "not a valid email"},
		{"no local part", "@example.com", "not a valid email"},
		{"two @", "root@example.net@example.com", "not a valid email"},
		{"space inside", "ro ot@example.com", "not a valid email"},
		{"display name form", "Root <root@example.com>", "not a valid email"},
	}
	for _, c := range bad {
		t.Run("rejects "+c.name, func(t *testing.T) {
			got, err := NormalizeAdminEmails([]string{"a@example.com", c.in}, domains)
			if err == nil {
				t.Fatalf("no error for %q (got %v)", c.in, got)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("error %q, want it to contain %q", err, c.wantErr)
			}
		})
	}

	t.Run("rejects any email when no domain is allowed", func(t *testing.T) {
		if _, err := NormalizeAdminEmails([]string{"root@example.com"}, nil); err == nil {
			t.Fatalf("no error")
		}
	})

	t.Run("rejects too many", func(t *testing.T) {
		in := make([]string, 0, MaxAdminEmails+1)
		for i := 0; i <= MaxAdminEmails; i++ {
			in = append(in, "u"+itoa(i)+"@example.com")
		}
		if _, err := NormalizeAdminEmails(in, domains); err == nil {
			t.Fatalf("no error for %d emails", len(in))
		}
	})
}

func TestSplitEmail(t *testing.T) {
	local, domain, ok := SplitEmail("alice@example.com")
	if !ok || local != "alice" || domain != "example.com" {
		t.Fatalf("got %q %q %v", local, domain, ok)
	}
	for _, in := range []string{"", "alice", "@", "a@@b", "a@b@c", "a b@example.com", "a@exa\tmple.com", "a|b@example.com", "a\x7fb@example.com", "a@ex\u00e4mple.com", "\u212A@example.com"} {
		if _, _, ok := SplitEmail(in); ok {
			t.Errorf("SplitEmail(%q) ok, want refused", in)
		}
	}
}

func TestValidScope(t *testing.T) {
	for _, s := range []string{"read", "write", "admin"} {
		if !ValidScope(s) {
			t.Errorf("ValidScope(%q) = false", s)
		}
	}
	for _, s := range []string{"", "Admin", "root", "read "} {
		if ValidScope(s) {
			t.Errorf("ValidScope(%q) = true", s)
		}
	}
}
