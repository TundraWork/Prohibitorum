package steam

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != "APIKEY" || r.URL.Query().Get("steamids") != "76561198000000000" {
			t.Errorf("bad query: %s", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"response":{"players":[{"personaname":"Gaben","avatarfull":"https://cdn/avatar.jpg"}]}}`))
	}))
	defer srv.Close()
	defer SetEndpoints(loginEndpoint, srv.URL)()

	s, err := FetchSummary(context.Background(), http.DefaultClient, "APIKEY", "76561198000000000")
	if err != nil || s.PersonaName != "Gaben" || s.AvatarURL != "https://cdn/avatar.jpg" {
		t.Fatalf("summary=%+v err=%v", s, err)
	}
}

func TestFetchSummaryEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"response":{"players":[]}}`))
	}))
	defer srv.Close()
	defer SetEndpoints(loginEndpoint, srv.URL)()

	if _, err := FetchSummary(context.Background(), http.DefaultClient, "APIKEY", "76561198000000000"); err == nil {
		t.Fatal("expected error on empty player list")
	}
}

// A transport failure names the endpoint without its query: the Web API key
// travels in the query, and the error ends up in the operator log.
func TestFetchSummaryTransportErrorOmitsKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := FetchSummary(ctx, http.DefaultClient, "SECRETKEY123", "76561197960287930")
	if err == nil {
		t.Fatal("FetchSummary succeeded with a cancelled context")
	}
	if strings.Contains(err.Error(), "SECRETKEY123") || strings.Contains(err.Error(), "key=") {
		t.Fatalf("error carries the API key: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
}
