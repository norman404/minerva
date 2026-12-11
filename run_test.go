package minerva_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/norman404/minerva"
	"github.com/norman404/minerva/middleware"
	"github.com/norman404/minerva/minervatest"
)

const goodToken = "Bearer good"

type tokens map[string]string

func (t tokens) Authenticate(r *http.Request) (minerva.Identity, error) {
	user, ok := t[r.Header.Get("Authorization")]
	if !ok {
		return minerva.Identity{}, errors.New("unknown token")
	}
	return minerva.Identity{UserID: user}, nil
}

func (t tokens) String() string {
	return "tokens"
}

type failingStart struct{}

func (failingStart) Authenticate(*http.Request) (minerva.Identity, error) {
	return minerva.Identity{}, errors.New("never started")
}

func (failingStart) Start(context.Context, minerva.Runtime) error {
	return errors.New("jwks down")
}

func echo(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s %s %s user=%q", name, r.Method, r.URL.Path, r.Header.Get(minerva.UserIDHeader))
	})
}

type answer struct {
	status int
	body   string
	header http.Header
}

func send(t *testing.T, method, url string, headers map[string]string) answer {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := newClient(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, body: string(body), header: resp.Header}
}

// CASE: minerva receives traffic for zones the config gives to the worker and for everything else
// VALIDATES: A subtree zone takes every method under it, a method-scoped zone only its method, the rest reaches the app and minerva answers its own health check
func TestRunContext_ShouldSendEachZoneToItsTarget_WhenRequestsArrive(t *testing.T) {
	stack := minervatest.Start(t, minerva.Config{Routes: []minerva.Route{
		{Pattern: "/api/reports/", To: minerva.Worker},
		{Pattern: "POST /api/imports", To: minerva.Worker},
	}}, minervatest.Options{App: echo("app"), Worker: echo("worker")})
	tests := []struct {
		name   string
		method string
		path   string
		want   string
	}{
		{name: "should send a POST inside the subtree zone to the worker", method: http.MethodPost, path: "/api/reports/generate", want: `worker POST /api/reports/generate user=""`},
		{name: "should send any method inside the subtree zone to the worker", method: http.MethodGet, path: "/api/reports/42", want: `worker GET /api/reports/42 user=""`},
		{name: "should send the method-scoped zone to the worker", method: http.MethodPost, path: "/api/imports", want: `worker POST /api/imports user=""`},
		{name: "should send another method of the method-scoped zone to the app", method: http.MethodGet, path: "/api/imports", want: `app GET /api/imports user=""`},
		{name: "should send everything else to the app", method: http.MethodGet, path: "/api/users/me", want: `app GET /api/users/me user=""`},
		{name: "should answer its own health check", method: http.MethodGet, path: "/healthz", want: "ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			url := stack.URL + tt.path

			// Act
			got := send(t, tt.method, url, nil)

			// Assert
			if got.status != http.StatusOK || got.body != tt.want {
				t.Fatalf("%s %s answered %d %q, want %q", tt.method, tt.path, got.status, got.body, tt.want)
			}
		})
	}
}

// CASE: Clients call protected and public zones with valid, unknown, missing and spoofed identities
// VALIDATES: minerva rejects at the entry before any upstream runs, forwards only the identity it verified and drops every X-User-Id a client sends
func TestRunContext_ShouldAuthenticateAtTheEntry_WhenARouteHasAuth(t *testing.T) {
	auth := tokens{goodToken: "user-1"}
	stack := minervatest.Start(t, minerva.Config{Routes: []minerva.Route{
		{Pattern: "/api/reports/", To: minerva.Worker, Auth: auth},
		{Pattern: "/api/admin/", To: minerva.App, Auth: auth},
		{Pattern: "/api/public/", To: minerva.Worker},
	}}, minervatest.Options{App: echo("app"), Worker: echo("worker")})
	tests := []struct {
		name       string
		path       string
		headers    map[string]string
		wantStatus int
		wantBody   string
	}{
		{name: "should forward the verified user to the worker", path: "/api/reports/generate", headers: map[string]string{"Authorization": goodToken}, wantStatus: http.StatusOK, wantBody: `worker POST /api/reports/generate user="user-1"`},
		{name: "should stop the request at the entry when there is no token", path: "/api/reports/generate", wantStatus: http.StatusUnauthorized, wantBody: `{"error":"unauthorized"}`},
		{name: "should stop the request at the entry when the token is unknown", path: "/api/reports/generate", headers: map[string]string{"Authorization": "Bearer forged"}, wantStatus: http.StatusUnauthorized, wantBody: `{"error":"unauthorized"}`},
		{name: "should replace a spoofed user with the verified one", path: "/api/reports/generate", headers: map[string]string{"Authorization": goodToken, minerva.UserIDHeader: "admin"}, wantStatus: http.StatusOK, wantBody: `worker POST /api/reports/generate user="user-1"`},
		{name: "should protect zones that go to the app too", path: "/api/admin/users", headers: map[string]string{"Authorization": goodToken}, wantStatus: http.StatusOK, wantBody: `app POST /api/admin/users user="user-1"`},
		{name: "should drop a spoofed user on a public worker zone", path: "/api/public/ping", headers: map[string]string{minerva.UserIDHeader: "admin"}, wantStatus: http.StatusOK, wantBody: `worker POST /api/public/ping user=""`},
		{name: "should drop a spoofed user on the app", path: "/api/users/me", headers: map[string]string{minerva.UserIDHeader: "admin"}, wantStatus: http.StatusOK, wantBody: `app POST /api/users/me user=""`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			url := stack.URL + tt.path

			// Act
			got := send(t, http.MethodPost, url, tt.headers)

			// Assert
			if got.status != tt.wantStatus || got.body != tt.wantBody {
				t.Fatalf("expected %d %q, got %d %q", tt.wantStatus, tt.wantBody, got.status, got.body)
			}
		})
	}
}

