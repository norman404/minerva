package jwtauth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/time/rate"

	"github.com/norman404/minerva"
	"github.com/norman404/minerva/internal/env"
)

const (
	defaultLeeway = 5 * time.Second
	jwksTimeout   = 5 * time.Second
	challenge     = `Bearer error="invalid_token"`
)

var (
	ErrNoSubject  = errors.New("token has no subject")
	ErrNoBearer   = errors.New("the Authorization header has no bearer token")
	ErrNotStarted = errors.New("jwtauth: the JWKS verifier was not started, minerva starts it at boot")
)

type VerifierOptions struct {
	Issuer     string
	Audience   string
	Algorithms []string
	Leeway     time.Duration
}

type Verifier struct {
	keyfunc jwt.Keyfunc
	parser  *jwt.Parser
}

func NewVerifier(keyfunc jwt.Keyfunc, opts VerifierOptions) (*Verifier, error) {
	var problems []error
	if keyfunc == nil {
		problems = append(problems, errors.New("jwtauth: a keyfunc is required"))
	}
	if opts.Issuer == "" {
		problems = append(problems, errors.New("jwtauth: Issuer is required, an empty one would accept tokens from any issuer"))
	}
	if opts.Audience == "" {
		problems = append(problems, errors.New("jwtauth: Audience is required, an empty one would accept tokens meant for any audience"))
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	algorithms := opts.Algorithms
	if len(algorithms) == 0 {
		algorithms = []string{jwt.SigningMethodEdDSA.Alg()}
	}
	leeway := opts.Leeway
	if leeway <= 0 {
		leeway = defaultLeeway
	}
	return &Verifier{
		keyfunc: keyfunc,
		parser: jwt.NewParser(
			jwt.WithValidMethods(algorithms),
			jwt.WithExpirationRequired(),
			jwt.WithIssuer(opts.Issuer),
			jwt.WithAudience(opts.Audience),
			jwt.WithLeeway(leeway),
		),
	}, nil
}

func (v *Verifier) Subject(raw string) (string, error) {
	token, err := v.parser.Parse(raw, v.keyfunc)
	if err != nil {
		return "", err
	}
	subject, err := token.Claims.GetSubject()
	if err != nil {
		return "", err
	}
	if subject == "" {
		return "", ErrNoSubject
	}
	return subject, nil
}

func (v *Verifier) Authenticate(r *http.Request) (minerva.Identity, error) {
	raw, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		return minerva.Identity{}, ErrNoBearer
	}
	subject, err := v.Subject(raw)
	if err != nil {
		return minerva.Identity{}, err
	}
	return minerva.Identity{UserID: subject}, nil
}

func (v *Verifier) Challenge() string {
	return challenge
}

func (v *Verifier) String() string {
	return "jwt"
}

type JWKSOptions struct {
	Path       string
	IssuerEnv  string
	Algorithms []string
}

type JWKSVerifier struct {
	opts     JWKSOptions
	verifier *Verifier
}

func JWKS(opts JWKSOptions) *JWKSVerifier {
	return &JWKSVerifier{opts: opts}
}

func (j *JWKSVerifier) Start(ctx context.Context, rt minerva.Runtime) error {
	var problems []error
	if !strings.HasPrefix(j.opts.Path, "/") {
		problems = append(problems, errors.New("JWKSOptions.Path must be the path where the app serves its JWKS, like /api/auth/jwks"))
	}
	if j.opts.IssuerEnv == "" {
		problems = append(problems, errors.New("JWKSOptions.IssuerEnv must name the env var with the public URL that issues the tokens, like AUTH_URL"))
	}
	if err := errors.Join(problems...); err != nil {
		return err
	}
	e := env.New(rt.Getenv)
	origin := e.Origin(j.opts.IssuerEnv)
	if err := e.Err(); err != nil {
		return err
	}
	keys, err := RemoteKeys(ctx, rt.App.URL(j.opts.Path), rt.App.Client(jwksTimeout))
	if err != nil {
		return err
	}
	verifier, err := NewVerifier(keys.Keyfunc, VerifierOptions{Issuer: origin, Audience: origin, Algorithms: j.opts.Algorithms})
	if err != nil {
		return err
	}
	j.verifier = verifier
	return nil
}

func (j *JWKSVerifier) Authenticate(r *http.Request) (minerva.Identity, error) {
	if j.verifier == nil {
		return minerva.Identity{}, ErrNotStarted
	}
	return j.verifier.Authenticate(r)
}

func (j *JWKSVerifier) Challenge() string {
	return challenge
}

func (j *JWKSVerifier) String() string {
	return "jwt " + j.opts.Path
}

func RemoteKeys(ctx context.Context, jwksURL string, client *http.Client) (keyfunc.Keyfunc, error) {
	return keyfunc.NewDefaultOverrideCtx(ctx, []string{jwksURL}, keyfunc.Override{
		Client:            client,
		HTTPTimeout:       5 * time.Second,
		RefreshInterval:   15 * time.Minute,
		RefreshUnknownKID: rate.NewLimiter(rate.Every(10*time.Second), 1),
	})
}

func bearerToken(header string) (string, bool) {
	scheme, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}
