package server

import (
	"context"
	"io"

	"net/http"
	"time"

	"prohibitorum/pkg/imageutil"
)

// Request shape limits applied to every connection and request, so no route
// reads more than it can use before it has looked at the request.
const (
	// maxRequestBody caps every request body. The largest body a non-image
	// route takes is an HTTP-POST SAML message (maxSAMLPostBody, 512 KiB); the
	// JSON API routes stop at 1 MiB in Huma and 64 KiB for admin writes.
	maxRequestBody = 1 << 20
	// maxImageBody is the one larger allowance: an image upload, one byte past
	// the image limit so an oversized upload is reported as too large rather
	// than as a cut-off image.
	maxImageBody = imageutil.MaxInputBytes + 1
	// maxHeaderBytes covers the request line and headers. A redirect-binding
	// SAMLRequest or an authorize URL is a few KiB; 64 KiB is eight times the
	// common proxy default.
	maxHeaderBytes = 64 << 10
	// readHeaderTimeout and readTimeout bound how long a client may take to
	// send a request; readTimeout leaves a 5 MiB upload room on a slow link.
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 60 * time.Second
	idleTimeout       = 120 * time.Second
)

// newHTTPServer is the listener configuration Serve uses.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

type rawBodyKey struct{}

// requestBodyLimitMW caps every request body at maxRequestBody before any
// handler reads it. The unwrapped body stays on the context so an image
// upload route can take a larger allowance (readUploadedImage).
func requestBodyLimitMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			raw := r.Body
			r.Body = http.MaxBytesReader(w, raw, maxRequestBody)
			r = r.WithContext(context.WithValue(r.Context(), rawBodyKey{}, raw))
		}
		next.ServeHTTP(w, r)
	})
}

// readUploadedImage reads an image upload body under maxImageBody instead of
// the global limit. It must run before anything else reads the body.
func readUploadedImage(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if raw, ok := r.Context().Value(rawBodyKey{}).(io.ReadCloser); ok {
		r.Body = http.MaxBytesReader(w, raw, maxImageBody)
	}
	return io.ReadAll(io.LimitReader(r.Body, maxImageBody))
}
