// Package oidc is an OpenID Connect relying party for a confidential web
// client: discovery, the authorization code flow with PKCE (S256), state
// and nonce, ID token verification against the provider's JWKS, the
// userinfo endpoint and RP-initiated logout. Standard library only, and
// nothing in it is specific to one provider.
//
// The caller keeps the per-login values (state, nonce, PKCE verifier)
// server-side, bound to the browser that started the login, and hands them
// back to Exchange; this package checks them.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Config is a relying party.
type Config struct {
	// Issuer is the provider's issuer URL; discovery reads
	// Issuer + "/.well-known/openid-configuration", and the document must
	// name the same issuer.
	Issuer       string
	ClientID     string
	ClientSecret string
	// RedirectURL is the callback registered with the provider.
	RedirectURL string
	// Scopes besides "openid", which is always sent.
	Scopes []string
	// HTTPClient talks to the provider. Default: a client with a 15 second
	// timeout.
	HTTPClient *http.Client
	// Now is the clock. Default time.Now.
	Now func() time.Time
	// Leeway is the clock skew allowed on exp, iat and nbf. Default one
	// minute.
	Leeway time.Duration
}

// Metadata are the fields of the discovery document this package uses.
type Metadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	UserinfoEndpoint      string   `json:"userinfo_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	EndSessionEndpoint    string   `json:"end_session_endpoint"`
	CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

// Provider is a discovered provider. It is safe for concurrent use.
type Provider struct {
	cfg  Config
	meta Metadata

	mu        sync.Mutex
	keys      []key
	keysFetch time.Time
}

// maxDoc bounds every document read from the provider.
const maxDoc = 1 << 20

// Discover reads the provider's discovery document and its keys.
func Discover(ctx context.Context, cfg Config) (*Provider, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("oidc: issuer, client id and redirect URL are required")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Leeway == 0 {
		cfg.Leeway = time.Minute
	}
	issuer := strings.TrimSuffix(cfg.Issuer, "/")
	var meta Metadata
	if err := getJSON(ctx, cfg.HTTPClient, issuer+"/.well-known/openid-configuration", "", &meta); err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	// OpenID Connect Discovery 1.0, section 4.3: the issuer in the document
	// must be the one that was asked for.
	if meta.Issuer != cfg.Issuer && meta.Issuer != issuer {
		return nil, fmt.Errorf("oidc discovery: the document names issuer %q, not %q", meta.Issuer, cfg.Issuer)
	}
	cfg.Issuer = meta.Issuer
	for name, u := range map[string]string{"authorization_endpoint": meta.AuthorizationEndpoint, "token_endpoint": meta.TokenEndpoint, "jwks_uri": meta.JWKSURI} {
		if !httpURL(u) {
			return nil, fmt.Errorf("oidc discovery: %s is missing or not an http(s) URL", name)
		}
	}
	if len(meta.CodeChallengeMethods) > 0 && !slices.Contains(meta.CodeChallengeMethods, "S256") {
		return nil, errors.New("oidc discovery: the provider does not offer PKCE with S256")
	}
	p := &Provider{cfg: cfg, meta: meta}
	if err := p.refreshKeys(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

func httpURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// Metadata is the discovery document.
func (p *Provider) Metadata() Metadata { return p.meta }

// Login are the values of one login attempt, kept by the caller until the
// callback.
type Login struct {
	State    string
	Nonce    string
	Verifier string
}

// NewLogin makes fresh random values for a login.
func NewLogin() Login {
	return Login{State: Random(32), Nonce: Random(32), Verifier: Random(48)}
}

// Random is n random bytes, base64url without padding.
func Random(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// AuthURL is where the browser is sent to log in.
func (p *Provider) AuthURL(l Login) string {
	sum := sha256.Sum256([]byte(l.Verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {p.cfg.ClientID},
		"redirect_uri":          {p.cfg.RedirectURL},
		"scope":                 {strings.Join(append([]string{"openid"}, p.scopes()...), " ")},
		"state":                 {l.State},
		"nonce":                 {l.Nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(p.meta.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return p.meta.AuthorizationEndpoint + sep + q.Encode()
}

func (p *Provider) scopes() []string {
	var out []string
	for _, s := range p.cfg.Scopes {
		if s != "openid" && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Claims are the verified claims of an ID token (and of userinfo, when it
// was asked).
type Claims map[string]any

// Subject is the "sub" claim.
func (c Claims) Subject() string { s, _ := c["sub"].(string); return s }

// String is a string claim, or "".
func (c Claims) String(name string) string { s, _ := c[name].(string); return s }

// Strings is a claim that is a list of strings or one string.
func (c Claims) Strings(name string) []string {
	switch v := c[name].(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// Result is a finished login.
type Result struct {
	Claims      Claims
	IDToken     string
	AccessToken string
}

// Errors of the callback. A caller shows the user a generic message and
// logs the detail.
var (
	ErrState    = errors.New("oidc: state does not match")
	ErrProvider = errors.New("oidc: the provider returned an error")
)

// Exchange finishes a login: it checks the callback's state against the
// login's, redeems the code with the PKCE verifier and verifies the ID
// token, its nonce among it.
func (p *Provider) Exchange(ctx context.Context, l Login, callback url.Values) (Result, error) {
	got := callback.Get("state")
	if l.State == "" || subtle.ConstantTimeCompare([]byte(got), []byte(l.State)) != 1 {
		return Result{}, ErrState
	}
	if e := callback.Get("error"); e != "" {
		return Result{}, fmt.Errorf("%w: %s", ErrProvider, truncate(e, 64))
	}
	// RFC 9207: a provider that names itself in the response must be ours.
	if iss := callback.Get("iss"); iss != "" && iss != p.cfg.Issuer {
		return Result{}, errors.New("oidc: the response comes from another issuer")
	}
	code := callback.Get("code")
	if code == "" {
		return Result{}, errors.New("oidc: no code in the callback")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {p.cfg.RedirectURL},
		"code_verifier": {l.Verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.meta.TokenEndpoint, nil)
	if err != nil {
		return Result{}, err
	}
	if p.secretPost() {
		form.Set("client_id", p.cfg.ClientID)
		form.Set("client_secret", p.cfg.ClientSecret)
	} else if p.cfg.ClientSecret != "" {
		// RFC 6749 section 2.3.1: both parts form-encoded first.
		req.SetBasicAuth(url.QueryEscape(p.cfg.ClientID), url.QueryEscape(p.cfg.ClientSecret))
	} else {
		form.Set("client_id", p.cfg.ClientID)
	}
	req.Body = io.NopCloser(strings.NewReader(form.Encode()))
	req.ContentLength = int64(len(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var tok struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Error       string `json:"error"`
	}
	if err := doJSON(p.cfg.HTTPClient, req, &tok); err != nil {
		return Result{}, fmt.Errorf("oidc token: %w", err)
	}
	if tok.IDToken == "" {
		return Result{}, errors.New("oidc token: no id_token in the response")
	}
	claims, err := p.VerifyIDToken(ctx, tok.IDToken, l.Nonce)
	if err != nil {
		return Result{}, err
	}
	return Result{Claims: claims, IDToken: tok.IDToken, AccessToken: tok.AccessToken}, nil
}

// secretPost reports whether the client authenticates in the form body:
// only when the provider names client_secret_post and not basic.
func (p *Provider) secretPost() bool {
	m := p.meta.TokenAuthMethods
	return p.cfg.ClientSecret != "" && len(m) > 0 && !slices.Contains(m, "client_secret_basic") && slices.Contains(m, "client_secret_post")
}

// VerifyIDToken checks an ID token's signature, issuer, audience,
// authorized party, times and nonce (OpenID Connect Core 1.0, 3.1.3.7).
func (p *Provider) VerifyIDToken(ctx context.Context, raw, nonce string) (Claims, error) {
	payload, err := verifyJWS(raw, p.currentKeys())
	if errors.Is(err, errNoKey) {
		// The provider may have rotated its keys.
		if p.mayRefresh() {
			if rerr := p.refreshKeys(ctx); rerr != nil {
				return nil, rerr
			}
			payload, err = verifyJWS(raw, p.currentKeys())
		}
	}
	if err != nil {
		return nil, fmt.Errorf("oidc id token: %w", err)
	}
	var claims Claims
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.UseNumber()
	if err := dec.Decode(&claims); err != nil {
		return nil, fmt.Errorf("oidc id token: %w", err)
	}
	if claims.String("iss") != p.cfg.Issuer {
		return nil, errors.New("oidc id token: wrong issuer")
	}
	aud := claims.Strings("aud")
	if !slices.Contains(aud, p.cfg.ClientID) {
		return nil, errors.New("oidc id token: not issued for this client")
	}
	if azp := claims.String("azp"); (len(aud) > 1 || azp != "") && azp != p.cfg.ClientID {
		return nil, errors.New("oidc id token: wrong authorized party")
	}
	now := p.cfg.Now()
	exp, ok := numClaim(claims, "exp")
	if !ok || !now.Before(exp.Add(p.cfg.Leeway)) {
		return nil, errors.New("oidc id token: expired")
	}
	if iat, ok := numClaim(claims, "iat"); !ok || iat.After(now.Add(p.cfg.Leeway)) {
		return nil, errors.New("oidc id token: issued in the future or without iat")
	}
	if nbf, ok := numClaim(claims, "nbf"); ok && nbf.After(now.Add(p.cfg.Leeway)) {
		return nil, errors.New("oidc id token: not valid yet")
	}
	if nonce == "" || subtle.ConstantTimeCompare([]byte(claims.String("nonce")), []byte(nonce)) != 1 {
		return nil, errors.New("oidc id token: nonce does not match")
	}
	if claims.Subject() == "" {
		return nil, errors.New("oidc id token: no subject")
	}
	return claims, nil
}

func numClaim(c Claims, name string) (time.Time, bool) {
	n, ok := c[name].(json.Number)
	if !ok {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

// Userinfo reads the userinfo endpoint with an access token. Its subject
// must be the ID token's (OpenID Connect Core 1.0, 5.3.2).
func (p *Provider) Userinfo(ctx context.Context, accessToken, subject string) (Claims, error) {
	if p.meta.UserinfoEndpoint == "" {
		return nil, errors.New("oidc: the provider has no userinfo endpoint")
	}
	var c Claims
	if err := getJSON(ctx, p.cfg.HTTPClient, p.meta.UserinfoEndpoint, accessToken, &c); err != nil {
		return nil, fmt.Errorf("oidc userinfo: %w", err)
	}
	if c.Subject() != subject {
		return nil, errors.New("oidc userinfo: subject differs from the ID token's")
	}
	return c, nil
}

// LogoutURL is where to send the browser to end the provider's session
// (RP-initiated logout), or "" when the provider offers none.
func (p *Provider) LogoutURL(idToken, postLogout string) string {
	if p.meta.EndSessionEndpoint == "" {
		return ""
	}
	q := url.Values{"client_id": {p.cfg.ClientID}}
	if idToken != "" {
		q.Set("id_token_hint", idToken)
	}
	if postLogout != "" {
		q.Set("post_logout_redirect_uri", postLogout)
	}
	sep := "?"
	if strings.Contains(p.meta.EndSessionEndpoint, "?") {
		sep = "&"
	}
	return p.meta.EndSessionEndpoint + sep + q.Encode()
}

func (p *Provider) currentKeys() []key {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.keys
}

// mayRefresh limits fetching the JWKS again to once a minute, so tokens
// with made-up key ids cannot make the provider be asked at every request.
func (p *Provider) mayRefresh() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg.Now().Sub(p.keysFetch) >= time.Minute
}

func (p *Provider) refreshKeys(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.meta.JWKSURI, nil)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.keysFetch = p.cfg.Now()
	p.mu.Unlock()
	data, err := do(p.cfg.HTTPClient, req)
	if err != nil {
		return fmt.Errorf("oidc jwks: %w", err)
	}
	keys, err := parseJWKS(data)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.keys = keys
	p.mu.Unlock()
	return nil
}

func getJSON(ctx context.Context, c *http.Client, u, bearer string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return doJSON(c, req, into)
}

func doJSON(c *http.Client, req *http.Request, into any) error {
	data, err := do(c, req)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("%s: not JSON", req.URL.Host)
	}
	return nil
}

func do(c *http.Client, req *http.Request) ([]byte, error) {
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDoc+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDoc {
		return nil, fmt.Errorf("%s: response too large", req.URL.Host)
	}
	if resp.StatusCode != http.StatusOK {
		detail := ""
		if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == "application/json" {
			var e struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(data, &e) == nil && e.Error != "" {
				detail = ": " + truncate(e.Error, 64)
			}
		}
		return nil, fmt.Errorf("%s answered %d%s", req.URL.Host, resp.StatusCode, detail)
	}
	return data, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
