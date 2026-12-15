package main

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tioan/jmap-core/internal/oidc"
	"github.com/tioan/jmap-core/internal/oidc/oidctest"
)

type harness struct {
	t     *testing.T
	fp    *oidctest.Provider
	cfg   *config
	store *store
	cache *cache
	srv   *server
	h     http.Handler
	// ips gives each browser its own address, so the rate limits of one
	// test do not hit the next browser.
	ips int
}

func newHarness(t *testing.T, mod func(*config)) *harness {
	t.Helper()
	fp := oidctest.New(t)
	cfg := testConfig(t)
	cfg.OIDC.Issuer, cfg.OIDC.ClientID = fp.URL, oidctest.ClientID
	if mod != nil {
		mod(cfg)
	}
	var provider *oidc.Provider
	if cfg.OIDC != nil {
		var err error
		provider, err = oidc.Discover(context.Background(), oidc.Config{Issuer: fp.URL, ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret, RedirectURL: cfg.PublicURL + "/auth/callback", Scopes: cfg.OIDC.Scopes})
		if err != nil {
			t.Fatal(err)
		}
	}
	st, err := openStore(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	c := newCache()
	c.ready = true
	sy := newSyncer(cfg, testAccounts(), st, c, quiet)
	srv, err := newServer(cfg, testAccounts(), st, c, sy, provider, quiet)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, fp: fp, cfg: cfg, store: st, cache: c, srv: srv, h: srv.handler()}
}

// browser keeps cookies the way a browser would for one site.
type browser struct {
	h       *harness
	cookies map[string]string
	ip      string
	header  http.Header
}

func (h *harness) browser() *browser {
	h.ips++
	return &browser{h: h, cookies: map[string]string{}, ip: fmt.Sprintf("192.0.2.%d", h.ips), header: http.Header{}}
}

func (b *browser) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	b.h.t.Helper()
	var req *http.Request
	if form != nil {
		req = httptest.NewRequest(method, "https://feeds.example.org"+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, "https://feeds.example.org"+path, nil)
	}
	req.RemoteAddr = b.ip + ":40000"
	for k, v := range b.header {
		req.Header[k] = v
	}
	for k, v := range b.cookies {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	rec := httptest.NewRecorder()
	b.h.h.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if !c.Secure || !c.HttpOnly || c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
			b.h.t.Errorf("cookie %s without Secure, HttpOnly, Path=/ and SameSite=Lax", c.Name)
		}
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c.Value
		}
	}
	return rec
}

