// Package ssopolicy decides whether an identity returned by the OIDC
// provider may sign in, and with which scope.
//
// It is a leaf package with no dependencies so that the two places
// that need it agree on one definition: internal/settings validates
// and normalises the stored lists with it, and cmd/api's /auth/callback
// calls Decide after the ID token has been verified.
//
// Everything here is a pure function. Nothing is logged and nothing is
// counted: the caller does both (see cmd/api/auth.go), so a rejected
// login is never silent.
package ssopolicy

import (
	"fmt"
	"strings"
)

// Scopes a session can carry, in the vocabulary of internal/authz.
const (
	ScopeRead  = "read"
	ScopeWrite = "write"
	ScopeAdmin = "admin"
)

// Limits on the stored lists. They keep a settings row small; they are
// not a product limit anyone is expected to reach.
const (
	MaxAllowedDomains = 100
	MaxAdminEmails    = 200
	maxDomainLen      = 253
	maxEmailLen       = 254
)

// Reason says why a login was rejected. The set is closed: the values
// are a Prometheus label (flowscope_auth_oidc_rejected_total{reason})
// and the auth_error code the browser is redirected with, so neither
// ever carries request or token input.
type Reason string

const (
	// ReasonNoAllowedDomains: OIDC is enabled but no domain is allowed,
	// so nobody may sign in. Possible only for a row saved before the
	// allowed-domain check existed; saving such a config is refused.
	ReasonNoAllowedDomains Reason = "no_allowed_domains"
	// ReasonNoEmail: the ID token has no email claim, or one that is
	// not a plain local@domain address.
	ReasonNoEmail Reason = "no_email"
	// ReasonEmailUnverified: email_verified is false or absent and the
	// config requires it.
	ReasonEmailUnverified Reason = "email_unverified"
	// ReasonDomainNotAllowed: the email's domain is not in the list.
	ReasonDomainNotAllowed Reason = "domain_not_allowed"
	// ReasonHDNotAllowed: the token carries Google's hosted-domain
	// claim and that domain is not in the list.
	ReasonHDNotAllowed Reason = "hd_not_allowed"
)

// Reasons lists every Reason, for pre-registering metric series and for
// tests that must cover each one.
var Reasons = []Reason{
	ReasonNoAllowedDomains,
	ReasonNoEmail,
	ReasonEmailUnverified,
	ReasonDomainNotAllowed,
	ReasonHDNotAllowed,
}

// Policy is the stored sign-in policy. AllowedDomains and AdminEmails
// are expected in the normalised form NormalizeDomains and
// NormalizeAdminEmails produce (lower case, trimmed, no duplicates);
// Decide lower-cases the token's side of every comparison.
type Policy struct {
	AllowedDomains       []string
	RequireEmailVerified bool
	DefaultScope         string
	AdminEmails          []string
}

// Identity is what the verified ID token says about the person.
type Identity struct {
	Email string
	// EmailVerified is the email_verified claim. A missing claim is
	// false.
	EmailVerified bool
	// HostedDomain is Google's "hd" claim: the Workspace domain the
	// account belongs to. Empty when the token does not carry it.
	HostedDomain string
}

// Decision is the outcome of Decide.
type Decision struct {
	Allowed bool
	// Reason is set when Allowed is false.
	Reason Reason
	// Scope is set when Allowed is true.
	Scope string
	// Domain is the lower-cased domain of the email, for the log line
	// of a rejection. Empty when the email was missing or unusable. It
	// comes from the token: log it as a value, never use it as a metric
	// label.
	Domain string
}

// Decide applies p to id. A login is allowed only when all of these
// hold, checked in this order:
//
//  1. at least one domain is allowed;
//  2. the token carries a usable email (see SplitEmail);
//  3. email_verified is true, unless p.RequireEmailVerified is off;
//  4. the email's domain is exactly one of the allowed domains;
//  5. the hd claim, when present, is exactly one of them too.
//
// Matching is exact and case-insensitive: "sub.example.com" and
// "example.com." do not match "example.com".
//
// An allowed login gets ScopeAdmin when its email is in AdminEmails,
// p.DefaultScope otherwise, and ScopeRead when DefaultScope is not a
// known scope (the least privilege, never the most).
func Decide(p Policy, id Identity) Decision {
	if len(p.AllowedDomains) == 0 {
		return Decision{Reason: ReasonNoAllowedDomains}
	}
	email := strings.ToLower(id.Email)
	_, domain, ok := SplitEmail(email)
	if !ok {
		return Decision{Reason: ReasonNoEmail}
	}
	if p.RequireEmailVerified && !id.EmailVerified {
		return Decision{Reason: ReasonEmailUnverified, Domain: domain}
	}
	if !contains(p.AllowedDomains, domain) {
		return Decision{Reason: ReasonDomainNotAllowed, Domain: domain}
	}
	if id.HostedDomain != "" && !contains(p.AllowedDomains, strings.ToLower(id.HostedDomain)) {
		return Decision{Reason: ReasonHDNotAllowed, Domain: domain}
	}
	scope := p.DefaultScope
	if !ValidScope(scope) {
		scope = ScopeRead
	}
	if contains(p.AdminEmails, email) {
		scope = ScopeAdmin
	}
	return Decision{Allowed: true, Scope: scope, Domain: domain}
}

