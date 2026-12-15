package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	jmapcore "github.com/tioan/jmap-core"
	"github.com/tioan/jmap-core/internal/oidc"
)

//go:embed web
var webFiles embed.FS

// server is the web interface and the feed endpoint.
type server struct {
	cfg      *config
	accounts []account
	store    *store
	cache    *cache
	syncer   *syncer
	sessions *sessions
	// oidc is nil in trusted-header mode.
	oidc *oidc.Provider
	log  *slog.Logger
	now  func() time.Time

	limits map[string]*limiter
	pages  map[string]*template.Template
	static fs.FS
	csp    string
	stats  *stats
}

// stats are the counters of the web side, for the metrics.
type stats struct {
	mu          sync.Mutex
	logins      map[string]int
	feeds       map[string]int
	rateLimited map[string]int
}

func (s *stats) add(m map[string]int, key string) {
	s.mu.Lock()
	m[key]++
	s.mu.Unlock()
}

// Rate limits per client address, per minute with a burst.
var limitClasses = map[string][2]int{
	"login": {20, 10},
	"feed":  {120, 60},
	"ui":    {600, 120},
}

func newServer(cfg *config, accounts []account, st *store, c *cache, sy *syncer, provider *oidc.Provider, log *slog.Logger) (*server, error) {
	s := &server{
		cfg: cfg, accounts: accounts, store: st, cache: c, syncer: sy, oidc: provider, log: log, now: time.Now,
		sessions: newSessions(time.Duration(cfg.SessionIdle), time.Duration(cfg.SessionMax)),
		limits:   map[string]*limiter{},
		pages:    map[string]*template.Template{},
		stats:    &stats{logins: map[string]int{}, feeds: map[string]int{}, rateLimited: map[string]int{}},
	}
	for name, l := range limitClasses {
		s.limits[name] = newLimiter(l[0], l[1])
	}
	funcs := template.FuncMap{
		"when": func(t time.Time) string {
			if t.IsZero() {
				return "never"
			}
			return t.UTC().Format("2006-01-02 15:04 UTC")
		},
		"matchLabel": func(m Match) string {
			switch m.Kind {
			case "from":
				return "from " + m.Value
			case "domain":
				return "from *@" + m.Value
			case "tag":
				return "to +" + m.Value
			case "folder":
				return "in folder " + m.Value
			}
			return m.Kind
		},
		"actionLabel": func(a Action) string {
			switch a.Kind {
			case "read":
				return "mark read"
			case "move":
				return "move to " + a.Folder
			}
			return "keep"
		},
	}
	for _, page := range []string{"index", "form", "preview", "status", "message"} {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(webFiles, "web/layout.html", "web/"+page+".html")
		if err != nil {
			return nil, err
		}
		s.pages[page] = t
	}
	static, err := fs.Sub(webFiles, "web/static")
	if err != nil {
		return nil, err
	}
	s.static = static
	formAction := "'self'"
	if provider != nil {
		if u, err := url.Parse(provider.Metadata().EndSessionEndpoint); err == nil && u.Host != "" {
			formAction += " " + u.Scheme + "://" + u.Host
		}
	}
	s.csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; frame-src 'self'; form-action " + formAction + "; frame-ancestors 'none'; base-uri 'none'"
	return s, nil
}

