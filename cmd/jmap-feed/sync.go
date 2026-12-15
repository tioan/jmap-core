package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	jmapcore "github.com/tioan/jmap-core"
	"github.com/tioan/jmap-core/internal/sanitize"
)

// Entry is a mail as it is in a feed.
type Entry struct {
	EmailID   string
	MessageID string
	Subject   string
	FromName  string
	FromEmail string
	Received  time.Time
	// HTML is the sanitised body.
	HTML string
}

// feedState is what the last sync found for a newsletter.
type feedState struct {
	// Entries are the newest mails first, at most maxEntries.
	Entries []Entry
	// Count is the number of mails that match, LastMail the newest.
	Count    int
	LastMail time.Time
}

// Sender is a sender of mail in the newsletter folder that no newsletter
// takes, with the number of such mails.
type Sender struct {
	Email string
	Name  string
	Count int
}

// accountStatus is the state of an account after its last sync.
type accountStatus struct {
	LastRun     time.Time
	LastSuccess time.Time
	LastError   string
	Errors      int
	Feeds       map[string]*feedState
	Unmatched   []Sender
	// Actions are the mails marked read or moved, in all runs.
	Actions int
}

// cache is what the feeds are served from: the result of the last sync, in
// memory only. Nothing of the mail is written to disk; after a restart the
// first sync fills it again.
type cache struct {
	mu       sync.RWMutex
	accounts map[string]*accountStatus
	// bodies keeps sanitised bodies by account and email id across runs,
	// so that a mail is fetched once.
	bodies map[string]map[string]Entry
	ready  bool
	// lastPass is when the last pass over all accounts ended.
	lastPass time.Time
}

func newCache() *cache {
	return &cache{accounts: map[string]*accountStatus{}, bodies: map[string]map[string]Entry{}}
}

func (c *cache) feed(account, id string) (*feedState, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	st := c.accounts[account]
	if st == nil {
		return nil, false
	}
	f, ok := st.Feeds[id]
	return f, ok
}

func (c *cache) status(account string) (accountStatus, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	st := c.accounts[account]
	if st == nil {
		return accountStatus{}, false
	}
	return *st, true
}

func (c *cache) isReady() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ready
}

// account is a mail account with its login and owner.
type account struct {
	User       string
	Auth       string
	Subject    string
	RemoteUser string
}

// syncer reads the mail of every account and fills the cache.
type syncer struct {
	cfg      *config
	accounts []account
	store    *store
	cache    *cache
	log      *slog.Logger
	now      func() time.Time
	// connect makes the JMAP client of an account (replaced in tests).
	connect func(ctx context.Context, a account) (*jmapcore.Client, error)

	// wake asks for a run now, for one account ("" for all).
	wake chan string
}

func newSyncer(cfg *config, accounts []account, st *store, c *cache, log *slog.Logger) *syncer {
	s := &syncer{cfg: cfg, accounts: accounts, store: st, cache: c, log: log, now: time.Now, wake: make(chan string, 16)}
	s.connect = func(ctx context.Context, a account) (*jmapcore.Client, error) {
		return jmapcore.New(ctx, jmapcore.Options{URL: cfg.URL, APIBase: cfg.APIBase, Auth: a.Auth, Timeout: 60 * time.Second})
	}
	return s
}

// trigger asks for a sync soon; it never blocks.
func (s *syncer) trigger(account string) {
	select {
	case s.wake <- account:
	default:
	}
}

// run syncs every interval and when triggered, until ctx ends.
func (s *syncer) run(ctx context.Context) {
	s.syncAll(ctx)
	t := time.NewTicker(time.Duration(s.cfg.Interval))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.syncAll(ctx)
		case acc := <-s.wake:
			// Several triggers in a row are one run.
			all := acc == ""
			want := map[string]bool{acc: true}
		drain:
			for {
				select {
				case more := <-s.wake:
					all = all || more == ""
					want[more] = true
				default:
					break drain
				}
			}
			for _, a := range s.accounts {
				if all || want[a.User] {
					s.syncAccount(ctx, a)
				}
			}
		}
	}
}

func (s *syncer) syncAll(ctx context.Context) {
	for _, a := range s.accounts {
		if ctx.Err() != nil {
			return
		}
		s.syncAccount(ctx, a)
	}
	s.cache.mu.Lock()
	s.cache.ready = true
	s.cache.lastPass = s.now()
	s.cache.mu.Unlock()
}