// ValidScope reports whether s is one of read, write, admin.
func ValidScope(s string) bool {
	return s == ScopeRead || s == ScopeWrite || s == ScopeAdmin
}

// SplitEmail splits a plain local@domain address. ok is false unless
// the address has exactly one "@" with text on both sides, is at most
// 254 bytes, and contains no whitespace, control character or "|".
//
// It is deliberately narrower than RFC 5322. A quoted local part may
// legally contain "@" ("a@b"@example.com); such an address is refused
// here instead of being split at its last "@", so that no reading of
// an address with several "@" can disagree about its domain. "|" is
// refused because it is the field separator of the session cookie
// (internal/sessionsign).
func SplitEmail(email string) (local, domain string, ok bool) {
	if email == "" || len(email) > maxEmailLen {
		return "", "", false
	}
	for _, r := range email {
		if r <= ' ' || r == 0x7f || r == '|' || r == 0x85 || r == 0xa0 || r == 0x2028 || r == 0x2029 {
			return "", "", false
		}
	}
	if strings.Count(email, "@") != 1 {
		return "", "", false
	}
	i := strings.IndexByte(email, '@')
	local, domain = email[:i], email[i+1:]
	if local == "" || domain == "" {
		return "", "", false
	}
	return local, domain, true
}

// NormalizeDomains returns the list as it is stored: each entry
// trimmed, lower-cased and without a leading "@", blanks dropped,
// duplicates removed (first occurrence kept). It returns an error
// naming the first entry that is not a plausible DNS name. The result
// is never nil.
func NormalizeDomains(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimPrefix(d, "@")
		if d == "" {
			continue
		}
		if err := validDomain(d); err != nil {
			return nil, fmt.Errorf("%q is not a valid domain: %s", raw, err)
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	if len(out) > MaxAllowedDomains {
		return nil, fmt.Errorf("too many domains (%d, at most %d)", len(out), MaxAllowedDomains)
	}
	return out, nil
}

// validDomain checks d (already lower case) as a host name: at most
// 253 bytes, at least two labels, each 1 to 63 of a-z, 0-9 and "-",
// not starting or ending with "-", and a last label that is not all
// digits (so an IP address is refused). A trailing dot is refused
// rather than removed: Decide matches exactly, and an operator who
// typed one should see it.
func validDomain(d string) error {
	if len(d) > maxDomainLen {
		return fmt.Errorf("longer than %d characters", maxDomainLen)
	}
	if strings.HasSuffix(d, ".") {
		return fmt.Errorf("remove the trailing dot")
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return fmt.Errorf("want a full domain such as example.com")
	}
	for _, l := range labels {
		if l == "" {
			return fmt.Errorf("empty label")
		}
		if len(l) > 63 {
			return fmt.Errorf("label longer than 63 characters")
		}
		if l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("a label cannot start or end with a hyphen")
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '-' {
				return fmt.Errorf("only letters, digits, hyphens and dots are allowed (write an internationalised domain in its xn-- form)")
			}
		}
	}
	last := labels[len(labels)-1]
	allDigits := true
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return fmt.Errorf("the last label cannot be a number")
	}
	return nil
}

// NormalizeAdminEmails returns the list as it is stored: each entry
// trimmed and lower-cased, blanks dropped, duplicates removed. It
// returns an error naming the first entry that is not a usable address
// (see SplitEmail) or whose domain is not in allowedDomains, which
// must already be normalised. The result is never nil.
func NormalizeAdminEmails(in, allowedDomains []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, raw := range in {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		_, domain, ok := SplitEmail(e)
		if !ok {
			return nil, fmt.Errorf("%q is not a valid email address", raw)
		}
		if !contains(allowedDomains, domain) {
			return nil, fmt.Errorf("%q is not in an allowed domain (add %s to the allowed domains first)", raw, domain)
		}
		if seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	if len(out) > MaxAdminEmails {
		return nil, fmt.Errorf("too many admin emails (%d, at most %d)", len(out), MaxAdminEmails)
	}
	return out, nil
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
