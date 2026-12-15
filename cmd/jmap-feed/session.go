package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"sync"
	"time"

	"github.com/tioan/jmap-core/internal/oidc"
)

// Cookie names. The __Host- prefix makes a browser take the cookie only
// when it is Secure, has Path=/ and no Domain, so no other host or path
// can set or read it.
const (
	sessionCookie = "__Host-jmap-feed"
	loginCookie   = "__Host-jmap-feed-login"
)

// session is a logged-in browser.
type session struct {
	// Subject is the OIDC sub or the trusted header's user.
	Subject string
	// Name is what the page shows (email or name claim).
	Name string
	// Account is the mail account the login owns, "" when none.
	Account string
	Admin   bool
	// CSRF is the token every form of this session carries.
	CSRF string
	// IDToken is kept for RP-initiated logout.
	IDToken  string
	Created  time.Time
	LastSeen time.Time
}

// pendingLogin is a login started by a browser, until its callback.
type pendingLogin struct {
	oidc.Login
	Next    string
	Created time.Time
}

// sessions keeps sessions and pending logins in memory, by the SHA-256 of
// their cookie value, so a memory dump of the map alone holds no cookie.
type sessions struct {
	idle, max time.Duration
	now       func() time.Time

	mu      sync.Mutex
	byID    map[[32]byte]*session
	pending map[[32]byte]*pendingLogin
}

const (
	loginTimeout = 10 * time.Minute
	maxPending   = 10000
	maxSessions  = 10000
)

func newSessions(idle, max time.Duration) *sessions {
	return &sessions{idle: idle, max: max, now: time.Now, byID: map[[32]byte]*session{}, pending: map[[32]byte]*pendingLogin{}}
}

func hashID(id string) [32]byte { return sha256.Sum256([]byte(id)) }

// create starts a session and returns its cookie value. A new login always
// gets a new id, so an id a browser had before (fixation) is worthless.
func (s *sessions) create(sess session) string {
	id := oidc.Random(32)
	now := s.now()
	sess.CSRF = oidc.Random(32)
	sess.Created, sess.LastSeen = now, now
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.byID) >= maxSessions {
		s.expireLocked(now)
	}
	if len(s.byID) >= maxSessions {
		// Make room: drop the session idle the longest.
		var oldest [32]byte
		var t time.Time
		for k, v := range s.byID {
			if t.IsZero() || v.LastSeen.Before(t) {
				oldest, t = k, v.LastSeen
			}
		}
		delete(s.byID, oldest)
	}
	s.byID[hashID(id)] = &sess
	return id
}

// get is the session of a cookie value, touched; nil when it is unknown or
// timed out.
func (s *sessions) get(id string) *session {
	if id == "" {
		return nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	k := hashID(id)
	sess := s.byID[k]
	if sess == nil {
		return nil
	}
	if now.Sub(sess.LastSeen) > s.idle || now.Sub(sess.Created) > s.max {
		delete(s.byID, k)
		return nil
	}
	sess.LastSeen = now
	cp := *sess
	return &cp
}

func (s *sessions) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, hashID(id))
}

// startLogin keeps a pending login and returns its cookie value. When the
// table is full, the oldest pending login makes room: refusing instead
// would let anyone who fills it lock every user out.
func (s *sessions) startLogin(l pendingLogin) string {
	id := oidc.Random(32)
	now := s.now()
	l.Created = now
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) >= maxPending {
		s.expireLocked(now)
	}
	if len(s.pending) >= maxPending {
		var oldest [32]byte
		var t time.Time
		for k, v := range s.pending {
			if t.IsZero() || v.Created.Before(t) {
				oldest, t = k, v.Created
			}
		}
		delete(s.pending, oldest)
	}
	s.pending[hashID(id)] = &l
	return id
}

// takeLogin returns a pending login once and forgets it.
func (s *sessions) takeLogin(id string) *pendingLogin {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := hashID(id)
	l := s.pending[k]
	delete(s.pending, k)
	if l == nil || s.now().Sub(l.Created) > loginTimeout {
		return nil
	}
	return l
}

func (s *sessions) expireLocked(now time.Time) {
	for k, v := range s.byID {
		if now.Sub(v.LastSeen) > s.idle || now.Sub(v.Created) > s.max {
			delete(s.byID, k)
		}
	}
	for k, v := range s.pending {
		if now.Sub(v.Created) > loginTimeout {
			delete(s.pending, k)
		}
	}
}

// expire drops what timed out; run now and then.
func (s *sessions) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(s.now())
}

func (s *sessions) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byID)
}

// validCSRF compares a form's token with the session's in constant time.
func validCSRF(sess *session, token string) bool {
	return sess != nil && sess.CSRF != "" && subtle.ConstantTimeCompare([]byte(sess.CSRF), []byte(token)) == 1
}

func setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	c := &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if maxAge > 0 {
		c.MaxAge = int(maxAge.Seconds())
	}
	http.SetCookie(w, c)
}

func clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}
