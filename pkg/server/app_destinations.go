package server

import (
	"context"
	"encoding/json"
	"maps"

	"prohibitorum/pkg/authn"
)

// Which application settings an assigned manager may change (PHB-322).
//
// A consent screen tells the user which application, at which host, receives
// which data. Whether an application may skip that screen, and where an
// application that skips it sends identity data, are the admin's decisions: an
// assigned manager gets permission_denied for them. Every other destination
// change stays with the manager, and a change that sends data to a host or
// releases attributes the consenting users were never shown drops the
// application's stored consents in the same transaction, so each user is asked
// again (consents are deleted, not fingerprinted: the result is the same and
// the sign-in path stays a single lookup).

// callerIsAdmin reports whether the request's account holds the admin role.
func callerIsAdmin(ctx context.Context) bool {
	sess := authn.SessionFromContext(ctx)
	return sess != nil && sess.Account != nil && sess.Account.Role == "admin"
}

// addsHost reports whether after names a host that before does not, by the
// same host the consent pages show (hostOf).
func addsHost(before, after []string) bool {
	known := make(map[string]struct{}, len(before))
	for _, raw := range before {
		known[hostOf(raw)] = struct{}{}
	}
	for _, raw := range after {
		if _, ok := known[hostOf(raw)]; !ok {
			return true
		}
	}
	return false
}

// sameURISet reports whether two redirect URI lists hold the same URIs.
func sameURISet(a, b []string) bool {
	set := func(uris []string) map[string]struct{} {
		out := make(map[string]struct{}, len(uris))
		for _, uri := range uris {
			out[uri] = struct{}{}
		}
		return out
	}
	return maps.Equal(set(a), set(b))
}

// addsAttribute reports whether the SAML attribute map after releases an
// attribute (a name and the account field it comes from) that before does
// not. Comparing the pair rather than the label the consent page shows
// catches a known attribute re-pointed at a different field. A map that does
// not decode counts as adding, so the caller fails towards asking again.
func addsAttribute(before, after []byte) bool {
	type entry struct {
		Name   string `json:"name"`
		Source string `json:"source"`
	}
	decode := func(raw []byte) ([]entry, bool) {
		var entries []entry
		if len(raw) == 0 {
			return nil, true
		}
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, false
		}
		return entries, true
	}
	old, ok := decode(before)
	if !ok {
		return true
	}
	next, ok := decode(after)
	if !ok {
		return true
	}
	known := make(map[entry]struct{}, len(old))
	for _, e := range old {
		known[e] = struct{}{}
	}
	for _, e := range next {
		if _, ok := known[e]; !ok {
			return true
		}
	}
	return false
}
