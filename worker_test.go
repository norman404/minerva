package minerva_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/norman404/minerva"
	"github.com/norman404/minerva/middleware"
)

func unixGet(t *testing.T, socket, path string, headers map[string]string) string {
	t.Helper()
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}
	req, _ := http.NewRequest(http.MethodGet, "http://worker"+path, nil)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Do(req)
		if err == nil {
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			return string(body)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker never answered on %s: %v", socket, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// CASE: minerva forwards a request with its request id to a worker that only wrote a plain net/http mux
// VALIDATES: The worker serves that mux on its socket, keeps the request id minerva issued and answers the health check comal probes
func TestServeWorkerContext_ShouldServeTheMuxAndHealth_WhenTheSocketIsSet(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/hello", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "hola %s", middleware.RequestIDFrom(r.Context()))
	})
	socket := socketPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- minerva.ServeWorkerContext(ctx, mux, minerva.Options{Getenv: func(key string) string {
			return map[string]string{minerva.EnvWorkerSocket: socket}[key]
		}})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the worker stopped with %v", err)
		}
	})
	tests := []struct {
		name    string
		path    string
		headers map[string]string
		want    string
	}{
		{name: "should serve the mux with the request id from minerva", path: "/api/hello", headers: map[string]string{middleware.RequestIDHeader: "REQ123"}, want: "hola REQ123"},
		{name: "should answer the health check", path: "/healthz", want: "ok"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			headers := tt.headers

			// Act
			got := unixGet(t, socket, tt.path, headers)

			// Assert
			if got != tt.want {
				t.Fatalf("expected %q, got %q", tt.want, got)
			}
		})
	}
}

// CASE: The worker binary starts without a handler or outside comal, without its socket
// VALIDATES: It refuses to start and says what is missing
func TestServeWorkerContext_ShouldRefuseToStart_WhenSomethingIsMissing(t *testing.T) {
	tests := []struct {
		name    string
		handler http.Handler
		mention string
	}{
		{name: "should reject a nil handler", handler: nil, mention: "got nil"},
		{name: "should name the missing socket", handler: http.NotFoundHandler(), mention: minerva.EnvWorkerSocket + " is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			opts := minerva.Options{Getenv: func(string) string { return "" }}

			// Act
			err := minerva.ServeWorkerContext(context.Background(), tt.handler, opts)

			// Assert
			requireMentions(t, err, tt.mention)
		})
	}
}
