package minerva

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/norman404/minerva/middleware"
)

const defaultDialTimeout = 2 * time.Second

var ErrIdleOutlivesUpstream = errors.New("idle connections outlive the upstream keep-alive")

type UpstreamOptions struct {
	MaxIdleConnsPerHost   int
	IdleConnTimeout       time.Duration
	KeepAliveTimeout      time.Duration
	ResponseHeaderTimeout time.Duration
	DialTimeout           time.Duration
	Rewrite               func(*httputil.ProxyRequest)
	ModifyResponse        func(*http.Response) error
}

type Upstream struct {
	name      string
	target    *url.URL
	transport *http.Transport
	rewrite   func(*httputil.ProxyRequest)
	modify    func(*http.Response) error
}

func Unix(name, socket string, opts UpstreamOptions) (*Upstream, error) {
	if err := validateUpstream(name, socket, opts); err != nil {
		return nil, err
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	return &Upstream{
		name:   name,
		target: &url.URL{Scheme: "http", Host: name},
		transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socket)
			},
			MaxIdleConns:          opts.MaxIdleConnsPerHost,
			MaxIdleConnsPerHost:   opts.MaxIdleConnsPerHost,
			IdleConnTimeout:       opts.IdleConnTimeout,
			ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
			DisableCompression:    true,
		},
		rewrite: opts.Rewrite,
		modify:  opts.ModifyResponse,
	}, nil
}

func validateUpstream(name, socket string, opts UpstreamOptions) error {
	var problems []error
	fail := func(format string, args ...any) {
		problems = append(problems, fmt.Errorf("upstream %q: "+format, append([]any{name}, args...)...))
	}
	if name == "" {
		fail("name is required")
	}
	if socket == "" {
		fail("socket path is required")
	}
	if opts.MaxIdleConnsPerHost < 1 {
		fail("MaxIdleConnsPerHost must be at least 1, got %d", opts.MaxIdleConnsPerHost)
	}
	if opts.IdleConnTimeout <= 0 {
		fail("IdleConnTimeout must be positive, got %s", opts.IdleConnTimeout)
	}
	if opts.KeepAliveTimeout <= 0 {
		fail("KeepAliveTimeout must be the idle keep-alive cut of the upstream server, got %s", opts.KeepAliveTimeout)
	}
	if opts.IdleConnTimeout > 0 && opts.KeepAliveTimeout > 0 && opts.IdleConnTimeout >= opts.KeepAliveTimeout {
		fail("%w: IdleConnTimeout %s must be below KeepAliveTimeout %s, the upstream closes idle connections at that point and reusing one turns a request into a 502", ErrIdleOutlivesUpstream, opts.IdleConnTimeout, opts.KeepAliveTimeout)
	}
	return errors.Join(problems...)
}

func (u *Upstream) Name() string {
	return u.name
}

func (u *Upstream) URL(path string) string {
	return u.target.String() + path
}

func (u *Upstream) Client(timeout time.Duration) *http.Client {
	return &http.Client{Transport: u.transport, Timeout: timeout}
}

func (u *Upstream) Close() {
	u.transport.CloseIdleConnections()
}

func (u *Upstream) Proxy(logger *slog.Logger) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u.target)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			if u.rewrite != nil {
				u.rewrite(pr)
			}
		},
		Transport:     u.transport,
		FlushInterval: -1,
		ModifyResponse: func(res *http.Response) error {
			res.Header.Del(middleware.RequestIDHeader)
			if u.modify != nil {
				return u.modify(res)
			}
			return nil
		},
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(r.Context().Err(), context.Canceled) {
				return
			}
			logger.LogAttrs(r.Context(), slog.LevelError, "upstream unavailable",
				slog.String("upstream", u.name),
				slog.String("request_id", middleware.RequestIDFrom(r.Context())),
				slog.String("path", r.URL.Path),
				slog.String("error", err.Error()),
			)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"upstream unavailable"}`)
		},
	}
}
