package kv

import (
	"strings"
	"testing"
)

// TestTokenKeyHoldsOnlyTheDigest: the key carries the prefix and a digest,
// never the token, and the same token always maps to the same key (PHB-237).
func TestTokenKeyHoldsOnlyTheDigest(t *testing.T) {
	token := "Zm9vYmFyLXRoZS1zZWNyZXQtdG9rZW4"
	key := TokenKey("fa:session:", token)
	if !strings.HasPrefix(key, "fa:session:") || strings.Contains(key, token) {
		t.Fatalf("key = %q", key)
	}
	if key != TokenKey("fa:session:", token) || key == TokenKey("fa:session:", token+"x") {
		t.Fatal("TokenKey is not a stable function of the token")
	}
	if got := len(strings.TrimPrefix(key, "fa:session:")); got != 43 {
		t.Fatalf("digest length = %d, want 43 (base64url SHA-256)", got)
	}
}
