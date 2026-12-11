package minerva_test

import (
	"bufio"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/norman404/minerva"
	"github.com/norman404/minerva/middleware"
)

type fakeUpstream struct {
	socket string
	conns  atomic.Int64
}

func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mnv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "js.sock")
}

func startFakeUpstream(t *testing.T, handler http.Handler) *fakeUpstream {
	t.Helper()
	upstream := &fakeUpstream{socket: socketPath(t)}
	listener, err := net.Listen("unix", upstream.socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: handler,
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				upstream.conns.Add(1)
			}
		},
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return upstream
}

func upstreamOptions(maxIdlePerHost int) minerva.UpstreamOptions {
	return minerva.UpstreamOptions{
		MaxIdleConnsPerHost:   maxIdlePerHost,
		IdleConnTimeout:       30 * time.Second,
		KeepAliveTimeout:      time.Minute,
		ResponseHeaderTimeout: 5 * time.Second,
	}
}

func startGateway(t *testing.T, socket string, opts minerva.UpstreamOptions) *httptest.Server {
	t.Helper()
	upstream, err := minerva.Unix("js", socket, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(upstream.Close)
	logger := slog.New(slog.DiscardHandler)
	gateway := httptest.NewServer(middleware.Chain(upstream.Proxy(logger), middleware.RequestID, middleware.AccessLog(logger)))
	t.Cleanup(gateway.Close)
	return gateway
}

func newClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{MaxIdleConnsPerHost: 64}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func requireMentions(t *testing.T, err error, fragments ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, fragment := range fragments {
		if !strings.Contains(err.Error(), fragment) {
			t.Fatalf("error should mention %q, got %v", fragment, err)
		}
	}
}

// CASE: Someone tunes the gateway idle pool around the keep-alive cut of the upstream server
// VALIDATES: Values below the cut are accepted and values at or above it are rejected before any request is proxied
func TestUnix_ShouldGuardIdleTimeout_WhenItReachesTheUpstreamKeepAlive(t *testing.T) {
	tests := []struct {
		name    string
		idle    time.Duration
		wantErr bool
	}{
		{name: "should accept when it is just below the cut", idle: 9999 * time.Millisecond, wantErr: false},
		{name: "should reject when it equals the cut", idle: 10 * time.Second, wantErr: true},
		{name: "should reject when it is far above the cut", idle: 90 * time.Second, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			opts := upstreamOptions(16)
			opts.IdleConnTimeout = tt.idle
			opts.KeepAliveTimeout = 10 * time.Second

			// Act
			_, err := minerva.Unix("js", "/tmp/js.sock", opts)

			// Assert
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("wantErr=%v, got %v", tt.wantErr, err)
			}
			if tt.wantErr && !errors.Is(err, minerva.ErrIdleOutlivesUpstream) {
				t.Fatalf("expected ErrIdleOutlivesUpstream, got %v", err)
			}
		})
	}
}

// CASE: An upstream is declared without a name, a socket, a pool size or timeouts
// VALIDATES: Every problem is reported at once instead of one per restart
func TestUnix_ShouldReportEveryProblem_WhenOptionsAreMissing(t *testing.T) {
	// Arrange
	opts := minerva.UpstreamOptions{}

	// Act
	_, err := minerva.Unix("", "", opts)

	// Assert
	requireMentions(t, err, "name is required", "socket path is required", "MaxIdleConnsPerHost", "IdleConnTimeout", "KeepAliveTimeout")
}

// CASE: The browser calls the public host and the JS app runs behind the gateway on a Unix socket
// VALIDATES: The upstream receives the public Host header, not the internal socket host
func TestProxy_ShouldPreservePublicHost_WhenForwardingOverUnixSocket(t *testing.T) {
	// Arrange
	var seenHost string
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost = r.Host
	}))
	gateway := startGateway(t, upstream.socket, upstreamOptions(16))
	req, _ := http.NewRequest(http.MethodGet, gateway.URL+"/api/auth/get-session", nil)
	req.Host = "app.example.com"

	// Act
	resp, err := newClient(t).Do(req)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if seenHost != "app.example.com" {
		t.Fatalf("expected the upstream to see Host app.example.com, got %q", seenHost)
	}
}

