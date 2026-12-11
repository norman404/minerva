package minerva

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"

	"github.com/norman404/minerva/middleware"
)

const UserIDHeader = "X-User-Id"

var errNoUserID = errors.New("the authenticator returned an identity without UserID")

type Identity struct {
	UserID string
}

type Authenticator interface {
	Authenticate(r *http.Request) (Identity, error)
}

type Starter interface {
	Start(ctx context.Context, rt Runtime) error
}

type Challenger interface {
	Challenge() string
}

type Runtime struct {
	Logger *slog.Logger
	Getenv func(string) string
	App    *Upstream
}

func UserID(r *http.Request) (string, bool) {
	id := r.Header.Get(UserIDHeader)
	return id, id != ""
}

func authenticate(auth Authenticator, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, err := auth.Authenticate(r)
		if err == nil && identity.UserID == "" {
			err = errNoUserID
		}
		if err != nil {
			logger.LogAttrs(r.Context(), slog.LevelDebug, "unauthenticated",
				slog.String("request_id", middleware.RequestIDFrom(r.Context())),
				slog.String("path", r.URL.Path),
				slog.String("reason", err.Error()),
			)
			unauthorized(w, auth)
			return
		}
		r.Header.Set(UserIDHeader, identity.UserID)
		next.ServeHTTP(w, r)
	})
}

func stripIdentity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(UserIDHeader)
		next.ServeHTTP(w, r)
	})
}

func unauthorized(w http.ResponseWriter, auth Authenticator) {
	if challenger, ok := auth.(Challenger); ok {
		w.Header().Set("WWW-Authenticate", challenger.Challenge())
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
}

func startAuthenticators(ctx context.Context, routes []Route, rt Runtime) error {
	var started []Authenticator
	var problems []error
	for _, route := range routes {
		starter, ok := route.Auth.(Starter)
		if !ok || contains(started, route.Auth) {
			continue
		}
		started = append(started, route.Auth)
		if err := starter.Start(ctx, rt); err != nil {
			problems = append(problems, fmt.Errorf("auth for route %q: %w", route.Pattern, err))
		}
	}
	return errors.Join(problems...)
}

func contains(started []Authenticator, auth Authenticator) bool {
	kind := reflect.TypeOf(auth)
	if !kind.Comparable() {
		return false
	}
	for _, seen := range started {
		if reflect.TypeOf(seen) == kind && seen == auth {
			return true
		}
	}
	return false
}
