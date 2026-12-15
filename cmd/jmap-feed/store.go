package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tioan/jmap-core/internal/oidc"
)

// Newsletter is one feed: which mail goes into it and what happens to that
// mail afterwards.
type Newsletter struct {
	ID string `json:"id"`
	// Token is the secret part of the feed URL.
	Token   string    `json:"token"`
	Title   string    `json:"title"`
	Match   Match     `json:"match"`
	Action  Action    `json:"action"`
	Created time.Time `json:"created"`
}

// Match says which mail belongs to a newsletter.
type Match struct {
	// Kind is "from" (the sender's address), "domain" (the sender's domain
	// or a subdomain of it), "tag" (the +tag of a recipient address) or
	// "folder" (a subfolder of the newsletter folder).
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// Action is what happens to a mail once it is in the feed.
type Action struct {
	// Kind is "keep" (nothing), "read" (mark it read) or "move" (to
	// Folder).
	Kind   string `json:"kind"`
	Folder string `json:"folder,omitempty"`
}

var matchKinds = []string{"from", "domain", "tag", "folder"}
var actionKinds = []string{"keep", "read", "move"}

// normalise checks a newsletter as it comes from the form and brings its
// values into the stored form.
func (n *Newsletter) normalise() error {
	n.Title = strings.TrimSpace(n.Title)
	n.Match.Value = strings.TrimSpace(n.Match.Value)
	n.Action.Folder = strings.Trim(strings.TrimSpace(n.Action.Folder), "/")
	if n.Title == "" || len(n.Title) > 200 {
		return errors.New("the title is required (at most 200 characters)")
	}
	if !slices.Contains(matchKinds, n.Match.Kind) {
		return errors.New("choose what the mail is matched by")
	}
	v := n.Match.Value
	if v == "" || len(v) > 254 || strings.ContainsAny(v, "\r\n\t") {
		return errors.New("the match value is required")
	}
	switch n.Match.Kind {
	case "from":
		if !strings.Contains(v, "@") || strings.ContainsAny(v, " <>") {
			return errors.New("a sender is an address such as news@example.org")
		}
		n.Match.Value = strings.ToLower(v)
	case "domain":
		v = strings.TrimPrefix(strings.ToLower(v), "@")
		if !strings.Contains(v, ".") || strings.ContainsAny(v, " @/") {
			return errors.New("a domain is a name such as example.org")
		}
		n.Match.Value = v
	case "tag":
		if strings.ContainsAny(v, " @+") {
			return errors.New("a tag is the part after + in the address, without + and @")
		}
		n.Match.Value = strings.ToLower(v)
	case "folder":
		n.Match.Value = strings.Trim(v, "/")
	}
	if !slices.Contains(actionKinds, n.Action.Kind) {
		return errors.New("choose what happens to the mail")
	}
	if n.Action.Kind == "move" {
		if n.Action.Folder == "" || len(n.Action.Folder) > 254 {
			return errors.New("moving needs a folder")
		}
		for _, part := range strings.Split(n.Action.Folder, "/") {
			if part == "" || strings.TrimSpace(part) != part {
				return errors.New("a folder name has no empty parts and no spaces around a name")
			}
		}
		if n.Match.Kind == "folder" {
			return errors.New("a newsletter matched by its folder stays in that folder")
		}
	} else {
		n.Action.Folder = ""
	}
	return nil
}

// store keeps the newsletters of all accounts in one JSON file, written
// atomically with mode 0600 at every change.
type store struct {
	path string

	mu   sync.Mutex
	data storeData
}

type storeData struct {
	Version int `json:"version"`
	// Accounts by mail account (its user).
	Accounts map[string][]*Newsletter `json:"accounts"`
}

func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &store{path: filepath.Join(dir, "newsletters.json"), data: storeData{Version: 1, Accounts: map[string][]*Newsletter{}}}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.data); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	if s.data.Version != 1 {
		return nil, fmt.Errorf("%s: unknown version %d", s.path, s.data.Version)
	}
	if s.data.Accounts == nil {
		s.data.Accounts = map[string][]*Newsletter{}
	}
	return s, nil
}

func (s *store) saveLocked() error {
	data, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".newsletters-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// list is a copy of an account's newsletters, in order.
func (s *store) list(account string) []Newsletter {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Newsletter
	for _, n := range s.data.Accounts[account] {
		out = append(out, *n)
	}
	return out
}

// get is one newsletter of an account.
func (s *store) get(account, id string) (Newsletter, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.data.Accounts[account] {
		if n.ID == id {
			return *n, true
		}
	}
	return Newsletter{}, false
}

// byFeed finds a newsletter by its feed id and token, for the feed
// endpoint. The token is compared in constant time; a wrong one and an
// unknown id give the same answer.
func (s *store) byFeed(id, token string) (account string, n Newsletter, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for acc, list := range s.data.Accounts {
		for _, x := range list {
			if x.ID == id {
				if subtle.ConstantTimeCompare([]byte(token), []byte(x.Token)) == 1 {
					return acc, *x, true
				}
				return "", Newsletter{}, false
			}
		}
	}
	return "", Newsletter{}, false
}

// add stores a new newsletter with a fresh id and token.
func (s *store) add(account string, n Newsletter, now time.Time) (Newsletter, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data.Accounts[account]) >= 500 {
		return Newsletter{}, errors.New("an account has at most 500 newsletters")
	}
	n.ID = oidc.Random(9)
	n.Token = oidc.Random(32)
	n.Created = now.UTC()
	s.data.Accounts[account] = append(s.data.Accounts[account], &n)
	if err := s.saveLocked(); err != nil {
		s.data.Accounts[account] = s.data.Accounts[account][:len(s.data.Accounts[account])-1]
		return Newsletter{}, err
	}
	return n, nil
}

// update changes title, match and action of a newsletter.
func (s *store) update(account string, n Newsletter) error {
	return s.change(account, n.ID, func(x *Newsletter) { x.Title, x.Match, x.Action = n.Title, n.Match, n.Action })
}

// rotate gives a newsletter a new token; the old feed URL stops working.
func (s *store) rotate(account, id string) error {
	return s.change(account, id, func(x *Newsletter) { x.Token = oidc.Random(32) })
}

func (s *store) change(account, id string, f func(*Newsletter)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.data.Accounts[account] {
		if x.ID == id {
			old := *x
			f(x)
			if err := s.saveLocked(); err != nil {
				*x = old
				return err
			}
			return nil
		}
	}
	return errNotFound
}

func (s *store) remove(account, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.data.Accounts[account]
	for i, x := range list {
		if x.ID == id {
			s.data.Accounts[account] = slices.Delete(slices.Clone(list), i, i+1)
			if err := s.saveLocked(); err != nil {
				s.data.Accounts[account] = list
				return err
			}
			return nil
		}
	}
	return errNotFound
}

var errNotFound = errors.New("no such newsletter")
