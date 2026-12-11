package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/norman404/minerva/middleware"
)

type observed struct {
	header  string
	context string
}

func serve(inbound string) (observed, *httptest.ResponseRecorder) {
	var seen observed
	handler := middleware.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = observed{header: r.Header.Get(middleware.RequestIDHeader), context: middleware.RequestIDFrom(r.Context())}
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if inbound != "" {
		req.Header.Set(middleware.RequestIDHeader, inbound)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return seen, rec
}

// CASE: A client calls the gateway without an X-Request-ID header
// VALIDATES: The gateway generates one id and the handler, the context and the response all carry it
func TestMiddleware_ShouldGenerateID_WhenHeaderIsMissing(t *testing.T) {
	// Arrange
	inbound := ""

	// Act
	seen, rec := serve(inbound)

	// Assert
	got := rec.Header().Get(middleware.RequestIDHeader)
	if got == "" {
		t.Fatal("expected a generated request id in the response")
	}
	if seen.header != got || seen.context != got {
		t.Fatalf("handler saw header=%q context=%q, response has %q", seen.header, seen.context, got)
	}
}

// CASE: An upstream load balancer or the client already sent a well-formed request id
// VALIDATES: The gateway keeps the inbound id so the trace stays continuous across hops
func TestMiddleware_ShouldKeepInboundID_WhenItIsWellFormed(t *testing.T) {
	tests := []struct {
		name    string
		inbound string
	}{
		{name: "should keep the id when it is a typical uuid", inbound: "0b6f4c1e-8a2d-4f7e-9c3a-1d2e3f4a5b6c"},
		{name: "should keep the id when it is exactly 128 characters", inbound: strings.Repeat("a", 128)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			inbound := tt.inbound

			// Act
			seen, rec := serve(inbound)

			// Assert
			if got := rec.Header().Get(middleware.RequestIDHeader); got != inbound || seen.header != inbound {
				t.Fatalf("expected %q to be kept, response=%q handler=%q", inbound, got, seen.header)
			}
		})
	}
}

// CASE: A client sends a request id that is too long or carries characters that could forge log lines
// VALIDATES: The gateway replaces untrusted ids instead of propagating them to the upstream and the logs
func TestMiddleware_ShouldReplaceInboundID_WhenItIsMalformed(t *testing.T) {
	tests := []struct {
		name    string
		inbound string
	}{
		{name: "should replace the id when it is 129 characters", inbound: strings.Repeat("a", 129)},
		{name: "should replace the id when it contains spaces", inbound: "abc def"},
		{name: "should replace the id when it contains a dot that Hono would reject", inbound: "abc.123"},
		{name: "should replace the id when it contains a colon that Hono would reject", inbound: "trace:abc"},
		{name: "should replace the id when it contains a quote", inbound: "abc\"level\":\"error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			inbound := tt.inbound

			// Act
			seen, rec := serve(inbound)

			// Assert
			got := rec.Header().Get(middleware.RequestIDHeader)
			if got == inbound || got == "" || seen.header != got {
				t.Fatalf("expected a fresh id, response=%q handler=%q", got, seen.header)
			}
		})
	}
}