// startLogin goes to /login and through the provider; it returns the
// callback query the provider sends the browser back with.
func (b *browser) startLogin(next string) url.Values {
	t := b.h.t
	t.Helper()
	rec := b.do("GET", "/login?next="+url.QueryEscape(next), nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login: %d", rec.Code)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := mustURL(t, resp.Header.Get("Location"))
	if loc.Host != "feeds.example.org" || loc.Path != "/auth/callback" {
		t.Fatalf("provider sent the browser to %s", loc)
	}
	return loc.Query()
}

func (b *browser) login() *httptest.ResponseRecorder {
	b.h.t.Helper()
	return b.do("GET", "/auth/callback?"+b.startLogin("/").Encode(), nil)
}

var csrfRE = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (b *browser) csrf() string {
	b.h.t.Helper()
	m := csrfRE.FindStringSubmatch(b.do("GET", "/new", nil).Body.String())
	if m == nil {
		b.h.t.Fatal("no csrf token on the page")
	}
	return m[1]
}

func TestLoginAndLogout(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	// A page without a session sends the browser to the login.
	rec := b.do("GET", "/status", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?next=%2Fstatus" {
		t.Fatalf("got %d %s", rec.Code, rec.Header().Get("Location"))
	}
	q := b.startLogin("/status")
	if b.cookies[loginCookie] == "" {
		t.Fatal("no login cookie")
	}
	rec = b.do("GET", "/auth/callback?"+q.Encode(), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/status" {
		t.Fatalf("callback: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	if b.cookies[sessionCookie] == "" || b.cookies[loginCookie] != "" {
		t.Fatalf("cookies after login %v", b.cookies)
	}
	if rec := b.do("GET", "/", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "a@example.org") {
		t.Fatalf("index: %d", rec.Code)
	}
	// Logout needs the CSRF token, then ends the session at the provider.
	if rec := b.do("POST", "/logout", url.Values{}); rec.Code != http.StatusForbidden {
		t.Fatalf("logout without token: %d", rec.Code)
	}
	rec = b.do("POST", "/logout", url.Values{"csrf": {b.csrf()}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), h.fp.URL+"/logout?") || !strings.Contains(rec.Header().Get("Location"), "post_logout_redirect_uri=https%3A%2F%2Ffeeds.example.org%2Flogged-out") {
		t.Fatalf("logout: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec := b.do("GET", "/", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("session still valid after logout: %d", rec.Code)
	}
}

func TestCallbackRefusals(t *testing.T) {
	h := newHarness(t, nil)
	t.Run("state from another login", func(t *testing.T) {
		b := h.browser()
		q := b.startLogin("/")
		q.Set("state", "forged")
		if rec := b.do("GET", "/auth/callback?"+q.Encode(), nil); rec.Code != http.StatusForbidden || b.cookies[sessionCookie] != "" {
			t.Fatalf("got %d", rec.Code)
		}
	})
	t.Run("callback in a browser that did not start the login", func(t *testing.T) {
		q := h.browser().startLogin("/")
		other := h.browser()
		if rec := other.do("GET", "/auth/callback?"+q.Encode(), nil); rec.Code != http.StatusBadRequest || other.cookies[sessionCookie] != "" {
			t.Fatalf("got %d", rec.Code)
		}
	})
	t.Run("callback replayed", func(t *testing.T) {
		b := h.browser()
		q := b.startLogin("/")
		saved := b.cookies[loginCookie]
		b.do("GET", "/auth/callback?"+q.Encode(), nil)
		b.cookies = map[string]string{loginCookie: saved}
		if rec := b.do("GET", "/auth/callback?"+q.Encode(), nil); rec.Code != http.StatusBadRequest || b.cookies[sessionCookie] != "" {
			t.Fatalf("got %d", rec.Code)
		}
	})
	t.Run("login timed out", func(t *testing.T) {
		b := h.browser()
		q := b.startLogin("/")
		h.srv.sessions.now = func() time.Time { return time.Now().Add(loginTimeout + time.Minute) }
		defer func() { h.srv.sessions.now = time.Now }()
		if rec := b.do("GET", "/auth/callback?"+q.Encode(), nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("got %d", rec.Code)
		}
	})
	t.Run("open redirect", func(t *testing.T) {
		for _, next := range []string{"//evil.example/x", "https://evil.example/", "/\\evil.example", "javascript:alert(1)"} {
			b := h.browser()
			rec := b.do("GET", "/auth/callback?"+b.startLogin(next).Encode(), nil)
			if loc := rec.Header().Get("Location"); loc != "/" {
				t.Errorf("next %q went to %q", next, loc)
			}
		}
	})
}

func TestGroups(t *testing.T) {
	h := newHarness(t, func(c *config) { c.OIDC.UserGroups = []string{"feeds"}; c.OIDC.AdminGroups = []string{"admins"} })
	b := h.browser()
	if rec := b.login(); rec.Code != http.StatusSeeOther {
		t.Fatalf("member of the user group refused: %d", rec.Code)
	}
	h.fp.Claims["groups"] = []string{"other"}
	b = h.browser()
	if rec := b.login(); rec.Code != http.StatusForbidden || b.cookies[sessionCookie] != "" {
		t.Fatalf("outsider let in: %d", rec.Code)
	}
	// Groups missing from the ID token are taken from userinfo.
	delete(h.fp.Claims, "groups")
	h.fp.UserinfoClaims = map[string]any{"groups": []string{"feeds"}}
	b = h.browser()
	if rec := b.login(); rec.Code != http.StatusSeeOther {
		t.Fatalf("userinfo groups not used: %d", rec.Code)
	}
	// An admin without a mail account sees the status of all accounts.
	h.fp.Claims["sub"] = "admin-9"
	h.fp.Claims["groups"] = []string{"admins"}
	b = h.browser()
	if rec := b.login(); rec.Code != http.StatusSeeOther {
		t.Fatalf("admin: %d", rec.Code)
	}
	if rec := b.do("GET", "/", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/status" {
		t.Fatalf("admin index: %d", rec.Code)
	}
	body := b.do("GET", "/status", nil).Body.String()
	if !strings.Contains(body, "a@example.org") || !strings.Contains(body, "b@example.org") {
		t.Error("admin does not see all accounts")
	}
}

func TestLoginWithoutAccount(t *testing.T) {
	h := newHarness(t, nil)
	h.fp.Claims["sub"] = "stranger-7"
	b := h.browser()
	rec := b.login()
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "stranger-7") || b.cookies[sessionCookie] != "" {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestSessionTimeouts(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.login()
	base := time.Now()
	h.srv.sessions.now = func() time.Time { return base.Add(time.Hour) }
	if rec := b.do("GET", "/", nil); rec.Code != 200 {
		t.Fatalf("active session refused: %d", rec.Code)
	}
	h.srv.sessions.now = func() time.Time { return base.Add(time.Hour + time.Duration(h.cfg.SessionIdle) + time.Minute) }
	if rec := b.do("GET", "/", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("idle session still valid: %d", rec.Code)
	}
	// The absolute limit holds even for a session in constant use.
	h.srv.sessions.now = time.Now
	b = h.browser()
	b.login()
	for d := time.Duration(0); d < time.Duration(h.cfg.SessionMax); d += time.Duration(h.cfg.SessionIdle) / 2 {
		at := time.Now().Add(d)
		h.srv.sessions.now = func() time.Time { return at }
		b.do("GET", "/", nil)
	}
	at := time.Now().Add(time.Duration(h.cfg.SessionMax) + time.Minute)
	h.srv.sessions.now = func() time.Time { return at }
	if rec := b.do("GET", "/", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("session past its absolute limit still valid: %d", rec.Code)
	}
}

func TestFullLoginTableDropsTheOldestLogin(t *testing.T) {
	s := newSessions(time.Hour, 24*time.Hour)
	now := time.Now()
	s.now = func() time.Time { return now }
	first := s.startLogin(pendingLogin{Next: "/first"})
	for i := 1; i < maxPending; i++ {
		now = now.Add(time.Millisecond)
		s.startLogin(pendingLogin{})
	}
	now = now.Add(time.Millisecond)
	id := s.startLogin(pendingLogin{Next: "/new"})
	if id == "" {
		t.Fatal("a new login was refused")
	}
	if len(s.pending) != maxPending {
		t.Fatalf("%d pending logins", len(s.pending))
	}
	if s.takeLogin(first) != nil {
		t.Error("the oldest login was kept")
	}
	if l := s.takeLogin(id); l == nil || l.Next != "/new" {
		t.Errorf("new login %+v", l)
	}
}

func newsletterForm(csrf string) url.Values {
	return url.Values{"csrf": {csrf}, "title": {"Shop"}, "kind": {"from"}, "value": {"News@Shop.example.com"}, "action": {"keep"}}
}

func TestCSRF(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.login()
	token := b.csrf()
	if rec := b.do("POST", "/new", newsletterForm("")); rec.Code != http.StatusForbidden {
		t.Errorf("no token: %d", rec.Code)
	}
	if rec := b.do("POST", "/new", newsletterForm("x"+token)); rec.Code != http.StatusForbidden {
		t.Errorf("wrong token: %d", rec.Code)
	}
	// Another session's token is no good either.
	other := h.browser()
	other.login()
	if rec := other.do("POST", "/new", newsletterForm(token)); rec.Code != http.StatusForbidden {
		t.Errorf("foreign token: %d", rec.Code)
	}
	b.header.Set("Origin", "https://evil.example")
	if rec := b.do("POST", "/new", newsletterForm(token)); rec.Code != http.StatusForbidden {
		t.Errorf("cross origin: %d", rec.Code)
	}
	b.header = http.Header{"Sec-Fetch-Site": {"cross-site"}}
	if rec := b.do("POST", "/new", newsletterForm(token)); rec.Code != http.StatusForbidden {
		t.Errorf("cross site: %d", rec.Code)
	}
	b.header = http.Header{"Origin": {"https://feeds.example.org"}}
	if rec := b.do("POST", "/new", newsletterForm(token)); rec.Code != http.StatusSeeOther {
		t.Errorf("good request: %d", rec.Code)
	}
	if list := h.store.list("a@example.org"); len(list) != 1 || list[0].Match.Value != "news@shop.example.com" {
		t.Errorf("stored %+v", list)
	}
	// Large bodies are refused.
	big := newsletterForm(token)
	big.Set("title", strings.Repeat("x", maxForm))
	if rec := b.do("POST", "/new", big); rec.Code != http.StatusBadRequest {
		t.Errorf("large form: %d", rec.Code)
	}
}

func TestUsersSeeOnlyTheirNewsletters(t *testing.T) {
	h := newHarness(t, nil)
	a := h.browser()
	a.login()
	a.do("POST", "/new", newsletterForm(a.csrf()))
	n := h.store.list("a@example.org")[0]

	h.fp.Claims["sub"], h.fp.Claims["email"] = "user-2", "b@example.org"
	b := h.browser()
	b.login()
	token := b.csrf()
	if body := b.do("GET", "/", nil).Body.String(); strings.Contains(body, n.ID) {
		t.Error("B sees A's newsletter")
	}
	for _, path := range []string{"/n/" + n.ID, "/n/" + n.ID + "/preview", "/n/" + n.ID + "/entry/0"} {
		if rec := b.do("GET", path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s by B: %d", path, rec.Code)
		}
	}
	for _, path := range []string{"/n/" + n.ID, "/n/" + n.ID + "/delete", "/n/" + n.ID + "/rotate"} {
		if rec := b.do("POST", path, newsletterForm(token)); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s by B: %d", path, rec.Code)
		}
	}
	if opml := b.do("GET", "/opml", nil).Body.String(); strings.Contains(opml, n.Token) {
		t.Error("B's OPML has A's feed")
	}
	if got, _ := h.store.get("a@example.org", n.ID); got.Token != n.Token {
		t.Error("A's newsletter changed")
	}
	if body := b.do("GET", "/status", nil).Body.String(); strings.Contains(body, "a@example.org") {
		t.Error("B sees A's account on the status page")
	}
}

func TestFeed(t *testing.T) {
	h := newHarness(t, nil)
	n, _ := h.store.add("a@example.org", Newsletter{Title: "Shop & Co", Match: Match{"from", "x@example.com"}, Action: Action{Kind: "keep"}}, time.Now())
	h.cache.accounts["a@example.org"] = &accountStatus{Feeds: map[string]*feedState{n.ID: {Count: 1, Entries: []Entry{{
		EmailID: "m1", MessageID: "id1@example.com", Subject: "Hello <you>", FromName: "Shop", FromEmail: "x@example.com",
		Received: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), HTML: "<p>Hi &amp; bye</p>",
	}}}}}
	b := h.browser()
	path := "/atom/" + n.ID + "/" + n.Token
	rec := b.do("GET", path, nil)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/atom+xml; charset=utf-8" {
		t.Fatalf("feed: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	var doc atomFeed
	if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Title != "Shop & Co" || len(doc.Entries) != 1 || doc.Entries[0].Title != "Hello <you>" || doc.Entries[0].Content.Body != "<p>Hi &amp; bye</p>" || doc.Entries[0].Content.Type != "html" {
		t.Errorf("feed %+v", doc)
	}
	if doc.Link[0].Href != "https://feeds.example.org"+path || doc.Updated != "2026-12-01T08:00:00Z" {
		t.Errorf("feed link %s updated %s", doc.Link[0].Href, doc.Updated)
	}
	// Conditional requests.
	b.header.Set("If-None-Match", rec.Header().Get("ETag"))
	if rec := b.do("GET", path, nil); rec.Code != http.StatusNotModified {
		t.Errorf("If-None-Match: %d", rec.Code)
	}
	b.header = http.Header{}
	// A wrong token and an unknown id get the same answer.
	for _, p := range []string{"/atom/" + n.ID + "/" + wrongToken(n.Token), "/atom/" + n.ID + "/", "/atom/unknown/" + n.Token} {
		if rec := b.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	// Rotating the token ends the old URL.
	_ = h.store.rotate("a@example.org", n.ID)
	if rec := b.do("GET", path, nil); rec.Code != http.StatusNotFound {
		t.Errorf("old token after rotation: %d", rec.Code)
	}
	// Before the first sync the feed is not served empty.
	n2, _ := h.store.get("a@example.org", n.ID)
	h.cache.ready = false
	if rec := b.do("GET", "/atom/"+n2.ID+"/"+n2.Token, nil); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("before the first sync: %d", rec.Code)
	}
}

func TestFeedRateLimit(t *testing.T) {
	h := newHarness(t, func(c *config) { c.TrustedProxies = []string{"10.0.0.1"} })
	b := h.browser()
	limited := 0
	for i := 0; i < 100; i++ {
		if b.do("GET", "/atom/x/y", nil).Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("no request was limited")
	}
	// A client behind a trusted proxy has its own bucket.
	p := h.browser()
	p.ip = "10.0.0.1"
	p.header.Set("X-Forwarded-For", "198.51.100.7")
	if rec := p.do("GET", "/atom/x/y", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("forwarded client: %d", rec.Code)
	}
	// An untrusted peer's X-Forwarded-For is ignored: it cannot escape its
	// bucket.
	b.header.Set("X-Forwarded-For", "203.0.113.99")
	if rec := b.do("GET", "/atom/x/y", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Forwarded-For: %d", rec.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.login()
	rec := b.do("GET", "/", nil)
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self' " + h.fp.URL} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-inline") {
		t.Error("CSP allows inline code")
	}
	for k, v := range map[string]string{"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY", "Cache-Control": "no-store", "Strict-Transport-Security": "max-age=31536000"} {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	// Not even a 404 goes without them.
	if rec := b.do("GET", "/nope", nil); rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Code != 404 {
		t.Error("404 without headers")
	}
	// The public listener has no metrics.
	if rec := b.do("GET", "/metrics", nil); rec.Code != 404 {
		t.Errorf("/metrics on the public listener: %d", rec.Code)
	}
}

func TestPreviewFrameIsSandboxed(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.login()
	n, _ := h.store.add("a@example.org", Newsletter{Title: "S", Match: Match{"from", "x@example.com"}, Action: Action{Kind: "keep"}}, time.Now())
	h.cache.accounts["a@example.org"] = &accountStatus{Feeds: map[string]*feedState{n.ID: {Entries: []Entry{{Subject: "s", HTML: "<p>x</p>"}}}}}
	if rec := b.do("GET", "/n/"+n.ID+"/preview", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `sandbox="allow-popups allow-popups-to-escape-sandbox"`) {
		t.Fatalf("preview: %d", rec.Code)
	}
	rec := b.do("GET", "/n/"+n.ID+"/entry/0", nil)
	csp := rec.Header().Get("Content-Security-Policy")
	if rec.Code != 200 || !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "frame-ancestors 'self'") || strings.Contains(csp, "script-src") || rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Errorf("entry: %d %q", rec.Code, csp)
	}
	if !strings.Contains(rec.Body.String(), "<p>x</p>") {
		t.Error("entry body")
	}
	if rec := b.do("GET", "/n/"+n.ID+"/entry/5", nil); rec.Code != 404 {
		t.Errorf("entry out of range: %d", rec.Code)
	}
}

func TestForms(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.login()
	token := b.csrf()
	for _, c := range []struct {
		name string
		form url.Values
		want string
	}{
		{"no title", url.Values{"title": {""}, "kind": {"from"}, "value": {"a@b.c"}, "action": {"keep"}}, "title"},
		{"bad kind", url.Values{"title": {"t"}, "kind": {"regex"}, "value": {"x"}, "action": {"keep"}}, "matched"},
		{"bad sender", url.Values{"title": {"t"}, "kind": {"from"}, "value": {"nobody"}, "action": {"keep"}}, "address"},
		{"move without folder", url.Values{"title": {"t"}, "kind": {"from"}, "value": {"a@b.c"}, "action": {"move"}}, "folder"},
		{"move into the newsletter folder", url.Values{"title": {"t"}, "kind": {"from"}, "value": {"a@b.c"}, "action": {"move"}, "folder": {"Newsletters/Read"}}, "outside"},
		{"folder rule that moves", url.Values{"title": {"t"}, "kind": {"folder"}, "value": {"W"}, "action": {"move"}, "folder": {"Archive"}}, "stays"},
	} {
		c.form.Set("csrf", token)
		rec := b.do("POST", "/new", c.form)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d", c.name, rec.Code)
		}
	}
	if len(h.store.list("a@example.org")) != 0 {
		t.Error("an invalid newsletter was stored")
	}
	// Edit, rotate, delete.
	rec := b.do("POST", "/new", newsletterForm(token))
	id := strings.TrimPrefix(rec.Header().Get("Location"), "/n/")
	before, _ := h.store.get("a@example.org", id)
	if page := b.do("GET", "/n/"+id, nil).Body.String(); !strings.Contains(page, feedURL(h.cfg.PublicURL, before)) {
		t.Error("edit page without the feed URL")
	}
	f := newsletterForm(token)
	f.Set("title", "Shop weekly")
	f.Set("action", "read")
	if rec := b.do("POST", "/n/"+id, f); rec.Code != http.StatusSeeOther {
		t.Fatalf("edit: %d", rec.Code)
	}
	after, _ := h.store.get("a@example.org", id)
	if after.Title != "Shop weekly" || after.Action.Kind != "read" || after.Token != before.Token {
		t.Errorf("after edit %+v", after)
	}
	b.do("POST", "/n/"+id+"/rotate", url.Values{"csrf": {token}})
	if rotated, _ := h.store.get("a@example.org", id); rotated.Token == before.Token || len(rotated.Token) < 43 {
		t.Error("token not rotated")
	}
	b.do("POST", "/n/"+id+"/delete", url.Values{"csrf": {token}})
	if _, ok := h.store.get("a@example.org", id); ok {
		t.Error("not deleted")
	}
	// A prefilled form from an unmatched sender.
	if page := b.do("GET", "/new?kind=from&value=x%40y.example&title=X", nil).Body.String(); !strings.Contains(page, `value="x@y.example"`) {
		t.Error("prefill")
	}
}

func TestOPML(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.login()
	b.do("POST", "/new", newsletterForm(b.csrf()))
	n := h.store.list("a@example.org")[0]
	rec := b.do("GET", "/opml", nil)
	var doc opml
	if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Body) != 1 || doc.Body[0].XMLURL != feedURL(h.cfg.PublicURL, n) || doc.Body[0].Type != "rss" {
		t.Errorf("opml %+v", doc)
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Error("not a download")
	}
}

