// Package fakejmap is an in-memory JMAP server for the tests of this module:
// the methods the tools use (Mailbox/get, Mailbox/set, Email/query,
// Email/get, Email/set, Email/changes, SieveScript/query, SieveScript/get and
// blob downloads), with the strictness a lenient fake would lack.
//
// It announces PublicHost, like a server behind a proxy, so a client has to
// reach it through an API base. Tests may read and change its state while no
// request is running; hold Mu for that.
//
// Where it is strict: a patch path with an unescaped "/" or "~" is refused, a
// query must ask for the oldest message first, a get over MaxGet objects
// fails, and a mailbox is only destroyed when it is empty.
package fakejmap

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// PublicHost is the name the server announces for itself.
const PublicHost = "mail.example.org"

const (
	capCore  = "urn:ietf:params:jmap:core"
	capMail  = "urn:ietf:params:jmap:mail"
	capSieve = "urn:ietf:params:jmap:sieve"
)

// Mailbox is a folder of the fake account.
type Mailbox struct {
	ID, Name, ParentID, Role string
}

// Email is a message of the fake account.
type Email struct {
	ID         string
	MailboxIDs map[string]bool
	Keywords   map[string]bool
	ReceivedAt string
	// Changed is the Email state at which the message was added or last
	// updated (Email/changes).
	Changed int
	// Header and body fields, for tools that read them (all optional).
	From, To  []Address
	Subject   string
	MessageID string
	// HTML and Text are the bodies; Email/get lists the HTML one in
	// htmlBody when there is one, else the text one.
	HTML, Text string
}

// Address is a name and an address, as in JMAP's EmailAddress.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// Script is a Sieve script of the fake account.
type Script struct {
	ID, Name string
	Active   bool
}

// Server is the fake JMAP server with one account, "a1".
type Server struct {
	T *testing.T
	// URL is where the server listens (the API base for a client).
	URL string

	// Mu guards everything below while requests may run.
	Mu        sync.Mutex
	Mailboxes map[string]*Mailbox
	Emails    map[string]*Email
	// Blobs are the downloadable blobs by id. A message's blob is
	// "blob-<id>", a script's "script-<id>". Without an entry a download
	// answers a placeholder text.
	Blobs map[string]string
	// Scripts are the account's Sieve scripts; the blob of one is
	// "script-<id>".
	Scripts []Script
	// EmailSeq is the Email state: it grows with every added or updated
	// message. A sinceState that is not a number it has reached or passed
	// is answered with cannotCalculateChanges.
	EmailSeq int
	// Calls are the method names of the requests that reached the API, in
	// order (a request refused as busy is not among them).
	Calls []string
	// AuthSeen are the Authorization headers of all requests.
	AuthSeen []string
	// BusyLeft requests are refused with the concurrency limit first.
	BusyLeft int
	// MaxGet is the most objects a get may ask for (the page limit that the
	// session announces).
	MaxGet int
	// FailUpdate lists messages whose Email/set update is refused.
	FailUpdate map[string]bool
	// DropAfter names a method: the next call of it is processed, then the
	// connection is closed without an answer, once.
	DropAfter string
	// HostRedirect makes /.well-known/jmap redirect to another host.
	HostRedirect string
	// RejectAuth lists Authorization headers that get 401 on every request,
	// to make one account of several fail.
	RejectAuth map[string]bool
	// Conns counts the connections the server accepted.
	Conns atomic.Int32

	srv    *httptest.Server
	nextID int
}

// New starts a server that is stopped with the test.
func New(t *testing.T) *Server {
	t.Helper()
	f := &Server{
		T:          t,
		Mailboxes:  map[string]*Mailbox{},
		Emails:     map[string]*Email{},
		Blobs:      map[string]string{},
		MaxGet:     3,
		FailUpdate: map[string]bool{},
		RejectAuth: map[string]bool{},
	}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.handle))
	f.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			f.Conns.Add(1)
		}
	}
	f.srv.Start()
	f.URL = f.srv.URL
	t.Cleanup(f.srv.Close)
	return f
}

