package minerva

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"text/tabwriter"

	"github.com/norman404/minerva/middleware"
)

type Target string

const (
	App    Target = "app"
	Worker Target = "worker"
)

type Filter = middleware.Middleware

type Route struct {
	Pattern string
	To      Target
	Auth    Authenticator
}

type Config struct {
	Routes  []Route
	Filters []Filter
}

type upstreams struct {
	app    *Upstream
	worker *Upstream
}

func (c Config) validate() error {
	var problems []error
	for i, route := range c.Routes {
		if route.Pattern == "" {
			problems = append(problems, fmt.Errorf("route %d has no Pattern", i))
		}
		if route.To != App && route.To != Worker {
			problems = append(problems, fmt.Errorf("route %q: To must be minerva.App or minerva.Worker, got %q", route.Pattern, route.To))
		}
	}
	for i, filter := range c.Filters {
		if filter == nil {
			problems = append(problems, fmt.Errorf("filter %d is nil", i))
		}
	}
	return errors.Join(problems...)
}

func (c Config) handler(ups upstreams, logger *slog.Logger) (http.Handler, error) {
	proxies := map[Target]http.Handler{App: ups.app.Proxy(logger)}
	if ups.worker != nil {
		proxies[Worker] = ups.worker.Proxy(logger)
	}
	router := NewRouter(proxies[App])
	var problems []error
	for _, route := range c.Routes {
		target, ok := proxies[route.To]
		if !ok {
			problems = append(problems, fmt.Errorf("route %q goes to the worker but no worker is running: %s is not set", route.Pattern, EnvWorkerSocket))
			continue
		}
		if route.Auth != nil {
			target = authenticate(route.Auth, logger, target)
		}
		if err := router.Handle(route.Pattern, target); err != nil {
			problems = append(problems, err)
		}
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	filters := append([]Filter{middleware.RequestID, middleware.AccessLog(logger), stripIdentity}, c.Filters...)
	return middleware.Chain(router, filters...), nil
}

func (c Config) writeRoutes(w io.Writer) error {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "PATTERN\tTO\tAUTH")
	for _, route := range c.Routes {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", route.Pattern, route.To, authName(route.Auth))
	}
	_, _ = fmt.Fprintf(table, "*\t%s\t-\n", App)
	return table.Flush()
}

func (c Config) logAttrs(addr string, ups upstreams) []any {
	attrs := []any{slog.String("addr", addr)}
	for _, route := range c.Routes {
		target := string(route.To)
		if route.Auth != nil {
			target += " auth=" + authName(route.Auth)
		}
		attrs = append(attrs, slog.String(route.Pattern, target))
	}
	attrs = append(attrs, slog.String("*", string(App)), slog.Bool("worker", ups.worker != nil))
	return attrs
}

func authName(auth Authenticator) string {
	if auth == nil {
		return "-"
	}
	if named, ok := auth.(fmt.Stringer); ok {
		return named.String()
	}
	return fmt.Sprintf("%T", auth)
}
