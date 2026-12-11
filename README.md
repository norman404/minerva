# minerva

minerva is the entry point of a stack with three processes: minerva on TCP, your app on a unix socket, and an optional Go worker on another unix socket for heavy endpoints. minerva catches all the traffic, sends each request to the app or to the worker, and can check auth before a request goes through.

It only does networking. It doesn't know which runtime or framework runs behind each socket.

```text
client ──TCP──▶ minerva ──unix──▶ app      every route by default
                        └─unix──▶ worker   the routes you send there
```

[comal](https://github.com/norman404/comal) scaffolds and runs the three processes for you, but minerva doesn't need it.

## Install

```sh
go get github.com/norman404/minerva@latest
```

Requires Go 1.26 or newer.

## The standard binary

`cmd/minerva` sends every request to the app:

```sh
go install github.com/norman404/minerva/cmd/minerva@latest
MINERVA_APP_SOCKET=/run/app/app.sock minerva
```

## Configuration as Go code

To send routes to the worker, check auth or add filters, write your own `main` package around a `minerva.Config`:

```go
package main

import (
	"net/http"

	"github.com/norman404/minerva"
	"github.com/norman404/minerva/jwtauth"
)

var auth = jwtauth.JWKS(jwtauth.JWKSOptions{Path: "/api/auth/jwks", IssuerEnv: "AUTH_URL"})

func main() {
	minerva.Run(minerva.Config{
		Routes: []minerva.Route{
			{Pattern: "/api/reports/", To: minerva.Worker, Auth: auth},
			{Pattern: "GET /api/me", To: minerva.App, Auth: auth},
		},
		Filters: []minerva.Filter{securityHeaders},
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}
```

- `Pattern` is an [`http.ServeMux` pattern](https://pkg.go.dev/net/http#hdr-Patterns), so it can name a method.
- `To` is `minerva.App` or `minerva.Worker`. Whatever no route matches goes to the app.
- A route to the worker needs `MINERVA_WORKER_SOCKET`. Without it, minerva refuses to start.
- minerva answers `GET /healthz` itself.

`minerva routes` prints where each pattern goes, then exits:

```text
PATTERN        TO      AUTH
/api/reports/  worker  jwt /api/auth/jwks
GET /api/me    app     jwt /api/auth/jwks
*              app     -
```

## Auth

A route with `Auth` only goes through when its `Authenticator` accepts the request:

```go
type Authenticator interface {
	Authenticate(r *http.Request) (minerva.Identity, error)
}
```

- On success, minerva sets `X-User-Id` to `Identity.UserID` and sends the request on.
- On an error or an empty `UserID`, it answers `401` with `{"error":"unauthorized"}`.
- On every request, minerva removes the `X-User-Id` the client sent, so the app and the worker can trust the header.
- Implement `minerva.Starter` to load keys or config when minerva starts. `minerva.Runtime` gives you the logger, the environment and a client to the app.
- Implement `minerva.Challenger` to set `WWW-Authenticate` on the 401.

`jwtauth.JWKS` verifies bearer JWTs with the keys the app serves at `Path`. The issuer and the audience must be the origin of the URL in the `IssuerEnv` variable. It accepts EdDSA unless you set `Algorithms`.

## Filters

A `minerva.Filter` is a `func(http.Handler) http.Handler` that wraps every request. Yours run in order, after the built-in ones: request id, access log and the removal of the client's `X-User-Id`.

## Worker

```go
package main

import (
	"fmt"
	"net/http"

	"github.com/norman404/minerva"
)

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/reports/generate", generate)
	minerva.ServeWorker(mux)
}

func generate(w http.ResponseWriter, r *http.Request) {
	userID, ok := minerva.UserID(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	fmt.Fprintf(w, "report for %s\n", userID)
}
```

`ServeWorker` listens on `MINERVA_WORKER_SOCKET` with mode `0600`, answers `GET /healthz` and keeps the request id minerva assigned. When `main` has to open something first, like a database pool, use `ServeWorkerContext` and close it when that returns.

## Environment

| Variable | Default | Meaning |
| --- | --- | --- |
| `MINERVA_LISTEN` | `127.0.0.1:8080` | TCP address minerva listens on |
| `MINERVA_APP_SOCKET` | required | Unix socket of the app |
| `MINERVA_WORKER_SOCKET` | empty | Unix socket of the worker; empty means there is no worker |
| `MINERVA_MAX_IDLE_CONNS_PER_HOST` | `1024` | Idle connections kept per upstream |
| `MINERVA_IDLE_CONN_TIMEOUT` | `4s` | How long minerva keeps an idle upstream connection |
| `MINERVA_APP_KEEPALIVE_TIMEOUT` | `5s` | Keep-alive timeout of the app server |
| `MINERVA_APP_RESPONSE_HEADER_TIMEOUT` | `10s` | Time the app has to start answering |
| `MINERVA_WORKER_RESPONSE_HEADER_TIMEOUT` | `60s` | Time the worker has to start answering |

`MINERVA_IDLE_CONN_TIMEOUT` must stay below `MINERVA_APP_KEEPALIVE_TIMEOUT`, and minerva refuses to start otherwise. Node and Bun close idle connections after 5 seconds. If minerva kept them longer, it would reuse a connection the app already closed and answer 502.

## Testing

`minervatest.Start` runs minerva with your config, plus fake app and worker handlers on real unix sockets:

```go
func TestReportsNeedAToken(t *testing.T) {
	stack := minervatest.Start(t, minerva.Config{Routes: routes}, minervatest.Options{
		App:    http.NotFoundHandler(),
		Worker: http.NotFoundHandler(),
		Env:    map[string]string{"AUTH_URL": "http://localhost:8080"},
	})

	resp, err := http.Post(stack.URL+"/api/reports/generate", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
}
```

## Packages

| Package | What it has |
| --- | --- |
| `minerva` | `Run`, `ServeWorker`, `Config`, `Route`, `Filter`, the auth interfaces and the lower-level `Router`, `Unix` upstream and `Serve` |
| `jwtauth` | JWT verification against a JWKS the app serves |
| `middleware` | `RequestID`, `AccessLog` and `Chain` |
| `unixsock` | `Listen` on a unix socket, removing a stale one and refusing a live one |
| `minervatest` | The test stack above |
| `cmd/minerva` | The standard binary |
| `cmd/bench` | Load generator that compares targets over TCP or unix sockets |

## License

[MIT](LICENSE)