// handler is the public listener's handler.
func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	ui := func(h http.HandlerFunc) http.Handler { return s.limited("ui", h) }
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.Handle("GET /static/", s.limited("ui", http.StripPrefix("/static/", http.FileServerFS(s.static)).ServeHTTP))
	mux.Handle("GET /atom/{id}/{token}", s.limited("feed", s.feed))
	mux.Handle("GET /login", s.limited("login", s.login))
	mux.Handle("GET /auth/callback", s.limited("login", s.callback))
	mux.Handle("GET /logged-out", ui(s.loggedOut))
	mux.Handle("POST /logout", ui(s.logout))
	mux.Handle("GET /{$}", ui(s.index))
	mux.Handle("GET /new", ui(s.newForm))
	mux.Handle("POST /new", ui(s.create))
	mux.Handle("GET /n/{id}", ui(s.editForm))
	mux.Handle("POST /n/{id}", ui(s.update))
	mux.Handle("POST /n/{id}/delete", ui(s.remove))
	mux.Handle("POST /n/{id}/rotate", ui(s.rotate))
	mux.Handle("GET /n/{id}/preview", ui(s.preview))
	mux.Handle("GET /n/{id}/entry/{index}", ui(s.entry))
	mux.Handle("GET /opml", ui(s.opml))
	mux.Handle("GET /status", ui(s.status))
	mux.Handle("POST /sync", ui(s.syncNow))
	https := s.cfg.public.Scheme == "https"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w.Header(), https)
		w.Header().Set("Content-Security-Policy", s.csp)
		mux.ServeHTTP(w, r)
	})
}

func (s *server) limited(class string, h http.HandlerFunc) http.Handler {
	l := s.limits[class]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.allow(clientIP(r, s.cfg.proxies)) {
			s.stats.add(s.stats.rateLimited, class)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		h(w, r)
	})
}

