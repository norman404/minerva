package jwtauth_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MicahParks/keyfunc/v3"
	"github.com/golang-jwt/jwt/v5"

	"github.com/norman404/minerva"
	"github.com/norman404/minerva/jwtauth"
	"github.com/norman404/minerva/minervatest"
)

const publicOrigin = "http://localhost:8080"

type signer struct {
	kid     string
	private ed25519.PrivateKey
	public  ed25519.PublicKey
}

func newSigner(t *testing.T, kid string) signer {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer{kid: kid, private: private, public: public}
}

func (s signer) jwks(t *testing.T) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP",
		"crv": "Ed25519",
		"alg": "EdDSA",
		"kid": s.kid,
		"x":   base64.RawURLEncoding.EncodeToString(s.public),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (s signer) sign(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["kid"] = s.kid
	signed, err := token.SignedString(s.private)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func validClaims() jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"sub": "user-1",
		"iss": publicOrigin,
		"aud": publicOrigin,
		"iat": now.Unix(),
		"exp": now.Add(15 * time.Minute).Unix(),
	}
}

func with(claims jwt.MapClaims, key string, value any) jwt.MapClaims {
	claims[key] = value
	return claims
}

func without(claims jwt.MapClaims, key string) jwt.MapClaims {
	delete(claims, key)
	return claims
}

func staticVerifier(t *testing.T, s signer) *jwtauth.Verifier {
	t.Helper()
	keys, err := keyfunc.NewJWKSetJSON(s.jwks(t))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := jwtauth.NewVerifier(keys.Keyfunc, jwtauth.VerifierOptions{Issuer: publicOrigin, Audience: publicOrigin})
	if err != nil {
		t.Fatal(err)
	}
	return verifier
}

func authenticate(auth minerva.Authenticator, authorization string) (minerva.Identity, error) {
	req := httptest.NewRequest(http.MethodPost, "/api/reports/generate", nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	return auth.Authenticate(req)
}

// CASE: A user signed in on the identity provider and calls a protected zone with its JWT
// VALIDATES: The EdDSA signature is verified locally and the subject becomes the identity minerva forwards
func TestVerifier_ShouldReturnTheSubject_WhenTokenIsValid(t *testing.T) {
	// Arrange
	s := newSigner(t, "key-1")
	verifier := staticVerifier(t, s)
	token := s.sign(t, validClaims())

	// Act
	identity, err := authenticate(verifier, "Bearer "+token)

	// Assert
	if err != nil || identity.UserID != "user-1" {
		t.Fatalf("expected user-1, got %q, %v", identity.UserID, err)
	}
}

// CASE: Requests arrive with missing, malformed, expired, foreign or forged tokens
// VALIDATES: Every one of them is rejected without an identity
func TestVerifier_ShouldReject_WhenTokenIsNotTrustworthy(t *testing.T) {
	s := newSigner(t, "key-1")
	impostor := newSigner(t, "key-1")
	hmacWithPublicKey := func() string {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, validClaims())
		token.Header["kid"] = s.kid
		signed, _ := token.SignedString([]byte(s.public))
		return "Bearer " + signed
	}
	unsigned := func() string {
		token := jwt.NewWithClaims(jwt.SigningMethodNone, validClaims())
		signed, _ := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		return "Bearer " + signed
	}
	tests := []struct {
		name          string
		authorization string
	}{
		{name: "should reject when the Authorization header is missing", authorization: ""},
		{name: "should reject when the scheme is Basic", authorization: "Basic dXNlcjpwYXNz"},
		{name: "should reject when the bearer token is empty", authorization: "Bearer "},
		{name: "should reject when the token is not a JWT", authorization: "Bearer not-a-jwt"},
		{name: "should reject when the token expired beyond the leeway", authorization: "Bearer " + s.sign(t, with(validClaims(), "exp", time.Now().Add(-time.Minute).Unix()))},
		{name: "should reject when the token has no exp", authorization: "Bearer " + s.sign(t, without(validClaims(), "exp"))},
		{name: "should reject when the issuer is another site", authorization: "Bearer " + s.sign(t, with(validClaims(), "iss", "https://evil.example"))},
		{name: "should reject when the audience is another site", authorization: "Bearer " + s.sign(t, with(validClaims(), "aud", "https://evil.example"))},
		{name: "should reject when the subject is missing", authorization: "Bearer " + s.sign(t, without(validClaims(), "sub"))},
		{name: "should reject when another key signed it under the same kid", authorization: "Bearer " + impostor.sign(t, validClaims())},
		{name: "should reject when it is HS256 signed with the public key", authorization: hmacWithPublicKey()},
		{name: "should reject when alg is none", authorization: unsigned()},
	}
	verifier := staticVerifier(t, s)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			authorization := tt.authorization

			// Act
			identity, err := authenticate(verifier, authorization)

			// Assert
			if err == nil || identity.UserID != "" {
				t.Fatalf("expected a rejection, got %q, %v", identity.UserID, err)
			}
		})
	}
}

