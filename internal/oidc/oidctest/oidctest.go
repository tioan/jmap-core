// Package oidctest is a fake OpenID Connect provider for tests: discovery,
// JWKS, an authorization endpoint that logs in a configured user at once,
// a token endpoint that checks the client, the redirect URI and the PKCE
// verifier, userinfo and an end-session endpoint. Knobs make it misbehave
// in the ways a relying party must refuse.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// ClientID and ClientSecret are the one client the provider knows.
const (
	ClientID     = "feed-client"
	ClientSecret = "s3cret/with+chars"
)

// Provider is the fake. Change its fields only while no request runs, or
// hold Mu.
type Provider struct {
	URL string

	Mu sync.Mutex
	// Claims of the user who logs in; sub, iss, aud, exp, iat and nonce are
	// added unless set here.
	Claims map[string]any
	// UserinfoClaims are what userinfo returns besides sub (nil: the ID
	// token's claims).
	UserinfoClaims map[string]any
	// Tamper changes the ID token's claims just before signing.
	Tamper func(map[string]any)
	// SignWith signs with another key than the published one.
	SignWith *rsa.PrivateKey
	// Alg is the header's alg (default RS256).
	Alg string
	// NoEndSession leaves end_session_endpoint out of discovery.
	NoEndSession bool
	// SecretPostOnly announces client_secret_post as the only method.
	SecretPostOnly bool
	// Now is the provider's clock.
	Now func() time.Time

	// TokenRequests counts calls to the token endpoint, JWKSRequests to
	// the JWKS.
	TokenRequests, JWKSRequests int

	key   *rsa.PrivateKey
	kid   string
	codes map[string]pending
	srv   *httptest.Server
}

type pending struct {
	redirect, challenge, nonce string
}

// New starts a provider that stops with the test.
func New(t *testing.T) *Provider {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{key: k, kid: "k1", codes: map[string]pending{}, Now: time.Now,
		Claims: map[string]any{"sub": "user-1", "email": "a@example.org", "groups": []string{"feeds"}}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.handle))
	p.URL = p.srv.URL
	t.Cleanup(p.srv.Close)
	return p
}

// NewKey is a fresh RSA key, for SignWith.
func NewKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Rotate replaces the signing key (and its kid) with a new one.
func (p *Provider) Rotate(t *testing.T) {
	k := NewKey(t)
	p.Mu.Lock()
	defer p.Mu.Unlock()
	p.key, p.kid = k, p.kid+"x"
}

func (p *Provider) handle(w http.ResponseWriter, r *http.Request) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		doc := map[string]any{
			"issuer":                                p.URL,
			"authorization_endpoint":                p.URL + "/authorize",
			"token_endpoint":                        p.URL + "/token",
			"userinfo_endpoint":                     p.URL + "/userinfo",
			"jwks_uri":                              p.URL + "/jwks",
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		}
		if p.SecretPostOnly {
			doc["token_endpoint_auth_methods_supported"] = []string{"client_secret_post"}
		}
		if !p.NoEndSession {
			doc["end_session_endpoint"] = p.URL + "/logout"
		}
		writeJSON(w, 200, doc)
	case "/jwks":
		p.JWKSRequests++
		pub := p.key.PublicKey
		writeJSON(w, 200, map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": p.kid, "use": "sig", "alg": "RS256",
			"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	case "/authorize":
		q := r.URL.Query()
		if q.Get("client_id") != ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || !strings.Contains(" "+q.Get("scope")+" ", " openid ") {
			http.Error(w, "bad authorization request", 400)
			return
		}
		code := randomString()
		p.codes[code] = pending{redirect: q.Get("redirect_uri"), challenge: q.Get("code_challenge"), nonce: q.Get("nonce")}
		target := q.Get("redirect_uri") + "?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
		http.Redirect(w, r, target, http.StatusFound)
	case "/token":
		p.TokenRequests++
		_ = r.ParseForm()
		id, secret, ok := r.BasicAuth()
		if ok {
			id, _ = url.QueryUnescape(id)
			secret, _ = url.QueryUnescape(secret)
		} else {
			id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		if id != ClientID || secret != ClientSecret {
			writeJSON(w, 401, map[string]any{"error": "invalid_client"})
			return
		}
		code := r.PostForm.Get("code")
		pd, found := p.codes[code]
		delete(p.codes, code) // a code is good once
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !found || r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("redirect_uri") != pd.redirect || b64(sum[:]) != pd.challenge {
			writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
			return
		}
		writeJSON(w, 200, map[string]any{"id_token": p.idToken(pd.nonce), "access_token": "at-" + p.subject(), "token_type": "Bearer"})
	case "/userinfo":
		if r.Header.Get("Authorization") != "Bearer at-"+p.subject() {
			w.WriteHeader(401)
			return
		}
		c := p.UserinfoClaims
		if c == nil {
			c = p.Claims
		}
		out := map[string]any{"sub": p.subject()}
		for k, v := range c {
			out[k] = v
		}
		writeJSON(w, 200, out)
	case "/logout":
		w.WriteHeader(200)
	default:
		http.NotFound(w, r)
	}
}

func (p *Provider) subject() string { s, _ := p.Claims["sub"].(string); return s }

// IDToken signs an ID token for the configured user with nonce, as the
// token endpoint would.
func (p *Provider) IDToken(nonce string) string {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	return p.idToken(nonce)
}

func (p *Provider) idToken(nonce string) string {
	now := p.Now()
	c := map[string]any{"iss": p.URL, "aud": ClientID, "exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "nonce": nonce}
	for k, v := range p.Claims {
		c[k] = v
	}
	if p.Tamper != nil {
		p.Tamper(c)
	}
	alg := p.Alg
	if alg == "" {
		alg = "RS256"
	}
	hdr, _ := json.Marshal(map[string]any{"alg": alg, "kid": p.kid, "typ": "JWT"})
	body, _ := json.Marshal(c)
	signed := b64(hdr) + "." + b64(body)
	key := p.key
	if p.SignWith != nil {
		key = p.SignWith
	}
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return signed + "." + b64(sig)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func randomString() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return b64(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