// syncAccount runs one account and records the outcome; a failure keeps
// the feeds of the last good run.
func (s *syncer) syncAccount(ctx context.Context, a account) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	feeds, unmatched, actions, err := s.read(ctx, a)
	now := s.now()
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	st := s.cache.accounts[a.User]
	if st == nil {
		st = &accountStatus{Feeds: map[string]*feedState{}}
		s.cache.accounts[a.User] = st
	}
	st.LastRun = now
	st.Actions += actions
	if err != nil {
		st.Errors++
		st.LastError = err.Error()
		s.log.Warn("sync failed", "account", a.User, "err", err)
		return
	}
	st.LastSuccess = now
	st.LastError = ""
	st.Feeds = feeds
	st.Unmatched = unmatched
}

// mail is a message's header fields as the sync reads them.
type mail struct {
	ID         string          `json:"id"`
	MailboxIDs map[string]bool `json:"mailboxIds"`
	Keywords   map[string]bool `json:"keywords"`
	From       []address       `json:"from"`
	To         []address       `json:"to"`
	Cc         []address       `json:"cc"`
	Subject    string          `json:"subject"`
	ReceivedAt time.Time       `json:"receivedAt"`
	MessageID  []string        `json:"messageId"`
}

type address struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// movedKeyword marks mail this service moved out of the newsletter folder.
// Only mail with it is read in a newsletter's target folder: any other mail
// there that matches the rule (an archived security notice of the same
// sender, say) was never a newsletter and must not reach a feed. There is no
// "$" in front: that namespace belongs to IANA.
const movedKeyword = "jmap-feed"

// moved reports whether the mail carries movedKeyword; JMAP keywords are
// case-insensitive and servers may fold them.
func (m *mail) moved() bool {
	for k, on := range m.Keywords {
		if on && strings.EqualFold(k, movedKeyword) {
			return true
		}
	}
	return false
}

func (m *mail) from() address {
	if len(m.From) > 0 {
		return m.From[0]
	}
	return address{}
}

var headerProps = []string{"id", "mailboxIds", "keywords", "from", "to", "cc", "subject", "receivedAt", "messageId"}

