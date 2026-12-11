package minerva

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/norman404/minerva/internal/env"
	"github.com/norman404/minerva/middleware"
	"github.com/norman404/minerva/unixsock"
)

func ServeWorker(handler http.Handler) {
	runMain("worker", func(ctx context.Context, opts Options) error {
		return ServeWorkerContext(ctx, handler, opts)
	})
}

func ServeWorkerContext(ctx context.Context, handler http.Handler, opts Options) error {
	opts = opts.withDefaults()
	if handler == nil {
		return errors.New("minerva: the worker needs an http.Handler, got nil")
	}
	e := env.New(opts.Getenv)
	socket := e.Required(EnvWorkerSocket)
	if err := e.Err(); err != nil {
		return err
	}
	listener, err := unixsock.Listen(socket)
	if err != nil {
		return err
	}
	opts.Logger.Info("worker listening", slog.String("socket", socket))
	return Serve(ctx, listener, middleware.RequestID(NewRouter(handler)), ServeOptions{Logger: opts.Logger, IdleTimeout: workerKeepAliveTimeout})
}