// AddMailbox adds a folder. Call it while no request runs.
func (f *Server) AddMailbox(id, name, parent, role string) {
	f.Mailboxes[id] = &Mailbox{ID: id, Name: name, ParentID: parent, Role: role}
}

// AddEmail adds a message to the given mailboxes. Call it while no request runs.
func (f *Server) AddEmail(id, received string, mailboxes ...string) {
	m := map[string]bool{}
	for _, mb := range mailboxes {
		m[mb] = true
	}
	f.EmailSeq++
	f.Emails[id] = &Email{ID: id, MailboxIDs: m, Keywords: map[string]bool{}, ReceivedAt: received, Changed: f.EmailSeq}
}

// Seed is a small account: Inbox, Archive with a subfolder, Sent.
func (f *Server) Seed() {
	f.AddMailbox("inbox", "Inbox", "", "inbox")
	f.AddMailbox("archive", "Archive", "", "archive")
	f.AddMailbox("arch2025", "2025", "archive", "")
	f.AddMailbox("sent", "Sent", "", "sent")
}

// Where is the sorted ids of the mailboxes of a message.
func (f *Server) Where(id string) []string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var out []string
	for mb := range f.Emails[id].MailboxIDs {
		out = append(out, mb)
	}
	sort.Strings(out)
	return out
}

// CallCount is how often a method reached the API.
func (f *Server) CallCount(method string) int {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	n := 0
	for _, c := range f.Calls {
		if c == method {
			n++
		}
	}
	return n
}

// HasKeyword reports whether a message has a keyword.
func (f *Server) HasKeyword(id, keyword string) bool {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return f.Emails[id].Keywords[keyword]
}

// MailboxByPath is the id of the mailbox with a path ("A/B"), or "".
func (f *Server) MailboxByPath(path string) string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for id := range f.Mailboxes {
		if f.pathOf(id) == path {
			return id
		}
	}
	return ""
}

func (f *Server) pathOf(id string) string {
	var parts []string
	for id != "" {
		m, ok := f.Mailboxes[id]
		if !ok {
			break
		}
		parts = append([]string{m.Name}, parts...)
		id = m.ParentID
	}
	return strings.Join(parts, "/")
}

