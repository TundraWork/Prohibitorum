package oidc

import (
	"errors"
	"net"
	"regexp"
	"strings"
)

// forwardAuthHostPattern is a DNS name as a Traefik router rule writes it:
// lowercase labels of letters, digits and inner hyphens, at least two of them.
// The dashboard's hostname check (forward-auth-validation.ts) mirrors it so the
// form can explain a refusal before the request is sent.
var forwardAuthHostPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// maxForwardAuthHostLength is the DNS limit on a whole name (RFC 1035 §2.3.4),
// which the pattern's per-label limit does not imply.
const maxForwardAuthHostLength = 253

// CanonicalForwardAuthHost returns host in the one form a forward-auth
// application is stored and looked up by: lowercase, without the root's
// trailing dot. ok is false when what remains is not a DNS name, which
// includes a scheme, a port, a path, whitespace or any character a Traefik
// rule or the generated YAML would read as syntax.
//
// DNS names compare case-insensitively and "host." names the same host as
// "host", so two spellings of one name must resolve to one application: the
// unique index on forward_auth_host only holds once every row is canonical.
func CanonicalForwardAuthHost(host string) (string, bool) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if len(host) > maxForwardAuthHostLength || !forwardAuthHostPattern.MatchString(host) {
		return "", false
	}
	return host, true
}

// forwardAuthRequestHost is the canonical host of a request a proxy forwarded
// (X-Forwarded-Host, else Host). Unlike a stored host it may carry a port: the
// proxy routed the request by name, so b.example.com:443 is b.example.com.
func forwardAuthRequestHost(raw string) (string, bool) {
	if h, _, err := net.SplitHostPort(raw); err == nil {
		raw = h
	}
	return CanonicalForwardAuthHost(raw)
}

// ErrInvalidForwardAuthHost is a forward-auth host CanonicalForwardAuthHost
// refuses.
var ErrInvalidForwardAuthHost = errors.New("oidc: forward-auth host is not a lowercase DNS name")
