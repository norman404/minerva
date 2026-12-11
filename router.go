package minerva

import (
	"fmt"
	"io"
	"net/http"
)

const HealthPattern = "GET /healthz"

type Router struct {
	mux *http.ServeMux
}

func NewRouter(fallback http.Handler) *Router {
	if fallback == nil {
		fallback = http.HandlerFunc(notFound)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(HealthPattern, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.Handle("/", fallback)
	return &Router{mux: mux}
}

func (r *Router) Handle(pattern string, handler http.Handler) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("route %q: %v", pattern, recovered)
		}
	}()
	r.mux.Handle(pattern, handler)
	return nil
}

func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mux.ServeHTTP(w, req)
}

func notFound(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `{"error":"not found"}`)
}