// CASE: An attacker sends a forged X-Forwarded-For to dodge a per-IP rate limit in the upstream
// VALIDATES: The upstream receives exactly one address, the real peer of the gateway, plus the forwarded host and proto
func TestProxy_ShouldReplaceForgedForwardedFor_WhenClientSendsItsOwn(t *testing.T) {
	// Arrange
	var seen http.Header
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
	}))
	gateway := startGateway(t, upstream.socket, upstreamOptions(16))
	req, _ := http.NewRequest(http.MethodPost, gateway.URL+"/api/auth/sign-in/email", nil)
	req.Host = "app.example.com"
	req.Header.Set("X-Forwarded-For", "203.0.113.7")

	// Act
	resp, err := newClient(t).Do(req)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := seen.Values("X-Forwarded-For"); len(got) != 1 || got[0] != "127.0.0.1" {
		t.Fatalf("expected X-Forwarded-For [127.0.0.1], got %q", got)
	}
	if got := seen.Get("X-Forwarded-Host"); got != "app.example.com" {
		t.Fatalf("expected X-Forwarded-Host app.example.com, got %q", got)
	}
	if got := seen.Get("X-Forwarded-Proto"); got != "http" {
		t.Fatalf("expected X-Forwarded-Proto http, got %q", got)
	}
}

// CASE: A request crosses the gateway and the upstream and someone needs to correlate both logs
// VALIDATES: The id returned to the client is the same one the upstream received
func TestProxy_ShouldPropagateRequestID_WhenForwardingToTheUpstream(t *testing.T) {
	// Arrange
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get(middleware.RequestIDHeader))
	}))
	gateway := startGateway(t, upstream.socket, upstreamOptions(16))

	// Act
	resp, err := newClient(t).Get(gateway.URL + "/api/health")

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if got := resp.Header.Get(middleware.RequestIDHeader); got == "" || got != string(body) {
		t.Fatalf("client got id %q, upstream saw %q", got, body)
	}
}

// CASE: The upstream framework echoes X-Request-Id on every response, as Hono's requestId middleware does
// VALIDATES: The client receives exactly one X-Request-Id, the one the gateway issued
func TestProxy_ShouldReturnSingleRequestID_WhenTheUpstreamEchoesIt(t *testing.T) {
	// Arrange
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(middleware.RequestIDHeader, r.Header.Get(middleware.RequestIDHeader))
	}))
	gateway := startGateway(t, upstream.socket, upstreamOptions(16))

	// Act
	resp, err := newClient(t).Get(gateway.URL + "/api/health")

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := resp.Header.Values(middleware.RequestIDHeader); len(got) != 1 {
		t.Fatalf("expected exactly one X-Request-Id, got %q", got)
	}
}

// CASE: The upstream is down or restarting and nothing listens on the socket
// VALIDATES: The gateway answers a clean 502 JSON instead of hanging or crashing
func TestProxy_ShouldReturnBadGateway_WhenTheUpstreamIsNotListening(t *testing.T) {
	// Arrange
	gateway := startGateway(t, socketPath(t), upstreamOptions(16))

	// Act
	resp, err := newClient(t).Get(gateway.URL + "/api/health")

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "upstream unavailable") {
		t.Fatalf("expected 502 upstream unavailable, got %d %q", resp.StatusCode, body)
	}
}

