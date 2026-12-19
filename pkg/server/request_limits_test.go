package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An unauthenticated JSON route reads at most maxRequestBody: a body carrying
// one long string fails the decode instead of being buffered whole.
func TestRequestBodyLimitMW_CapsJSONBody(t *testing.T) {
	var decodeErr error
	h := requestBodyLimitMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PairingID string `json:"pairingId"`
		}
		decodeErr = json.NewDecoder(r.Body).Decode(&body)
	}))
	payload := `{"pairingId":"` + strings.Repeat("A", 4*maxRequestBody) + `"}`
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/prohibitorum/auth/devices/pair/complete", strings.NewReader(payload)))
	var tooLarge *http.MaxBytesError
	if !errors.As(decodeErr, &tooLarge) {
		t.Fatalf("decode error = %v, want *http.MaxBytesError", decodeErr)
	}
}

// An image upload takes up to maxImageBody even though the global limit is
// smaller, and stops one byte past the image limit.
func TestReadUploadedImage_LiftsLimit(t *testing.T) {
	cases := []struct {
		size, want int
	}{
		{2 * maxRequestBody, 2 * maxRequestBody},
		{maxImageBody + 4096, maxImageBody},
	}
	for _, tc := range cases {
		var got []byte
		var readErr error
		h := requestBodyLimitMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, readErr = readUploadedImage(w, r)
		}))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/api/prohibitorum/me/avatar", bytes.NewReader(make([]byte, tc.size))))
		if readErr != nil || len(got) != tc.want {
			t.Fatalf("size %d: read %d bytes, err %v; want %d bytes", tc.size, len(got), readErr, tc.want)
		}
	}
}

func TestNewHTTPServer_BoundsRequests(t *testing.T) {
	srv := newHTTPServer(":0", http.NotFoundHandler())
	if srv.ReadHeaderTimeout == 0 || srv.ReadTimeout == 0 || srv.IdleTimeout == 0 {
		t.Fatalf("timeouts unset: %+v", srv)
	}
	if srv.MaxHeaderBytes != maxHeaderBytes {
		t.Fatalf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, maxHeaderBytes)
	}
}