// CASE: An app extends minerva with two filters of its own, like a Pingora request_filter
// VALIDATES: The filters run in the order of the config, after the built-in request id, before the upstream answers
func TestRunContext_ShouldRunFiltersInOrder_WhenTheConfigHasFilters(t *testing.T) {
	// Arrange
	tag := func(name string) minerva.Filter {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("X-Filters", name)
				w.Header().Set("X-Seen-Request-Id", middleware.RequestIDFrom(r.Context()))
				next.ServeHTTP(w, r)
			})
		}
	}
	stack := minervatest.Start(t, minerva.Config{Filters: []minerva.Filter{tag("first"), tag("second")}}, minervatest.Options{App: echo("app")})

	// Act
	got := send(t, http.MethodGet, stack.URL+"/api/health", nil)

	// Assert
	order := got.header.Values("X-Filters")
	if len(order) != 2 || order[0] != "first" || order[1] != "second" {
		t.Fatalf("expected filters first then second, got %q", order)
	}
	if id := got.header.Get(middleware.RequestIDHeader); id == "" || got.header.Get("X-Seen-Request-Id") != id {
		t.Fatalf("the filter saw request id %q, the client got %q", got.header.Get("X-Seen-Request-Id"), id)
	}
}

// CASE: minerva boots with a broken config or a broken environment
// VALIDATES: It refuses to listen and names every problem, instead of serving traffic with half a config
func TestRunContext_ShouldRefuseToBoot_WhenConfigOrEnvIsBroken(t *testing.T) {
	appSocket := socketPath(t)
	tests := []struct {
		name    string
		cfg     minerva.Config
		env     map[string]string
		mention []string
	}{
		{name: "should name a route without a target", cfg: minerva.Config{Routes: []minerva.Route{{Pattern: "/api/x/"}}}, mention: []string{`"/api/x/"`, "minerva.App or minerva.Worker"}},
		{name: "should name a worker route when no worker runs", cfg: minerva.Config{Routes: []minerva.Route{{Pattern: "/api/reports/", To: minerva.Worker}}}, mention: []string{`"/api/reports/"`, minerva.EnvWorkerSocket}},
		{name: "should name colliding routes", cfg: minerva.Config{Routes: []minerva.Route{{Pattern: "/api/x/", To: minerva.App}, {Pattern: "/api/x/", To: minerva.App}}}, mention: []string{`"/api/x/"`}},
		{name: "should name a nil filter", cfg: minerva.Config{Filters: []minerva.Filter{nil}}, mention: []string{"filter 0 is nil"}},
		{name: "should stop when an authenticator cannot start", cfg: minerva.Config{Routes: []minerva.Route{{Pattern: "/api/x/", To: minerva.App, Auth: failingStart{}}}}, mention: []string{`"/api/x/"`, "jwks down"}},
		{name: "should name the missing app socket", env: map[string]string{minerva.EnvAppSocket: ""}, mention: []string{minerva.EnvAppSocket + " is required"}},
		{name: "should refuse idle connections that outlive the app keep-alive", env: map[string]string{minerva.EnvIdleConnTimeout: "5s", minerva.EnvAppKeepAliveTimeout: "5s"}, mention: []string{minerva.EnvIdleConnTimeout, minerva.EnvAppKeepAliveTimeout}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			values := map[string]string{minerva.EnvAppSocket: appSocket, minerva.EnvListen: "127.0.0.1:0"}
			for key, value := range tt.env {
				values[key] = value
			}
			opts := minerva.Options{Getenv: func(key string) string { return values[key] }, Stdout: io.Discard}

			// Act
			err := minerva.RunContext(context.Background(), tt.cfg, opts)

			// Assert
			requireMentions(t, err, tt.mention...)
		})
	}
}

// CASE: The binary is called with a subcommand it does not know
// VALIDATES: It returns ErrUsage so main exits with code 2 instead of starting to listen
func TestRunContext_ShouldReturnUsage_WhenTheArgumentsAreUnknown(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "should reject an unknown subcommand", args: []string{"serve"}},
		{name: "should reject extra arguments after routes", args: []string{minerva.CommandRoutes, "extra"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			opts := minerva.Options{Args: tt.args, Getenv: func(string) string { return "" }, Stdout: io.Discard}

			// Act
			err := minerva.RunContext(context.Background(), minerva.Config{}, opts)

			// Assert
			if !errors.Is(err, minerva.ErrUsage) {
				t.Fatalf("expected ErrUsage, got %v", err)
			}
		})
	}
}

// CASE: A developer runs the routes subcommand to see where each zone goes
// VALIDATES: It prints every route with its target and auth, and the catch-all to the app, without needing any env
func TestRunContext_ShouldPrintTheRouteTable_WhenAskedForRoutes(t *testing.T) {
	// Arrange
	var out bytes.Buffer
	cfg := minerva.Config{Routes: []minerva.Route{
		{Pattern: "/api/reports/", To: minerva.Worker, Auth: tokens{}},
		{Pattern: "/api/public/", To: minerva.Worker},
	}}
	opts := minerva.Options{Args: []string{minerva.CommandRoutes}, Getenv: func(string) string { return "" }, Stdout: &out}

	// Act
	err := minerva.RunContext(context.Background(), cfg, opts)

	// Assert
	want := "PATTERN        TO      AUTH\n" +
		"/api/reports/  worker  tokens\n" +
		"/api/public/   worker  -\n" +
		"*              app     -\n"
	if err != nil || out.String() != want {
		t.Fatalf("expected the table\n%s\ngot (%v)\n%s", want, err, out.String())
	}
}