// CASE: The verifier boots while the process serving the JWKS is still starting, then it comes up on the Unix socket
// VALIDATES: Building the key set does not fail at boot and the first token with an unknown kid triggers a refresh
func TestRemoteKeys_ShouldVerifyTokens_WhenTheIssuerStartsAfterTheVerifier(t *testing.T) {
	// Arrange
	dir, err := os.MkdirTemp("", "gw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "js.sock")
	upstream, err := minerva.Unix("js", socket, minerva.UpstreamOptions{MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second, KeepAliveTimeout: time.Minute, ResponseHeaderTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(upstream.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	keys, err := jwtauth.RemoteKeys(ctx, upstream.URL("/api/auth/jwks"), upstream.Client(time.Second))
	if err != nil {
		t.Fatalf("the verifier must boot while the issuer is down, got %v", err)
	}
	s := newSigner(t, "key-1")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	issuer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(s.jwks(t))
	})}
	go func() { _ = issuer.Serve(listener) }()
	t.Cleanup(func() { _ = issuer.Close() })
	verifier, err := jwtauth.NewVerifier(keys.Keyfunc, jwtauth.VerifierOptions{Issuer: publicOrigin, Audience: publicOrigin})
	if err != nil {
		t.Fatal(err)
	}

	// Act
	subject, err := verifier.Subject(s.sign(t, validClaims()))

	// Assert
	if err != nil || subject != "user-1" {
		t.Fatalf("expected user-1 after JWKS refresh, got %q, %v", subject, err)
	}
}

// CASE: The verifier is configured without issuer or audience
// VALIDATES: Construction fails instead of silently accepting tokens from any issuer or for any audience
func TestNewVerifier_ShouldReject_WhenIssuerOrAudienceIsEmpty(t *testing.T) {
	// Arrange
	s := newSigner(t, "key-1")
	keys, err := keyfunc.NewJWKSetJSON(s.jwks(t))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	_, err = jwtauth.NewVerifier(keys.Keyfunc, jwtauth.VerifierOptions{})

	// Assert
	if err == nil || !strings.Contains(err.Error(), "Issuer") || !strings.Contains(err.Error(), "Audience") {
		t.Fatalf("expected an error naming Issuer and Audience, got %v", err)
	}
}

func appServingJWKS(t *testing.T, s signer) http.Handler {
	t.Helper()
	keys := s.jwks(t)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/jwks" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(keys)
	})
}

func whoami() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := minerva.UserID(r)
		_, _ = io.WriteString(w, "worker "+id)
	})
}

// CASE: A signed-in user calls a worker zone through minerva with the JWT the app issued
// VALIDATES: minerva fetches the JWKS from the app over its socket, accepts tokens from the public origin and stops the rest at the entry
func TestJWKS_ShouldAuthenticateAtTheEntry_WhenTheAppServesTheKeys(t *testing.T) {
	s := newSigner(t, "key-1")
	cfg := minerva.Config{Routes: []minerva.Route{{
		Pattern: "/api/reports/",
		To:      minerva.Worker,
		Auth:    jwtauth.JWKS(jwtauth.JWKSOptions{Path: "/api/auth/jwks", IssuerEnv: "BETTER_AUTH_URL"}),
	}}}
	stack := minervatest.Start(t, cfg, minervatest.Options{
		App:    appServingJWKS(t, s),
		Worker: whoami(),
		Env:    map[string]string{"BETTER_AUTH_URL": publicOrigin + "/ignored/path"},
	})
	tests := []struct {
		name          string
		authorization string
		wantStatus    int
		wantBody      string
	}{
		{name: "should forward the user of a token issued by the public origin", authorization: "Bearer " + s.sign(t, validClaims()), wantStatus: http.StatusOK, wantBody: "worker user-1"},
		{name: "should stop a request without token", authorization: "", wantStatus: http.StatusUnauthorized, wantBody: `{"error":"unauthorized"}`},
		{name: "should stop a token issued by another origin", authorization: "Bearer " + s.sign(t, with(validClaims(), "iss", "https://evil.example")), wantStatus: http.StatusUnauthorized, wantBody: `{"error":"unauthorized"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			req, _ := http.NewRequest(http.MethodPost, stack.URL+"/api/reports/generate", nil)
			if tt.authorization != "" {
				req.Header.Set("Authorization", tt.authorization)
			}

			// Act
			resp, err := http.DefaultClient.Do(req)

			// Assert
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tt.wantStatus || string(body) != tt.wantBody {
				t.Fatalf("expected %d %q, got %d %q", tt.wantStatus, tt.wantBody, resp.StatusCode, body)
			}
			if tt.wantStatus == http.StatusUnauthorized && !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
				t.Fatalf("a 401 must challenge with Bearer, got %q", resp.Header.Get("WWW-Authenticate"))
			}
		})
	}
}

// CASE: The JWKS auth is declared without its path, its issuer variable or the value of that variable
// VALIDATES: minerva refuses to boot naming what is missing instead of serving the zone unprotected
func TestJWKS_ShouldRefuseToBoot_WhenItIsMisconfigured(t *testing.T) {
	tests := []struct {
		name    string
		opts    jwtauth.JWKSOptions
		mention []string
	}{
		{name: "should name Path and IssuerEnv when both are empty", opts: jwtauth.JWKSOptions{}, mention: []string{"Path", "IssuerEnv"}},
		{name: "should name the variable when it is not set", opts: jwtauth.JWKSOptions{Path: "/api/auth/jwks", IssuerEnv: "BETTER_AUTH_URL"}, mention: []string{"BETTER_AUTH_URL is required"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			dir, err := os.MkdirTemp("", "mnv")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			values := map[string]string{minerva.EnvAppSocket: filepath.Join(dir, "app.sock"), minerva.EnvListen: "127.0.0.1:0"}
			cfg := minerva.Config{Routes: []minerva.Route{{Pattern: "/api/reports/", To: minerva.App, Auth: jwtauth.JWKS(tt.opts)}}}

			// Act
			err = minerva.RunContext(context.Background(), cfg, minerva.Options{Getenv: func(key string) string { return values[key] }, Stdout: io.Discard})

			// Assert
			for _, fragment := range tt.mention {
				if err == nil || !strings.Contains(err.Error(), fragment) {
					t.Fatalf("expected an error mentioning %q, got %v", fragment, err)
				}
			}
		})
	}
}