// read does the JMAP part of a sync: it finds the mail of each newsletter,
// fetches the bodies it does not have, and carries out the actions.
func (s *syncer) read(ctx context.Context, a account) (map[string]*feedState, []Sender, int, error) {
	c, err := s.connect(ctx, a)
	if err != nil {
		return nil, nil, 0, err
	}
	fold := jmapcore.FoldExact
	if s.cfg.Fold == "stalwart" {
		fold = jmapcore.FoldStalwart
	}
	folders, err := jmapcore.LoadFolders(ctx, c, fold)
	if err != nil {
		return nil, nil, 0, err
	}
	root, ok := folders.ByPath(s.cfg.Folder)
	if !ok {
		return nil, nil, 0, fmt.Errorf("the folder %q does not exist", s.cfg.Folder)
	}
	source := folders.Subtree(root)
	newsletters := s.store.list(a.User)

	// The folders to read: the newsletter folder with its subfolders, and
	// the folder each moving newsletter moves its mail to.
	scan := map[string]bool{}
	for id := range source {
		scan[id] = true
	}
	target := map[string]string{} // newsletter id -> mailbox id
	for _, n := range newsletters {
		if n.Action.Kind == "move" && !insideFolder(n.Action.Folder, s.cfg.Folder, fold) {
			if id, ok := folders.ByPath(n.Action.Folder); ok {
				target[n.ID] = id
				scan[id] = true
			}
		}
	}
	targets := map[string]bool{}
	for _, id := range target {
		targets[id] = true
	}
	seen := map[string]bool{}
	var ids []string
	for _, mb := range sortedKeys(scan) {
		filter := map[string]any{"inMailbox": mb}
		if targets[mb] && !source[mb] {
			// Of a target folder only the mail this service moved there.
			filter["hasKeyword"] = movedKeyword
		}
		got, err := c.Query(ctx, filter)
		if err != nil {
			return nil, nil, 0, err
		}
		for _, id := range got {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	mails, err := getMails(ctx, c, ids)
	if err != nil {
		return nil, nil, 0, err
	}

	// Each mail goes to the first newsletter that takes it.
	members := map[string][]*mail{}
	unmatched := map[string]*Sender{}
	var moves []jmapcore.Move
	for _, m := range mails {
		inSource := false
		for mb := range m.MailboxIDs {
			if source[mb] {
				inSource = true
			}
		}
		taken := false
		for _, n := range newsletters {
			inTarget := target[n.ID] != "" && m.MailboxIDs[target[n.ID]] && m.moved()
			if !inSource && !inTarget {
				continue
			}
			if !matches(n.Match, m, folders, s.cfg.Folder, fold) {
				continue
			}
			members[n.ID] = append(members[n.ID], m)
			taken = true
			if inSource {
				if mv, ok := action(n, m, source, folders, s.cfg.Folder, fold); ok {
					moves = append(moves, mv)
				}
			}
			break
		}
		if !taken && inSource {
			f := m.from()
			key := strings.ToLower(f.Email)
			if unmatched[key] == nil {
				unmatched[key] = &Sender{Email: key, Name: f.Name}
			}
			unmatched[key].Count++
		}
	}

	// The newest mails of each newsletter, with their bodies.
	s.cache.mu.RLock()
	known := s.cache.bodies[a.User]
	s.cache.mu.RUnlock()
	bodies := map[string]Entry{}
	var need []string
	feeds := map[string]*feedState{}
	for _, n := range newsletters {
		list := members[n.ID]
		sort.Slice(list, func(i, j int) bool {
			if !list[i].ReceivedAt.Equal(list[j].ReceivedAt) {
				return list[i].ReceivedAt.After(list[j].ReceivedAt)
			}
			return list[i].ID > list[j].ID
		})
		fs := &feedState{Count: len(list)}
		if len(list) > 0 {
			fs.LastMail = list[0].ReceivedAt
		}
		if len(list) > s.cfg.MaxEntries {
			list = list[:s.cfg.MaxEntries]
		}
		for _, m := range list {
			if e, ok := known[m.ID]; ok {
				bodies[m.ID] = e
			} else {
				need = append(need, m.ID) // a mail is in one newsletter only
			}
		}
		feeds[n.ID] = fs
		members[n.ID] = list
	}
	fetched, err := getBodies(ctx, c, need, sanitize.Options{StripImages: s.cfg.StripImages})
	if err != nil {
		return nil, nil, 0, err
	}
	for id, html := range fetched {
		bodies[id] = Entry{HTML: html}
	}
	for _, n := range newsletters {
		for _, m := range members[n.ID] {
			b, ok := bodies[m.ID]
			if !ok {
				continue // gone between the two requests
			}
			f := m.from()
			e := Entry{EmailID: m.ID, Subject: m.Subject, FromName: f.Name, FromEmail: f.Email, Received: m.ReceivedAt, HTML: b.HTML}
			if len(m.MessageID) > 0 {
				e.MessageID = m.MessageID[0]
			}
			bodies[m.ID] = e
			feeds[n.ID].Entries = append(feeds[n.ID].Entries, e)
		}
	}
	s.cache.mu.Lock()
	s.cache.bodies[a.User] = bodies // what is no longer in a feed is dropped
	s.cache.mu.Unlock()

	done := 0
	if len(moves) > 0 {
		res, err := jmapcore.ApplyMoves(ctx, c, folders, moves, jmapcore.ApplyOptions{Account: a.User})
		done = res.Done
		if err != nil {
			return nil, nil, done, err
		}
		if res.Failed > 0 {
			s.log.Warn("some mail could not be marked or moved", "account", a.User, "failed", res.Failed)
		}
	}

	var senders []Sender
	for _, u := range unmatched {
		senders = append(senders, *u)
	}
	sort.Slice(senders, func(i, j int) bool {
		if senders[i].Count != senders[j].Count {
			return senders[i].Count > senders[j].Count
		}
		return senders[i].Email < senders[j].Email
	})
	if len(senders) > 50 {
		senders = senders[:50]
	}
	return feeds, senders, done, nil
}

// matches reports whether a mail belongs to a newsletter by its rule.
func matches(r Match, m *mail, folders *jmapcore.Folders, root string, fold jmapcore.FoldFunc) bool {
	switch r.Kind {
	case "from":
		return strings.EqualFold(m.from().Email, r.Value)
	case "domain":
		_, d, ok := strings.Cut(strings.ToLower(m.from().Email), "@")
		return ok && (d == r.Value || strings.HasSuffix(d, "."+r.Value))
	case "tag":
		for _, list := range [][]address{m.To, m.Cc} {
			for _, a := range list {
				local, _, ok := strings.Cut(a.Email, "@")
				if !ok {
					continue
				}
				if _, tag, ok := strings.Cut(local, "+"); ok && strings.EqualFold(tag, r.Value) {
					return true
				}
			}
		}
	case "folder":
		want := fold(root + "/" + r.Value)
		for mb := range m.MailboxIDs {
			p := fold(folders.Path(mb))
			if p == want || strings.HasPrefix(p, want+"/") {
				return true
			}
		}
	}
	return false
}

// action is the change a newsletter's action makes to a mail in the
// newsletter folder, if any is due.
func action(n Newsletter, m *mail, source map[string]bool, folders *jmapcore.Folders, root string, fold jmapcore.FoldFunc) (jmapcore.Move, bool) {
	switch n.Action.Kind {
	case "read":
		if !m.Keywords["$seen"] {
			return jmapcore.Move{Email: m.ID, Keywords: []string{"$seen"}}, true
		}
	case "move":
		if insideFolder(n.Action.Folder, root, fold) {
			return jmapcore.Move{}, false // it would be moved again at every run
		}
		remove := map[string]string{}
		for mb := range m.MailboxIDs {
			if source[mb] {
				remove[mb] = folders.Path(mb)
			}
		}
		mv := jmapcore.Move{Email: m.ID, Remove: remove, Add: []string{n.Action.Folder}}
		if !m.moved() {
			mv.Keywords = []string{movedKeyword}
		}
		return mv, true
	}
	return jmapcore.Move{}, false
}

func getMails(ctx context.Context, c *jmapcore.Client, ids []string) ([]*mail, error) {
	var out []*mail
	for i := 0; i < len(ids); i += c.PageSize() {
		r, err := jmapcore.Invoke[struct {
			List []*mail `json:"list"`
		}](ctx, c, jmapcore.CapMail, "Email/get", map[string]any{
			"ids":        ids[i:min(i+c.PageSize(), len(ids))],
			"properties": headerProps,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, r.List...)
	}
	return out, nil
}

// maxBody is the most of a body part the server is asked for.
const maxBody = 2 << 20

// getBodies fetches and sanitises the bodies of mails, by email id.
func getBodies(ctx context.Context, c *jmapcore.Client, ids []string, o sanitize.Options) (map[string]string, error) {
	out := map[string]string{}
	page := min(c.PageSize(), 20) // bodies are large; small requests
	for i := 0; i < len(ids); i += page {
		r, err := jmapcore.Invoke[struct {
			List []struct {
				ID       string `json:"id"`
				HTMLBody []struct {
					PartID string `json:"partId"`
					Type   string `json:"type"`
				} `json:"htmlBody"`
				BodyValues map[string]struct {
					Value string `json:"value"`
				} `json:"bodyValues"`
			} `json:"list"`
		}](ctx, c, jmapcore.CapMail, "Email/get", map[string]any{
			"ids":                 ids[i:min(i+page, len(ids))],
			"properties":          []string{"id", "htmlBody", "bodyValues"},
			"fetchHTMLBodyValues": true,
			"maxBodyValueBytes":   maxBody,
		})
		if err != nil {
			return nil, err
		}
		for _, e := range r.List {
			var b strings.Builder
			for _, p := range e.HTMLBody {
				v, ok := e.BodyValues[p.PartID]
				if !ok {
					continue
				}
				switch strings.ToLower(p.Type) {
				case "text/html":
					b.WriteString(sanitize.HTML(v.Value, o))
				case "text/plain":
					b.WriteString(sanitize.Text(v.Value))
				}
			}
			out[e.ID] = b.String()
		}
	}
	return out, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// insideFolder reports whether path is root or below it.
func insideFolder(path, root string, fold jmapcore.FoldFunc) bool {
	p, r := fold(path), fold(root)
	return p == r || strings.HasPrefix(p, r+"/")
}
