package minerva

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/norman404/minerva/internal/env"
)

const (
	EnvListen                      = "MINERVA_LISTEN"
	EnvAppSocket                   = "MINERVA_APP_SOCKET"
	EnvWorkerSocket                = "MINERVA_WORKER_SOCKET"
	EnvMaxIdleConnsPerHost         = "MINERVA_MAX_IDLE_CONNS_PER_HOST"
	EnvIdleConnTimeout             = "MINERVA_IDLE_CONN_TIMEOUT"
	EnvAppKeepAliveTimeout         = "MINERVA_APP_KEEPALIVE_TIMEOUT"
	EnvAppResponseHeaderTimeout    = "MINERVA_APP_RESPONSE_HEADER_TIMEOUT"
	EnvWorkerResponseHeaderTimeout = "MINERVA_WORKER_RESPONSE_HEADER_TIMEOUT"
)

const (
	DefaultListen                      = "127.0.0.1:8080"
	defaultMaxIdleConnsPerHost         = 1024
	defaultIdleConnTimeout             = 4 * time.Second
	defaultAppKeepAliveTimeout         = 5 * time.Second
	defaultAppResponseHeaderTimeout    = 10 * time.Second
	defaultWorkerResponseHeaderTimeout = 60 * time.Second
	workerKeepAliveTimeout             = DefaultIdleTimeout
)

const CommandRoutes = "routes"

var ErrUsage = errors.New("usage: minerva [routes]")

type Options struct {
	Args   []string
	Getenv func(string) string
	Stdout io.Writer
	Logger *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

type settings struct {
	listen                      string
	appSocket                   string
	workerSocket                string
	maxIdleConnsPerHost         int
	idleConnTimeout             time.Duration
	appKeepAliveTimeout         time.Duration
	appResponseHeaderTimeout    time.Duration
	workerResponseHeaderTimeout time.Duration
}

func loadSettings(getenv func(string) string) (settings, error) {
	e := env.New(getenv)
	s := settings{
		listen:                      e.Default(EnvListen, DefaultListen),
		appSocket:                   e.Required(EnvAppSocket),
		workerSocket:                e.Default(EnvWorkerSocket, ""),
		maxIdleConnsPerHost:         e.PositiveInt(EnvMaxIdleConnsPerHost, defaultMaxIdleConnsPerHost),
		idleConnTimeout:             e.Duration(EnvIdleConnTimeout, defaultIdleConnTimeout),
		appKeepAliveTimeout:         e.Duration(EnvAppKeepAliveTimeout, defaultAppKeepAliveTimeout),
		appResponseHeaderTimeout:    e.Duration(EnvAppResponseHeaderTimeout, defaultAppResponseHeaderTimeout),
		workerResponseHeaderTimeout: e.Duration(EnvWorkerResponseHeaderTimeout, defaultWorkerResponseHeaderTimeout),
	}
	if s.idleConnTimeout >= s.appKeepAliveTimeout {
		e.Fail("%s (%s) must be below %s (%s): the app closes idle keep-alive connections at that point and reusing one turns a request into a 502",
			EnvIdleConnTimeout, s.idleConnTimeout, EnvAppKeepAliveTimeout, s.appKeepAliveTimeout)
	}
	return s, e.Err()
}

func Run(cfg Config) {
	runMain("minerva", func(ctx context.Context, opts Options) error {
		return RunContext(ctx, cfg, opts)
	})
}

func RunContext(ctx context.Context, cfg Config, opts Options) error {
	opts = opts.withDefaults()
	if err := cfg.validate(); err != nil {
		return err
	}
	switch {
	case len(opts.Args) == 1 && opts.Args[0] == CommandRoutes:
		return cfg.writeRoutes(opts.Stdout)
	case len(opts.Args) > 0:
		return fmt.Errorf("%w, got %q", ErrUsage, strings.Join(opts.Args, " "))
	}
	s, err := loadSettings(opts.Getenv)
	if err != nil {
		return err
	}
	app, err := Unix("app", s.appSocket, UpstreamOptions{
		MaxIdleConnsPerHost:   s.maxIdleConnsPerHost,
		IdleConnTimeout:       s.idleConnTimeout,
		KeepAliveTimeout:      s.appKeepAliveTimeout,
		ResponseHeaderTimeout: s.appResponseHeaderTimeout,
	})
	if err != nil {
		return err
	}
	defer app.Close()
	ups := upstreams{app: app}
	if s.workerSocket != "" {
		worker, err := Unix("worker", s.workerSocket, UpstreamOptions{
			MaxIdleConnsPerHost:   s.maxIdleConnsPerHost,
			IdleConnTimeout:       s.idleConnTimeout,
			KeepAliveTimeout:      workerKeepAliveTimeout,
			ResponseHeaderTimeout: s.workerResponseHeaderTimeout,
		})
		if err != nil {
			return err
		}
		defer worker.Close()
		ups.worker = worker
	}
	handler, err := cfg.handler(ups, opts.Logger)
	if err != nil {
		return err
	}
	if err := startAuthenticators(ctx, cfg.Routes, Runtime{Logger: opts.Logger, Getenv: opts.Getenv, App: app}); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", s.listen)
	if err != nil {
		return err
	}
	opts.Logger.Info("minerva listening", cfg.logAttrs(listener.Addr().String(), ups)...)
	return Serve(ctx, listener, handler, ServeOptions{Logger: opts.Logger})
}

func runMain(name string, run func(context.Context, Options) error) {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, Options{Args: os.Args[1:], Getenv: os.Getenv, Stdout: os.Stdout, Logger: logger})
	stop()
	if errors.Is(err, ErrUsage) {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err != nil {
		logger.Error(name+" stopped", slog.String("error", err.Error()))
		os.Exit(1)
	}
}
