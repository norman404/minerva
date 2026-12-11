package middleware_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/norman404/minerva/middleware"
)

func tagging(tag string, trail *[]string) middleware.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*trail = append(*trail, tag)
			next.ServeHTTP(w, r)
		})
	}
}

// CASE: A gateway chains request id, access log and auth in that order
// VALIDATES: The first middleware is the outermost one and the handler runs last
func TestChain_ShouldRunMiddlewaresInDeclarationOrder_WhenARequestArrives(t *testing.T) {
	// Arrange
	var trail []string
	handler := middleware.Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		trail = append(trail, "handler")
	}), tagging("first", &trail), tagging("second", &trail))

	// Act
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	// Assert
	if len(trail) != 3 || trail[0] != "first" || trail[1] != "second" || trail[2] != "handler" {
		t.Fatalf("expected [first second handler], got %q", trail)
	}
}

// CASE: A handler writes a body without calling WriteHeader, behind the request id middleware
// VALIDATES: The access log line carries the request id, the implicit 200 and the bytes written
func TestAccessLog_ShouldRecordStatusBytesAndRequestID_WhenTheHandlerWritesABody(t *testing.T) {
	// Arrange
	var buffer bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buffer, nil))
	handler := middleware.Chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}), middleware.RequestID, middleware.AccessLog(logger))
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.Header.Set(middleware.RequestIDHeader, "trace-1")

	// Act
	handler.ServeHTTP(httptest.NewRecorder(), req)

	// Assert
	var line struct {
		RequestID string `json:"request_id"`
		Status    int    `json:"status"`
		Bytes     int64  `json:"bytes"`
		Path      string `json:"path"`
	}
	if err := json.Unmarshal(buffer.Bytes(), &line); err != nil {
		t.Fatalf("access log is not one JSON line: %v %q", err, buffer.String())
	}
	if line.RequestID != "trace-1" || line.Status != http.StatusOK || line.Bytes != 5 || line.Path != "/api/health" {
		t.Fatalf("unexpected access log %+v", line)
	}
}