func TestTrustedHeader(t *testing.T) {
	h := newHarness(t, func(c *config) {
		c.OIDC = nil
		c.Accounts[0].RemoteUser = "alice"
		c.Accounts[1].RemoteUser = "bob"
		c.TrustedHeader = &trustedHeaderConfig{Proxies: []string{"10.0.0.1"}}
		if err := c.validate(); err != nil {
			t.Fatal(err)
		}
	})
	h.srv.accounts[0].RemoteUser, h.srv.accounts[1].RemoteUser = "alice", "bob"
	b := h.browser()
	b.header.Set("Remote-User", "alice")
	// From an address that is not the proxy the header means nothing.
	if rec := b.do("GET", "/", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("header from a client: %d", rec.Code)
	}
	b.ip = "10.0.0.1"
	if rec := b.do("GET", "/", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "alice") {
		t.Fatalf("header from the proxy: %d", rec.Code)
	}
	if rec := b.do("GET", "/login", nil); rec.Code != 404 {
		t.Errorf("login route in header mode: %d", rec.Code)
	}
	// Another user through the same browser gets a new session, not
	// alice's.
	b.header.Set("Remote-User", "bob")
	if rec := b.do("GET", "/", nil); !strings.Contains(rec.Body.String(), "bob") {
		t.Error("session not switched")
	}
	token := b.csrf()
	if rec := b.do("POST", "/new", newsletterForm(token)); rec.Code != http.StatusSeeOther {
		t.Fatalf("post: %d", rec.Code)
	}
	if len(h.store.list("b@example.org")) != 1 || len(h.store.list("a@example.org")) != 0 {
		t.Error("stored for the wrong account")
	}
}

func TestMetrics(t *testing.T) {
	h := newHarness(t, nil)
	h.cache.accounts["a@example.org"] = &accountStatus{LastRun: time.Unix(100, 0), LastSuccess: time.Unix(100, 0), Errors: 2, Feeds: map[string]*feedState{}}
	h.browser().do("GET", "/atom/x/y", nil)
	rec := httptest.NewRecorder()
	h.srv.metricsHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		"jmap_feed_ready 1",
		`jmap_feed_errors_total{account="a@example.org"} 2`,
		`jmap_feed_last_success_timestamp_seconds{account="a@example.org"} 100`,
		`jmap_feed_feed_requests_total{result="not_found"} 1`,
		`jmap_feed_newsletters{account="b@example.org"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %q:\n%s", want, body)
		}
	}
}

// wrongToken is a token that differs from t in its last character.
func wrongToken(t string) string {
	c := byte('A')
	if t[len(t)-1] == c {
		c = 'B'
	}
	return t[:len(t)-1] + string(c)
}