func (f *Server) handle(w http.ResponseWriter, r *http.Request) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.AuthSeen = append(f.AuthSeen, r.Header.Get("Authorization"))
	if f.RejectAuth[r.Header.Get("Authorization")] {
		writeJSON(w, 401, map[string]any{"type": "about:blank", "title": "Unauthorized", "detail": "wrong password"})
		return
	}
	switch {
	case r.URL.Path == "/.well-known/jmap":
		target := "https://" + PublicHost + "/jmap/session"
		if f.HostRedirect != "" {
			target = "https://" + f.HostRedirect + "/jmap/session"
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	case r.URL.Path == "/jmap/session":
		writeJSON(w, 200, map[string]any{
			"primaryAccounts": map[string]string{capMail: "a1", capSieve: "a1"},
			"apiUrl":          "https://" + PublicHost + "/jmap/",
			"downloadUrl":     "https://" + PublicHost + "/jmap/download/{accountId}/{blobId}/{name}?accept={type}",
			"capabilities": map[string]any{
				capCore: map[string]any{"maxObjectsInGet": f.MaxGet, "maxObjectsInSet": 2},
			},
		})
	case r.URL.Path == "/problem":
		writeJSON(w, 403, map[string]any{"type": "urn:example:forbidden", "title": "Forbidden", "detail": "this account may not do that"})
	case r.URL.Path == "/jmap/" && r.Method == http.MethodPost:
		f.api(w, r)
	case strings.HasPrefix(r.URL.Path, "/jmap/download/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/jmap/download/"), "/")
		if len(parts) != 3 || parts[0] != "a1" {
			http.NotFound(w, r)
			return
		}
		if body, ok := f.Blobs[parts[1]]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		fmt.Fprintf(w, "blob %s %s", parts[1], r.URL.Query().Get("accept"))
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *Server) api(w http.ResponseWriter, r *http.Request) {
	if f.BusyLeft > 0 {
		f.BusyLeft--
		writeJSON(w, 429, map[string]any{"type": "about:blank", "limit": "maxConcurrentRequests"})
		return
	}
	var req struct {
		Using       []string            `json:"using"`
		MethodCalls [][]json.RawMessage `json:"methodCalls"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.MethodCalls) != 1 {
		writeJSON(w, 400, map[string]any{"type": "urn:ietf:params:jmap:error:notRequest", "detail": "not a JMAP request"})
		return
	}
	var method string
	_ = json.Unmarshal(req.MethodCalls[0][0], &method)
	var args map[string]json.RawMessage
	_ = json.Unmarshal(req.MethodCalls[0][1], &args)
	f.Calls = append(f.Calls, method)
	var account string
	_ = json.Unmarshal(args["accountId"], &account)
	if account != "a1" {
		writeJSON(w, 200, methodResponse("error", map[string]any{"type": "accountNotFound"}))
		return
	}
	result, errType := f.method(method, args)
	if f.DropAfter == method {
		f.DropAfter = ""
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			f.T.Errorf("hijack: %v", err)
			return
		}
		conn.Close()
		return
	}
	if errType != "" {
		writeJSON(w, 200, methodResponse("error", map[string]any{"type": errType, "description": "from the fake"}))
		return
	}
	writeJSON(w, 200, methodResponse(method, result))
}

func methodResponse(name string, result any) map[string]any {
	return map[string]any{"methodResponses": []any{[]any{name, result, "c"}}}
}

func (f *Server) method(method string, args map[string]json.RawMessage) (any, string) {
	switch method {
	case "Mailbox/get":
		var list []map[string]any
		for _, m := range f.sortedMailboxes() {
			var parent any
			if m.ParentID != "" {
				parent = m.ParentID
			}
			var role any
			if m.Role != "" {
				role = m.Role
			}
			total := 0
			for _, e := range f.Emails {
				if e.MailboxIDs[m.ID] {
					total++
				}
			}
			list = append(list, map[string]any{"id": m.ID, "name": m.Name, "parentId": parent, "role": role, "totalEmails": total})
		}
		return map[string]any{"list": list, "state": "s"}, ""
	case "Mailbox/set":
		return f.mailboxSet(args), ""
	case "Email/query":
		var filter struct {
			InMailbox  string `json:"inMailbox"`
			HasKeyword string `json:"hasKeyword"`
		}
		_ = json.Unmarshal(args["filter"], &filter)
		var sorts []struct {
			Property    string `json:"property"`
			IsAscending bool   `json:"isAscending"`
		}
		_ = json.Unmarshal(args["sort"], &sorts)
		// The fake only sorts oldest first, and says so when asked for more.
		if len(sorts) != 1 || sorts[0].Property != "receivedAt" || !sorts[0].IsAscending {
			return nil, "unsupportedSort"
		}
		var position, limit int
		_ = json.Unmarshal(args["position"], &position)
		_ = json.Unmarshal(args["limit"], &limit)
		var ids []string
		for _, e := range f.sortedEmails() {
			if (filter.InMailbox == "" || e.MailboxIDs[filter.InMailbox]) && (filter.HasKeyword == "" || e.Keywords[filter.HasKeyword]) {
				ids = append(ids, e.ID)
			}
		}
		if position > len(ids) {
			position = len(ids)
		}
		ids = ids[position:]
		if limit > 0 && len(ids) > limit {
			ids = ids[:limit]
		}
		return map[string]any{"ids": ids, "position": position}, ""
	case "Email/get":
		var ids []string
		_ = json.Unmarshal(args["ids"], &ids)
		if len(ids) > f.MaxGet {
			return nil, "requestTooLarge"
		}
		var props []string
		_ = json.Unmarshal(args["properties"], &props)
		var fetchHTML bool
		_ = json.Unmarshal(args["fetchHTMLBodyValues"], &fetchHTML)
		var list []map[string]any
		for _, id := range ids {
			if e, ok := f.Emails[id]; ok {
				list = append(list, e.object(props, fetchHTML))
			}
		}
		return map[string]any{"list": list, "state": strconv.Itoa(f.EmailSeq)}, ""
	case "Email/changes":
		var since string
		_ = json.Unmarshal(args["sinceState"], &since)
		var maxChanges int
		_ = json.Unmarshal(args["maxChanges"], &maxChanges)
		n, err := strconv.Atoi(since)
		if err != nil || n > f.EmailSeq {
			return nil, "cannotCalculateChanges"
		}
		var changed []*Email
		for _, e := range f.Emails {
			if e.Changed > n {
				changed = append(changed, e)
			}
		}
		sort.Slice(changed, func(i, j int) bool { return changed[i].Changed < changed[j].Changed })
		// A page ends after maxChanges messages, and its new state is the
		// one of the last message in it, so that the next page goes on there.
		newState, more := f.EmailSeq, false
		if maxChanges > 0 && len(changed) > maxChanges {
			changed, more = changed[:maxChanges], true
			newState = changed[len(changed)-1].Changed
		}
		updated := []string{}
		for _, e := range changed {
			updated = append(updated, e.ID)
		}
		return map[string]any{"oldState": since, "newState": strconv.Itoa(newState), "hasMoreChanges": more, "created": []string{}, "updated": updated, "destroyed": []string{}}, ""
	case "SieveScript/query":
		ids := []string{}
		for _, s := range f.Scripts {
			ids = append(ids, s.ID)
		}
		return map[string]any{"ids": ids}, ""
	case "SieveScript/get":
		var ids []string
		_ = json.Unmarshal(args["ids"], &ids)
		var list []map[string]any
		for _, s := range f.Scripts {
			for _, id := range ids {
				if id == s.ID {
					list = append(list, map[string]any{"id": s.ID, "name": s.Name, "blobId": "script-" + s.ID, "isActive": s.Active})
				}
			}
		}
		return map[string]any{"list": list}, ""
	case "Email/set":
		return f.emailSet(args), ""
	}
	return nil, "unknownMethod"
}

func (f *Server) mailboxSet(args map[string]json.RawMessage) any {
	var create map[string]struct {
		Name     string  `json:"name"`
		ParentID *string `json:"parentId"`
	}
	_ = json.Unmarshal(args["create"], &create)
	created, notCreated := map[string]any{}, map[string]any{}
	for key, c := range create {
		parent := ""
		if c.ParentID != nil {
			parent = *c.ParentID
		}
		dup := false
		for _, m := range f.Mailboxes {
			if m.Name == c.Name && m.ParentID == parent {
				dup = true
			}
		}
		if dup {
			notCreated[key] = map[string]any{"type": "alreadyExists"}
			continue
		}
		f.nextID++
		id := fmt.Sprintf("new%d", f.nextID)
		f.AddMailbox(id, c.Name, parent, "")
		created[key] = map[string]any{"id": id}
	}

	var destroy []string
	_ = json.Unmarshal(args["destroy"], &destroy)
	destroyed, notDestroyed := []string{}, map[string]any{}
	for _, id := range destroy {
		if _, ok := f.Mailboxes[id]; !ok {
			notDestroyed[id] = map[string]any{"type": "notFound"}
			continue
		}
		hasChild, hasMail := false, false
		for _, m := range f.Mailboxes {
			if m.ParentID == id {
				hasChild = true
			}
		}
		for _, e := range f.Emails {
			if e.MailboxIDs[id] {
				hasMail = true
			}
		}
		switch {
		case hasChild:
			notDestroyed[id] = map[string]any{"type": "mailboxHasChild"}
		case hasMail:
			notDestroyed[id] = map[string]any{"type": "mailboxHasEmail"}
		default:
			delete(f.Mailboxes, id)
			destroyed = append(destroyed, id)
		}
	}
	return map[string]any{"created": created, "notCreated": notCreated, "destroyed": destroyed, "notDestroyed": notDestroyed}
}

func (f *Server) emailSet(args map[string]json.RawMessage) any {
	var update map[string]map[string]any
	_ = json.Unmarshal(args["update"], &update)
	updated, notUpdated := map[string]any{}, map[string]any{}
	for id, patch := range update {
		e, ok := f.Emails[id]
		if !ok || f.FailUpdate[id] {
			notUpdated[id] = map[string]any{"type": "notFound"}
			continue
		}
		invalid := ""
		for path := range patch {
			_, key, _ := strings.Cut(path, "/")
			// A patch path is a JSON pointer: a raw "/" in the key would be
			// another level, "~" only starts ~0 or ~1 (RFC 6901).
			if strings.Contains(key, "/") || strings.Contains(strings.NewReplacer("~0", "", "~1", "").Replace(key), "~") {
				invalid = path
			}
		}
		if invalid != "" {
			notUpdated[id] = map[string]any{"type": "invalidPatch", "description": invalid}
			continue
		}
		for path, v := range patch {
			kind, key, _ := strings.Cut(path, "/")
			key = strings.NewReplacer("~1", "/", "~0", "~").Replace(key)
			target := e.MailboxIDs
			if kind == "keywords" {
				target = e.Keywords
			}
			if v == nil {
				delete(target, key)
			} else {
				target[key] = true
			}
		}
		f.EmailSeq++
		e.Changed = f.EmailSeq
		updated[id] = nil
	}
	return map[string]any{"updated": updated, "notUpdated": notUpdated}
}

// object is the Email/get answer for a message: the given properties
// (without any, the ones the tools read before the body fields existed).
func (e *Email) object(props []string, fetchHTML bool) map[string]any {
	all := map[string]any{"id": e.ID, "blobId": "blob-" + e.ID, "mailboxIds": e.MailboxIDs, "keywords": e.Keywords, "receivedAt": e.ReceivedAt}
	if len(props) == 0 {
		return all
	}
	addrs := func(a []Address) any {
		if a == nil {
			return nil
		}
		return a
	}
	all["from"], all["to"], all["subject"] = addrs(e.From), addrs(e.To), e.Subject
	all["messageId"] = nil
	if e.MessageID != "" {
		all["messageId"] = []string{e.MessageID}
	}
	part, value := map[string]any{"partId": "1", "type": "text/plain"}, e.Text
	if e.HTML != "" {
		part, value = map[string]any{"partId": "1", "type": "text/html"}, e.HTML
	}
	all["htmlBody"] = []any{part}
	all["bodyValues"] = map[string]any{}
	if fetchHTML {
		all["bodyValues"] = map[string]any{"1": map[string]any{"value": value, "isTruncated": false}}
	}
	out := map[string]any{"id": e.ID}
	for _, p := range props {
		if v, ok := all[p]; ok {
			out[p] = v
		}
	}
	return out
}

func (f *Server) sortedMailboxes() []*Mailbox {
	out := make([]*Mailbox, 0, len(f.Mailboxes))
	for _, m := range f.Mailboxes {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (f *Server) sortedEmails() []*Email {
	out := make([]*Email, 0, len(f.Emails))
	for _, e := range f.Emails {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ReceivedAt != out[j].ReceivedAt {
			return out[i].ReceivedAt < out[j].ReceivedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}
