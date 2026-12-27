package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/bjornnorgaard/golden-path-go/internal/id"
)

// fakeIssuer is an OIDC provider that enforces PKCE the way Google does.
type fakeIssuer struct {
	*httptest.Server
	challenge string // from the authorization request
	nonce     string // put into the ID token
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"issuer": f.URL, "authorization_endpoint": f.URL + "/auth", "token_endpoint": f.URL + "/token",
			"jwks_uri": f.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		claims, _ := json.Marshal(map[string]any{"iss": f.URL, "aud": "client", "sub": "123", "nonce": f.nonce,
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "email": "you@example.com", "email_verified": true})
		signed, err := signer.Sign(claims)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		raw, _ := signed.CompactSerialize()
		reply(w, map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": raw})
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

type fakeProvisioner struct{}

func (fakeProvisioner) ProvisionUser(_ context.Context, email string, _, _, _, _ *string) (Principal, error) {
	return Principal{UserID: id.New[id.User](), Email: email}, nil
}

func TestGoogleSignIn(t *testing.T) {
	tests := map[string]struct {
		tamper func(f *fakeIssuer, state *http.Cookie)
		want   string // redirect target after the callback
	}{
		"succeeds": {func(*fakeIssuer, *http.Cookie) {}, "/todos?a=1"},
		"rejects an ID token from another sign-in": {func(f *fakeIssuer, _ *http.Cookie) { f.nonce = "other" }, "/access-denied"},
		"rejects a code without its verifier": {func(_ *fakeIssuer, c *http.Cookie) { //nolint:gosec // edits the cookie the browser would send back; its attributes are not sent
			p := strings.SplitN(c.Value, "|", 4)
			p[2] = "wrong-verifier"
			c.Value = strings.Join(p, "|")
		}, "/access-denied"},
		"rejects a state cookie in the old format": {func(_ *fakeIssuer, c *http.Cookie) { //nolint:gosec // edits the cookie the browser would send back; its attributes are not sent
			c.Value = strings.SplitN(c.Value, "|", 2)[0] + "|/"
		}, "/access-denied"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFakeIssuer(t)
			h := NewLoginHandlers(NewSessions(strings.Repeat("s", 32), time.Hour, false), fakeProvisioner{},
				&GoogleConfig{ClientID: "client", ClientSecret: "secret", BaseURL: "http://app", IssuerURL: f.URL}, slog.New(slog.DiscardHandler))

			rec := httptest.NewRecorder()
			h.login(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/login?returnUrl="+url.QueryEscape("/todos?a=1"), nil))
			start := rec.Result()
			_ = start.Body.Close()
			target, err := start.Location()
			if err != nil {
				t.Fatal(err)
			}
			q := target.Query()
			if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" {
				t.Fatalf("authorization request lacks PKCE or nonce: %s", target)
			}
			f.challenge, f.nonce = q.Get("code_challenge"), q.Get("nonce")
			cookie := start.Cookies()[0]
			tt.tamper(f, cookie)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/callback/google?code=c&state="+url.QueryEscape(q.Get("state")), nil)
			req.AddCookie(cookie)
			rec = httptest.NewRecorder()
			h.callback(rec, req)
			if got := rec.Header().Get("Location"); got != tt.want {
				t.Errorf("redirected to %q, want %q", got, tt.want)
			}
			signedIn := strings.Contains(strings.Join(rec.Header().Values("Set-Cookie"), "\n"), CookieName+"=")
			if signedIn != (tt.want != "/access-denied") {
				t.Errorf("session cookie issued = %v", signedIn)
			}
		})
	}
}