func (s *server) readyz(w http.ResponseWriter, _ *http.Request) {
	if !s.cache.isReady() {
		http.Error(w, "first sync not done", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ready\n"))
}

// feed serves a newsletter's Atom feed to anyone with its URL.
func (s *server) feed(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	acc, n, ok := s.store.byFeed(r.PathValue("id"), r.PathValue("token"))
	if !ok {
		s.stats.add(s.stats.feeds, "not_found")
		http.NotFound(w, r)
		return
	}
	if !s.cache.isReady() {
		s.stats.add(s.stats.feeds, "not_ready")
		w.Header().Set("Retry-After", "60")
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return
	}
	fs, _ := s.cache.feed(acc, n.ID)
	var buf bytes.Buffer
	if err := renderAtom(&buf, s.cfg.PublicURL, n, fs, n.Created); err != nil {
		s.log.Error("feed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	tag := etag(buf.Bytes())
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if r.Header.Get("If-None-Match") == tag {
		s.stats.add(s.stats.feeds, "not_modified")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	s.stats.add(s.stats.feeds, "ok")
	w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// current is the session of the request. In trusted-header mode a session
// is made from the proxy's header (and replaced when the user changes).
func (s *server) current(w http.ResponseWriter, r *http.Request) *session {
	id := cookieValue(r, sessionCookie)
	sess := s.sessions.get(id)
	h := s.cfg.TrustedHeader
	if h == nil {
		return sess
	}
	user := ""
	if inPrefixes(peerAddr(r), h.proxies) {
		user = strings.TrimSpace(r.Header.Get(h.UserHeader))
	}
	if user == "" {
		return nil
	}
	if sess != nil && sess.Subject == user {
		return sess
	}
	var groups []string
	for _, g := range strings.Split(r.Header.Get(h.GroupsHeader), ",") {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}
	allowed, admin := access(groups, h.UserGroups, h.AdminGroups)
	if !allowed {
		return nil
	}
	next := session{Subject: user, Name: user, Admin: admin}
	for _, a := range s.accounts {
		if a.RemoteUser == user {
			next.Account = a.User
		}
	}
	if id != "" {
		s.sessions.remove(id)
	}
	newID := s.sessions.create(next)
	setCookie(w, sessionCookie, newID, 0)
	return s.sessions.get(newID)
}

// access says whether a login with groups may use the interface and
// whether it is an admin. Without user groups every login may.
func access(groups, userGroups, adminGroups []string) (allowed, admin bool) {
	admin = intersects(groups, adminGroups)
	allowed = admin || len(userGroups) == 0 || intersects(groups, userGroups)
	return allowed, admin
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

// user returns the session of a page that needs a login and a mail
// account, or answers the request itself.
func (s *server) user(w http.ResponseWriter, r *http.Request, needAccount bool) *session {
	sess := s.current(w, r)
	if sess == nil {
		if s.oidc != nil && r.Method == http.MethodGet {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return nil
		}
		s.message(w, r, http.StatusUnauthorized, nil, "Not logged in", "This page needs a login.")
		return nil
	}
	if needAccount && sess.Account == "" {
		if sess.Admin && r.Method == http.MethodGet && r.URL.Path == "/" {
			http.Redirect(w, r, "/status", http.StatusSeeOther)
			return nil
		}
		s.noAccount(w, r, sess)
		return nil
	}
	return sess
}

func (s *server) noAccount(w http.ResponseWriter, r *http.Request, sess *session) {
	s.message(w, r, http.StatusForbidden, sess, "No mail account", "Your login has no mail account here. Give the administrator this subject to add one: "+sess.Subject)
}

// maxForm bounds a form's body.
const maxForm = 64 << 10

// post checks a state-changing request: a session, a body of bounded
// size, the request's origin and the session's CSRF token.
func (s *server) post(w http.ResponseWriter, r *http.Request, needAccount bool) *session {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return nil
	}
	if !s.sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return nil
	}
	sess := s.user(w, r, needAccount)
	if sess == nil {
		return nil
	}
	if !validCSRF(sess, r.PostForm.Get("csrf")) {
		http.Error(w, "the form has expired; reload the page", http.StatusForbidden)
		return nil
	}
	return sess
}

// sameOrigin refuses requests a browser marks as coming from another site.
// Origin is checked when the browser sends it, Sec-Fetch-Site otherwise;
// the CSRF token is the check that does not depend on either.
func (s *server) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return o == s.cfg.PublicURL
	}
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "" || site == "same-origin" || site == "none"
}

// page is what every template gets.
type page struct {
	Title   string
	Session *session
	OIDC    bool
	Error   string
	Data    any
}

func (s *server) render(w http.ResponseWriter, status int, name string, p page) {
	p.OIDC = s.oidc != nil
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout.html", p); err != nil {
		s.log.Error("template", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *server) message(w http.ResponseWriter, _ *http.Request, status int, sess *session, title, text string) {
	s.render(w, status, "message", page{Title: title, Session: sess, Data: text})
}

// login starts an OIDC login.
func (s *server) login(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	l := oidc.NewLogin()
	id := s.sessions.startLogin(pendingLogin{Login: l, Next: safeNext(r.URL.Query().Get("next"))})
	if id == "" {
		http.Error(w, "too many logins in progress", http.StatusServiceUnavailable)
		return
	}
	setCookie(w, loginCookie, id, loginTimeout)
	http.Redirect(w, r, s.oidc.AuthURL(l), http.StatusSeeOther)
}

// callback finishes an OIDC login.
func (s *server) callback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	pl := s.sessions.takeLogin(cookieValue(r, loginCookie))
	clearCookie(w, loginCookie)
	if pl == nil {
		s.stats.add(s.stats.logins, "expired")
		s.message(w, r, http.StatusBadRequest, nil, "Login expired", "The login took too long or was started in another browser. Start it again.")
		return
	}
	res, err := s.oidc.Exchange(r.Context(), pl.Login, r.URL.Query())
	if err != nil {
		s.stats.add(s.stats.logins, "failed")
		s.log.Warn("login failed", "err", err, "client", clientIP(r, s.cfg.proxies).String())
		s.message(w, r, http.StatusForbidden, nil, "Login failed", "The login could not be completed. Start it again.")
		return
	}
	o := s.cfg.OIDC
	groups := res.Claims.Strings(o.GroupsClaim)
	if _, has := res.Claims[o.GroupsClaim]; !has && len(o.UserGroups)+len(o.AdminGroups) > 0 && res.AccessToken != "" {
		if info, err := s.oidc.Userinfo(r.Context(), res.AccessToken, res.Claims.Subject()); err == nil {
			groups = info.Strings(o.GroupsClaim)
		} else {
			s.log.Warn("userinfo", "err", err)
		}
	}
	allowed, admin := access(groups, o.UserGroups, o.AdminGroups)
	sub := res.Claims.Subject()
	if !allowed {
		s.stats.add(s.stats.logins, "refused")
		s.log.Info("login refused by group", "sub", sub)
		s.message(w, r, http.StatusForbidden, nil, "No access", "Your login is not in a group that may use this service.")
		return
	}
	sess := session{Subject: sub, Admin: admin, IDToken: res.IDToken}
	for _, k := range []string{"email", "preferred_username", "name"} {
		if v := res.Claims.String(k); v != "" {
			sess.Name = v
			break
		}
	}
	if sess.Name == "" {
		sess.Name = sub
	}
	for _, a := range s.accounts {
		if a.Subject == sub {
			sess.Account = a.User
		}
	}
	if sess.Account == "" && !admin {
		s.stats.add(s.stats.logins, "no_account")
		s.noAccount(w, r, &sess)
		return
	}
	s.stats.add(s.stats.logins, "ok")
	if old := cookieValue(r, sessionCookie); old != "" {
		s.sessions.remove(old)
	}
	setCookie(w, sessionCookie, s.sessions.create(sess), 0)
	http.Redirect(w, r, safeNext(pl.Next), http.StatusSeeOther)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	sess := s.post(w, r, false)
	if sess == nil {
		return
	}
	s.sessions.remove(cookieValue(r, sessionCookie))
	clearCookie(w, sessionCookie)
	target := "/logged-out"
	if s.oidc != nil {
		if u := s.oidc.LogoutURL(sess.IDToken, s.cfg.PublicURL+"/logged-out"); u != "" {
			target = u
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *server) loggedOut(w http.ResponseWriter, r *http.Request) {
	s.message(w, r, http.StatusOK, nil, "Logged out", "You are logged out.")
}

// row is a newsletter on the index page.
type row struct {
	Newsletter
	FeedURL  string
	Count    int
	Entries  int
	LastMail time.Time
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	sess := s.user(w, r, true)
	if sess == nil {
		return
	}
	var rows []row
	for _, n := range s.store.list(sess.Account) {
		x := row{Newsletter: n, FeedURL: feedURL(s.cfg.PublicURL, n)}
		if fs, ok := s.cache.feed(sess.Account, n.ID); ok {
			x.Count, x.Entries, x.LastMail = fs.Count, len(fs.Entries), fs.LastMail
		}
		rows = append(rows, x)
	}
	st, _ := s.cache.status(sess.Account)
	s.render(w, http.StatusOK, "index", page{Title: "Newsletters", Session: sess, Data: map[string]any{
		"Rows": rows, "Status": st, "Folder": s.cfg.Folder,
	}})
}

// formData is the newsletter form.
type formData struct {
	New        bool
	Newsletter Newsletter
	FeedURL    string
	Folder     string
}

func (s *server) newForm(w http.ResponseWriter, r *http.Request) {
	sess := s.user(w, r, true)
	if sess == nil {
		return
	}
	q := r.URL.Query()
	n := Newsletter{Title: q.Get("title"), Match: Match{Kind: q.Get("kind"), Value: q.Get("value")}, Action: Action{Kind: "keep"}}
	if !slices.Contains(matchKinds, n.Match.Kind) {
		n.Match.Kind = "from"
	}
	s.render(w, http.StatusOK, "form", page{Title: "New newsletter", Session: sess, Data: formData{New: true, Newsletter: n, Folder: s.cfg.Folder}})
}

// fromForm reads and checks the form's newsletter.
func (s *server) fromForm(r *http.Request) (Newsletter, error) {
	n := Newsletter{
		Title:  r.PostForm.Get("title"),
		Match:  Match{Kind: r.PostForm.Get("kind"), Value: r.PostForm.Get("value")},
		Action: Action{Kind: r.PostForm.Get("action"), Folder: r.PostForm.Get("folder")},
	}
	if err := n.normalise(); err != nil {
		return n, err
	}
	if n.Action.Kind == "move" {
		fold := jmapcore.FoldExact
		if s.cfg.Fold == "stalwart" {
			fold = jmapcore.FoldStalwart
		}
		if insideFolder(n.Action.Folder, s.cfg.Folder, fold) {
			return n, errors.New("move the mail to a folder outside " + s.cfg.Folder)
		}
	}
	return n, nil
}

func (s *server) create(w http.ResponseWriter, r *http.Request) {
	sess := s.post(w, r, true)
	if sess == nil {
		return
	}
	n, err := s.fromForm(r)
	if err == nil {
		n, err = s.store.add(sess.Account, n, s.now())
	}
	if err != nil {
		s.render(w, http.StatusBadRequest, "form", page{Title: "New newsletter", Session: sess, Error: err.Error(), Data: formData{New: true, Newsletter: n, Folder: s.cfg.Folder}})
		return
	}
	s.syncer.trigger(sess.Account)
	http.Redirect(w, r, "/n/"+n.ID, http.StatusSeeOther)
}

// own is the session's newsletter of the request's {id}; another
// account's newsletter is not found, the same as one that does not exist.
func (s *server) own(w http.ResponseWriter, r *http.Request, sess *session) (Newsletter, bool) {
	n, ok := s.store.get(sess.Account, r.PathValue("id"))
	if !ok {
		s.message(w, r, http.StatusNotFound, sess, "Not found", "There is no such newsletter.")
	}
	return n, ok
}

func (s *server) editForm(w http.ResponseWriter, r *http.Request) {
	sess := s.user(w, r, true)
	if sess == nil {
		return
	}
	n, ok := s.own(w, r, sess)
	if !ok {
		return
	}
	s.render(w, http.StatusOK, "form", page{Title: n.Title, Session: sess, Data: formData{Newsletter: n, FeedURL: feedURL(s.cfg.PublicURL, n), Folder: s.cfg.Folder}})
}

func (s *server) update(w http.ResponseWriter, r *http.Request) {
	sess := s.post(w, r, true)
	if sess == nil {
		return
	}
	old, ok := s.own(w, r, sess)
	if !ok {
		return
	}
	n, err := s.fromForm(r)
	n.ID, n.Token = old.ID, old.Token
	if err == nil {
		err = s.store.update(sess.Account, n)
	}
	if err != nil {
		s.render(w, http.StatusBadRequest, "form", page{Title: old.Title, Session: sess, Error: err.Error(), Data: formData{Newsletter: n, FeedURL: feedURL(s.cfg.PublicURL, old), Folder: s.cfg.Folder}})
		return
	}
	s.syncer.trigger(sess.Account)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) remove(w http.ResponseWriter, r *http.Request) {
	sess := s.post(w, r, true)
	if sess == nil {
		return
	}
	if _, ok := s.own(w, r, sess); !ok {
		return
	}
	if err := s.store.remove(sess.Account, r.PathValue("id")); err != nil {
		s.message(w, r, http.StatusInternalServerError, sess, "Not deleted", err.Error())
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *server) rotate(w http.ResponseWriter, r *http.Request) {
	sess := s.post(w, r, true)
	if sess == nil {
		return
	}
	n, ok := s.own(w, r, sess)
	if !ok {
		return
	}
	if err := s.store.rotate(sess.Account, n.ID); err != nil {
		s.message(w, r, http.StatusInternalServerError, sess, "Not changed", err.Error())
		return
	}
	http.Redirect(w, r, "/n/"+n.ID, http.StatusSeeOther)
}

func (s *server) preview(w http.ResponseWriter, r *http.Request) {
	sess := s.user(w, r, true)
	if sess == nil {
		return
	}
	n, ok := s.own(w, r, sess)
	if !ok {
		return
	}
	var entries []Entry
	if fs, ok := s.cache.feed(sess.Account, n.ID); ok {
		entries = fs.Entries
	}
	sel, _ := strconv.Atoi(r.URL.Query().Get("e"))
	if sel < 0 || sel >= len(entries) {
		sel = 0
	}
	s.render(w, http.StatusOK, "preview", page{Title: n.Title, Session: sess, Data: map[string]any{
		"Newsletter": n, "Entries": entries, "Selected": sel,
	}})
}

// entry is one sanitised mail, shown in a sandboxed frame of the preview:
// even if the sanitiser let something through, it would run in an opaque
// origin without scripts.
func (s *server) entry(w http.ResponseWriter, r *http.Request) {
	sess := s.user(w, r, true)
	if sess == nil {
		return
	}
	n, ok := s.own(w, r, sess)
	if !ok {
		return
	}
	fs, _ := s.cache.feed(sess.Account, n.ID)
	i, err := strconv.Atoi(r.PathValue("index"))
	if fs == nil || err != nil || i < 0 || i >= len(fs.Entries) {
		http.NotFound(w, r)
		return
	}
	img := "https: http:"
	if s.cfg.StripImages {
		img = "'none'"
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; img-src "+img+"; style-src '"+entryStyleHash+"'; frame-ancestors 'self'; sandbox allow-popups allow-popups-to-escape-sandbox")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><meta charset="utf-8"><base target="_blank"><style>` + entryStyle + `</style></head><body>` + fs.Entries[i].HTML + `</body></html>`))
}

// entryStyle is the one style of an entry frame, allowed by its hash: the
// frame is sandboxed into an opaque origin, which may not load the
// interface's style sheet.
const entryStyle = `body{font:15px/1.5 system-ui,sans-serif;margin:1rem;color:#1d1d1f;background:#fff}img{max-width:100%;height:auto}table{max-width:100%}a{color:#0a58ca}`

var entryStyleHash = func() string {
	sum := sha256.Sum256([]byte(entryStyle))
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
}()

func (s *server) opml(w http.ResponseWriter, r *http.Request) {
	sess := s.user(w, r, true)
	if sess == nil {
		return
	}
	var buf bytes.Buffer
	if err := renderOPML(&buf, s.cfg.PublicURL, s.store.list(sess.Account)); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="newsletters.opml"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

// statusRow is an account on the status page.
type statusRow struct {
	Account string
	accountStatus
	Newsletters int
}

func (s *server) status(w http.ResponseWriter, r *http.Request) {
	sess := s.user(w, r, false)
	if sess == nil {
		return
	}
	var rows []statusRow
	for _, a := range s.accounts {
		if !sess.Admin && a.User != sess.Account {
			continue
		}
		st, _ := s.cache.status(a.User)
		rows = append(rows, statusRow{Account: a.User, accountStatus: st, Newsletters: len(s.store.list(a.User))})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Account < rows[j].Account })
	s.cache.mu.RLock()
	last := s.cache.lastPass
	s.cache.mu.RUnlock()
	s.render(w, http.StatusOK, "status", page{Title: "Status", Session: sess, Data: map[string]any{
		"Rows": rows, "LastPass": last, "Interval": time.Duration(s.cfg.Interval).String(), "Sessions": s.sessions.count(),
	}})
}

func (s *server) syncNow(w http.ResponseWriter, r *http.Request) {
	sess := s.post(w, r, false)
	if sess == nil {
		return
	}
	switch {
	case sess.Admin && r.PostForm.Get("all") == "1":
		s.syncer.trigger("")
	case sess.Account != "":
		s.syncer.trigger(sess.Account)
	}
	http.Redirect(w, r, safeNext(r.PostForm.Get("back")), http.StatusSeeOther)
}
