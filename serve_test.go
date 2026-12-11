package minerva_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/norman404/minerva"
)

// CASE: The process gets SIGTERM while a slow request is still running
// VALIDATES: Serve stops accepting, lets the request finish with its real answer and returns nil
func TestServe_ShouldFinishInFlightRequest_WhenTheContextIsCancelled(t *testing.T) {
	// Arrange
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- minerva.Serve(ctx, listener, handler, minerva.ServeOptions{}) }()
	response := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String() + "/slow")
		if err != nil {
			response <- err.Error()
			return
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		response <- string(body)
	}()
	<-entered

	// Act
	cancel()
	time.Sleep(50 * time.Millisecond)
	close(release)

	// Assert
	if got := <-response; got != "done" {
		t.Fatalf("expected the in-flight request to finish, got %q", got)
	}
	if err := <-served; err != nil {
		t.Fatalf("expected a clean shutdown, got %v", err)
	}
}

// CASE: The listener handed to Serve is already closed
// VALIDATES: Serve returns the error right away instead of blocking until shutdown
func TestServe_ShouldReturnTheError_WhenTheListenerIsClosed(t *testing.T) {
	// Arrange
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()

	// Act
	err = minerva.Serve(context.Background(), listener, http.NotFoundHandler(), minerva.ServeOptions{})

	// Assert
	if err == nil {
		t.Fatal("expected an error from a closed listener")
	}
}
