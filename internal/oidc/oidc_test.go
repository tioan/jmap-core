package oidc_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tioan/jmap-core/internal/oidc"
	"github.com/tioan/jmap-core/internal/oidc/oidctest"
)

const redirect = "https://feeds.example.org/auth/callback"

func discover(t *testing.T, fp *oidctest.Provider) *oidc.Provider {
	t.Helper()
	p, err := oidc.Discover(context.Background(), oidc.Config{
		Issuer: fp.URL, ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret,
		RedirectURL: redirect, Scopes: []string{"email", "groups"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// authorize follows the auth URL to the provider and returns the callback's
// query, as the browser would bring it back.
func authorize(t *testing.T, authURL string) url.Values {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize: %d %v", resp.StatusCode, err)
	}
	if !strings.HasPrefix(loc.String(), redirect) {
		t.Fatalf("redirected to %s", loc)
	}
	return loc.Query()
}

func TestLogin(t *testing.T) {
	fp := oidctest.New(t)
	p := discover(t, fp)
	l := oidc.NewLogin()
	au, _ := url.Parse(p.AuthURL(l))
	if au.Query().Get("code_challenge_method") != "S256" || au.Query().Get("code_challenge") == "" || au.Query().Get("scope") != "openid email groups" {
		t.Fatalf("auth URL %s", au)
	}
	if strings.Contains(au.String(), l.Verifier) {
		t.Fatal("the verifier must not leave the server")
	}
	res, err := p.Exchange(context.Background(), l, authorize(t, au.String()))
	if err != nil {
		t.Fatal(err)
	}
	if res.Claims.Subject() != "user-1" || res.Claims.String("email") != "a@example.org" || len(res.Claims.Strings("groups")) != 1 {
		t.Errorf("claims %v", res.Claims)
	}
	info, err := p.Userinfo(context.Background(), res.AccessToken, "user-1")
	if err != nil || info.String("email") != "a@example.org" {
		t.Errorf("userinfo %v %v", info, err)
	}
	if _, err := p.Userinfo(context.Background(), res.AccessToken, "someone-else"); err == nil {
		t.Error("a userinfo answer for another subject was taken")
	}
	lo := p.LogoutURL(res.IDToken, "https://feeds.example.org/")
	if !strings.HasPrefix(lo, fp.URL+"/logout?") || !strings.Contains(lo, "id_token_hint=") {
		t.Errorf("logout URL %s", lo)
	}
}

func TestSecretPost(t *testing.T) {
	fp := oidctest.New(t)
	fp.SecretPostOnly = true
	p := discover(t, fp)
	l := oidc.NewLogin()
	if _, err := p.Exchange(context.Background(), l, authorize(t, p.AuthURL(l))); err != nil {
		t.Fatal(err)
	}
}

func TestNoEndSession(t *testing.T) {
	fp := oidctest.New(t)
	fp.NoEndSession = true
	if u := discover(t, fp).LogoutURL("x", "y"); u != "" {
		t.Errorf("logout URL %q", u)
	}
}

func TestRefused(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*oidctest.Provider)
		// change alters the login or the callback after authorize.
		change func(*oidc.Login, url.Values)
		// reuse redeems the code once before the checked try.
		reuse bool
		want  string
	}{
		{name: "state mismatch", change: func(_ *oidc.Login, q url.Values) { q.Set("state", "other") }, want: "state"},
		{name: "state missing", change: func(_ *oidc.Login, q url.Values) { q.Del("state") }, want: "state"},
		{name: "empty login state", change: func(l *oidc.Login, q url.Values) { l.State = ""; q.Set("state", "") }, want: "state"},
		{name: "PKCE verifier mismatch", change: func(l *oidc.Login, _ url.Values) { l.Verifier = oidc.Random(48) }, want: "invalid_grant"},
		{name: "nonce mismatch", change: func(l *oidc.Login, _ url.Values) { l.Nonce = "other" }, want: "nonce"},
		{name: "code reused", reuse: true, want: "invalid_grant"},
		{name: "provider error", change: func(_ *oidc.Login, q url.Values) { q.Set("error", "access_denied") }, want: "provider"},
		{name: "other issuer in response", change: func(_ *oidc.Login, q url.Values) { q.Set("iss", "https://evil.example") }, want: "another issuer"},
		{name: "wrong audience", setup: func(fp *oidctest.Provider) { fp.Tamper = func(c map[string]any) { c["aud"] = "other-client" } }, want: "not issued for this client"},
		{name: "extra audience without azp", setup: func(fp *oidctest.Provider) {
			fp.Tamper = func(c map[string]any) { c["aud"] = []string{oidctest.ClientID, "other"} }
		}, want: "authorized party"},
		{name: "wrong issuer claim", setup: func(fp *oidctest.Provider) { fp.Tamper = func(c map[string]any) { c["iss"] = "https://evil.example" } }, want: "issuer"},
		{name: "expired", setup: func(fp *oidctest.Provider) { fp.Now = func() time.Time { return time.Now().Add(-time.Hour) } }, want: "expired"},
		{name: "issued in the future", setup: func(fp *oidctest.Provider) {
			fp.Tamper = func(c map[string]any) {
				c["iat"] = time.Now().Add(time.Hour).Unix()
				c["exp"] = time.Now().Add(2 * time.Hour).Unix()
			}
		}, want: "future"},
		{name: "no subject", setup: func(fp *oidctest.Provider) { fp.Tamper = func(c map[string]any) { delete(c, "sub") } }, want: "subject"},
		{name: "foreign signing key", setup: func(fp *oidctest.Provider) { fp.SignWith = oidctest.NewKey(t) }, want: "signature"},
		{name: "alg none", setup: func(fp *oidctest.Provider) { fp.Alg = "none" }, want: "no key"},
		{name: "alg HS256", setup: func(fp *oidctest.Provider) { fp.Alg = "HS256" }, want: "no key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fp := oidctest.New(t)
			if c.setup != nil {
				c.setup(fp)
			}
			p := discover(t, fp)
			l := oidc.NewLogin()
			q := authorize(t, p.AuthURL(l))
			if c.reuse {
				if _, err := p.Exchange(context.Background(), l, q); err != nil {
					t.Fatal(err)
				}
			}
			if c.change != nil {
				c.change(&l, q)
			}
			_, err := p.Exchange(context.Background(), l, q)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want an error with %q", err, c.want)
			}
		})
	}
}