// CASE: The upstream streams Server-Sent Events and keeps the response open
// VALIDATES: The first event reaches the client while the upstream is still producing, through the access log wrapper
func TestProxy_ShouldStreamEvents_WhenTheUpstreamFlushesBeforeFinishing(t *testing.T) {
	// Arrange
	release := make(chan struct{})
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	gateway := startGateway(t, upstream.socket, upstreamOptions(16))
	defer close(release)
	resp, err := newClient(t).Get(gateway.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	firstLine := make(chan string, 1)

	// Act
	go func() {
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		firstLine <- line
	}()

	// Assert
	select {
	case line := <-firstLine:
		if line != "data: first\n" {
			t.Fatalf("unexpected first line %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event was buffered: nothing arrived while the upstream kept the stream open")
	}
}

// CASE: An extension adds its own header on the way to the upstream, like a Pingora upstream_request_filter
// VALIDATES: The hook runs after the defaults, so the header arrives and the public host and single forwarded address survive
func TestProxy_ShouldApplyRewriteHook_AfterTheDefaultRewrite(t *testing.T) {
	// Arrange
	var seen http.Header
	var seenHost string
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		seenHost = r.Host
	}))
	opts := upstreamOptions(16)
	opts.Rewrite = func(pr *httputil.ProxyRequest) {
		pr.Out.Header.Set("X-Edge", "minerva")
	}
	gateway := startGateway(t, upstream.socket, opts)
	req, _ := http.NewRequest(http.MethodGet, gateway.URL+"/api/health", nil)
	req.Host = "app.example.com"

	// Act
	resp, err := newClient(t).Do(req)

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if seen.Get("X-Edge") != "minerva" || seenHost != "app.example.com" || len(seen.Values("X-Forwarded-For")) != 1 {
		t.Fatalf("expected X-Edge, public host and one forwarded address, got edge=%q host=%q xff=%q", seen.Get("X-Edge"), seenHost, seen.Values("X-Forwarded-For"))
	}
}

// CASE: An extension tags every upstream response, like a Pingora response_filter
// VALIDATES: The client sees the tag and still exactly one X-Request-Id
func TestProxy_ShouldApplyResponseHook_WhenTheUpstreamAnswers(t *testing.T) {
	// Arrange
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(middleware.RequestIDHeader, "echoed")
	}))
	opts := upstreamOptions(16)
	opts.ModifyResponse = func(res *http.Response) error {
		res.Header.Set("X-Served-By", "js")
		return nil
	}
	gateway := startGateway(t, upstream.socket, opts)

	// Act
	resp, err := newClient(t).Get(gateway.URL + "/api/health")

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Header.Get("X-Served-By") != "js" || len(resp.Header.Values(middleware.RequestIDHeader)) != 1 {
		t.Fatalf("expected X-Served-By js and one request id, got %q and %q", resp.Header.Get("X-Served-By"), resp.Header.Values(middleware.RequestIDHeader))
	}
}

func burst(t *testing.T, client *http.Client, url string, inFlight *atomic.Int64, gate *atomic.Pointer[chan struct{}], size, rounds int) {
	t.Helper()
	for round := range rounds {
		open := make(chan struct{})
		gate.Store(&open)
		var wg sync.WaitGroup
		for range size {
			wg.Go(func() {
				resp, err := client.Get(url)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			})
		}
		deadline := time.Now().Add(5 * time.Second)
		for inFlight.Load() < int64(size*(round+1)) {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: only %d requests reached the upstream", round, inFlight.Load())
			}
			time.Sleep(time.Millisecond)
		}
		close(open)
		wg.Wait()
	}
}

func connectionsOpenedFor(t *testing.T, maxIdlePerHost int) int64 {
	t.Helper()
	var inFlight atomic.Int64
	var gate atomic.Pointer[chan struct{}]
	upstream := startFakeUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		open := gate.Load()
		inFlight.Add(1)
		<-*open
	}))
	gateway := startGateway(t, upstream.socket, upstreamOptions(maxIdlePerHost))
	burst(t, newClient(t), gateway.URL+"/api/health", &inFlight, &gate, 20, 3)
	return upstream.conns.Load()
}

// CASE: Three bursts of 20 concurrent requests go through the gateway
// VALIDATES: A pool sized for the load reuses connections, while Go's default of 2 idle per host keeps redialing the upstream
func TestTransport_ShouldReuseConnections_WhenIdlePoolFitsTheLoad(t *testing.T) {
	// Arrange
	const sized, goDefault = 64, 2

	// Act
	withSizedPool := connectionsOpenedFor(t, sized)
	withDefaultPool := connectionsOpenedFor(t, goDefault)

	// Assert
	if withSizedPool != 20 {
		t.Fatalf("sized pool: expected 20 connections to the upstream, got %d", withSizedPool)
	}
	if withDefaultPool < 50 {
		t.Fatalf("default pool: expected about 56 connections from churn, got %d", withDefaultPool)
	}
}
