package minervatest

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/norman404/minerva"
)

const readyTimeout = 5 * time.Second

type Options struct {
	App    http.Handler
	Worker http.Handler
	Env    map[string]string
}

type Stack struct {
	URL          string
	AppSocket    string
	WorkerSocket string
}

func Start(t testing.TB, cfg minerva.Config, opts Options) *Stack {
	t.Helper()
	dir, err := os.MkdirTemp("", "mnv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	addr := freeAddr(t)
	stack := &Stack{URL: "http://" + addr, AppSocket: filepath.Join(dir, "app.sock")}
	app := opts.App
	if app == nil {
		app = http.NotFoundHandler()
	}
	serveApp(t, stack.AppSocket, app)

	values := map[string]string{minerva.EnvListen: addr, minerva.EnvAppSocket: stack.AppSocket}
	if opts.Worker != nil {
		stack.WorkerSocket = filepath.Join(dir, "worker.sock")
		values[minerva.EnvWorkerSocket] = stack.WorkerSocket
	}
	for key, value := range opts.Env {
		values[key] = value
	}
	options := minerva.Options{
		Getenv: func(key string) string { return values[key] },
		Stdout: io.Discard,
		Logger: slog.New(slog.DiscardHandler),
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("minerva stopped with %v", err)
			}
		}
	})
	if opts.Worker != nil {
		wg.Go(func() { errs <- minerva.ServeWorkerContext(ctx, opts.Worker, options) })
		waitReady(t, unixClient(stack.WorkerSocket), "http://worker/healthz", errs)
	}
	wg.Go(func() { errs <- minerva.RunContext(ctx, cfg, options) })
	waitReady(t, http.DefaultClient, stack.URL+"/healthz", errs)
	return stack
}

func freeAddr(t testing.TB) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr
}

func serveApp(t testing.TB, socket string, handler http.Handler) {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func unixClient(socket string) *http.Client {
	return &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
	}
}

func waitReady(t testing.TB, client *http.Client, url string, errs <-chan error) {
	t.Helper()
	deadline := time.Now().Add(readyTimeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-errs:
			t.Fatalf("minerva exited before %s was ready: %v", url, err)
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s was not ready after %s", url, readyTimeout)
}
