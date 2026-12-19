package oidc

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
)

// ErrInvalidRedirectURI is returned for a redirect URI that cannot be
// registered; the message says which rule it breaks.
var ErrInvalidRedirectURI = errors.New("invalid redirect URI")

// ValidateRedirectURIs checks every redirect or post-logout redirect URI an
// operator registers for a client (RFC 6749 §3.1.2, RFC 9700 §2.6): an
// absolute URI with no fragment and no user information; an http(s) URI names
// a host without a wildcard; script-like schemes are refused. A
// private-use scheme (a native app's, RFC 8252 §7.1) is accepted.
func ValidateRedirectURIs(uris []string) error {
	for _, raw := range uris {
		if err := validateRedirectURI(raw); err != nil {
			return fmt.Errorf("%w: %q %s", ErrInvalidRedirectURI, raw, err.Error())
		}
	}
	return nil
}

func validateRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return errors.New("is not an absolute URI")
	}
	if strings.Contains(raw, "#") {
		return errors.New("has a fragment")
	}
	if u.User != nil {
		return errors.New("has user information")
	}
	switch strings.ToLower(u.Scheme) {
	case "javascript", "data", "vbscript", "file", "blob", "about":
		return fmt.Errorf("uses the %s scheme", u.Scheme)
	case "http", "https":
		if u.Opaque != "" || u.Hostname() == "" {
			return errors.New("names no host")
		}
		if strings.Contains(u.Host, "*") {
			return errors.New("has a wildcard in the host; redirect URIs match exactly")
		}
	}
	return nil
}

// redirectURIRegistered reports whether uri may be used as the client's
// redirect_uri: an exact match with a registered value, or, for a registered
// http URI on a loopback IP literal, the same URI on any port (RFC 8252 §7.3:
// a native app listens on whatever port it could open).
func redirectURIRegistered(registered []string, uri string) bool {
	if uri == "" {
		return false
	}
	if slices.Contains(registered, uri) {
		return true
	}
	req, err := url.Parse(uri)
	if err != nil || !loopbackHTTP(req) {
		return false
	}
	for _, r := range registered {
		reg, err := url.Parse(r)
		if err != nil || !loopbackHTTP(reg) {
			continue
		}
		if reg.Hostname() == req.Hostname() && reg.EscapedPath() == req.EscapedPath() && reg.RawQuery == req.RawQuery {
			return true
		}
	}
	return false
}

// loopbackHTTP reports whether u is a plain http URI on a loopback IP literal
// (127.0.0.0/8 or [::1]) with nothing a port-free comparison would miss.
func loopbackHTTP(u *url.URL) bool {
	if u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.ForceQuery {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}