func TestKeyRotationRefetchesTheJWKSAtMostOncePerMinute(t *testing.T) {
	fp := oidctest.New(t)
	now := time.Now()
	clock := func() time.Time { return now }
	p, err := oidc.Discover(context.Background(), oidc.Config{Issuer: fp.URL, ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret, RedirectURL: redirect, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	fp.Rotate(t)
	// Within the minute of the first fetch, the new key is not fetched.
	if _, err := p.VerifyIDToken(context.Background(), fp.IDToken("n"), "n"); err == nil {
		t.Fatal("verified with a key it should not have yet")
	}
	if fp.JWKSRequests != 1 {
		t.Fatalf("%d JWKS requests", fp.JWKSRequests)
	}
	now = now.Add(2 * time.Minute)
	fp.Now = clock
	if _, err := p.VerifyIDToken(context.Background(), fp.IDToken("n"), "n"); err != nil {
		t.Fatal(err)
	}
	if fp.JWKSRequests != 2 {
		t.Fatalf("%d JWKS requests", fp.JWKSRequests)
	}
}

func TestDiscoveryRefusesAnotherIssuer(t *testing.T) {
	fp := oidctest.New(t)
	_, err := oidc.Discover(context.Background(), oidc.Config{Issuer: fp.URL + "/realm", ClientID: "c", RedirectURL: redirect})
	if err == nil {
		t.Fatal("discovery of a missing document passed")
	}
	srv := fp.URL
	_, err = oidc.Discover(context.Background(), oidc.Config{Issuer: strings.Replace(srv, "127.0.0.1", "localhost", 1), ClientID: "c", RedirectURL: redirect})
	if err == nil || !strings.Contains(err.Error(), "names issuer") {
		t.Fatalf("got %v", err)
	}
}
