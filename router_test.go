package minerva_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/norman404/minerva"
)

func named(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, name)
	})
}

func dispatch(router *minerva.Router, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// CASE: Requests arrive for a local route, for anything else and for the gateway health check
// VALIDATES: Local patterns win, everything else lands on the fallback, and the health check answers by itself
func TestRouter_ShouldDispatchToTheOwningHandler_WhenRoutesAreRequested(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		want   string
	}{
		{name: "should send the registered pattern to its handler", method: http.MethodPost, path: "/api/reports/generate", want: "local"},
		{name: "should send unknown paths to the fallback", method: http.MethodGet, path: "/api/users/me", want: "fallback"},
		{name: "should send the registered path with another method to the fallback", method: http.MethodGet, path: "/api/reports/generate", want: "fallback"},
		{name: "should answer its own health check", method: http.MethodGet, path: "/healthz", want: "ok"},
	}
	router := minerva.NewRouter(named("fallback"))
	if err := router.Handle("POST /api/reports/generate", named("local")); err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			method, path := tt.method, tt.path

			// Act
			rec := dispatch(router, method, path)

			// Assert
			if got := rec.Body.String(); got != tt.want {
				t.Fatalf("%s %s went to %q, want %q", method, path, got, tt.want)
			}
		})
	}
}

// CASE: A worker router only serves its own routes and has nothing to fall back to
// VALIDATES: Unknown paths get a JSON 404 instead of Go's plain text page
func TestRouter_ShouldAnswerJSONNotFound_WhenThereIsNoFallback(t *testing.T) {
	// Arrange
	router := minerva.NewRouter(nil)

	// Act
	rec := dispatch(router, http.MethodGet, "/nope")

	// Assert
	if rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"not found"}` {
		t.Fatalf("expected JSON 404, got %d %q", rec.Code, rec.Body.String())
	}
}

// CASE: Someone registers a duplicate, a malformed or a reserved pattern, or forgets the handler
// VALIDATES: Handle returns an error naming the pattern instead of panicking at boot
func TestRouter_ShouldReturnAnError_WhenThePatternCannotBeRegistered(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		handler http.Handler
	}{
		{name: "should reject a duplicate pattern", pattern: "POST /api/reports/generate", handler: named("again")},
		{name: "should reject the reserved health pattern", pattern: minerva.HealthPattern, handler: named("mine")},
		{name: "should reject a malformed pattern", pattern: "POST", handler: named("bad")},
		{name: "should reject a nil handler", pattern: "GET /api/other", handler: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			router := minerva.NewRouter(nil)
			if err := router.Handle("POST /api/reports/generate", named("first")); err != nil {
				t.Fatal(err)
			}

			// Act
			err := router.Handle(tt.pattern, tt.handler)

			// Assert
			requireMentions(t, err, tt.pattern)
		})
	}
}
