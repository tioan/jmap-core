package jmapcore

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// FoldFunc turns a folder path into the key paths are compared by.
type FoldFunc func(path string) string

// FoldExact compares paths as they are. This is the default: RFC 8621 does
// not say that folder names match without case.
func FoldExact(path string) string { return path }

// FoldStalwart is Stalwart's comparison of mailbox paths: per component,
// trimmed, without case (crates/email/src/cache/mailbox.rs). Use it for
// a Stalwart server, so that a tool and the server agree on which folder a
// name means.
func FoldStalwart(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(p))
	}
	return strings.Join(parts, "/")
}

// Mailbox is a folder of an account.
type Mailbox struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parentId"`
	Role     string `json:"role"`
}

// Folders are the mailboxes of an account, by id, path and role. The paths
// join the names from the top-level folder down with "/".
type Folders struct {
	client *Client
	fold   FoldFunc
	byID   map[string]Mailbox
	paths  map[string]string
	byFold map[string]string
	byRole map[string]string
}

// LoadFolders reads the mailboxes of the client's account. fold may be nil
// (FoldExact).
func LoadFolders(ctx context.Context, c *Client, fold FoldFunc) (*Folders, error) {
	if fold == nil {
		fold = FoldExact
	}
	f := &Folders{client: c, fold: fold}
	if err := f.Reload(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

// Reload reads the mailboxes again.
func (f *Folders) Reload(ctx context.Context) error {
	r, err := Invoke[struct {
		List []Mailbox `json:"list"`
	}](ctx, f.client, CapMail, "Mailbox/get", map[string]any{
		"ids":        nil,
		"properties": []string{"name", "parentId", "role"},
	})
	if err != nil {
		return err
	}
	f.byID = make(map[string]Mailbox, len(r.List))
	for _, m := range r.List {
		f.byID[m.ID] = m
	}
	f.paths = make(map[string]string, len(f.byID))
	f.byFold = make(map[string]string, len(f.byID))
	f.byRole = map[string]string{}
	for id, m := range f.byID {
		p := f.buildPath(id)
		f.paths[id] = p
		f.byFold[f.fold(p)] = id
		if m.Role != "" {
			f.byRole[m.Role] = id
		}
	}
	return nil
}

func (f *Folders) buildPath(id string) string {
	var parts []string
	seen := map[string]bool{}
	for id != "" && !seen[id] {
		seen[id] = true
		m, ok := f.byID[id]
		if !ok {
			break
		}
		parts = append(parts, m.Name)
		id = m.ParentID
	}
	slices.Reverse(parts)
	return strings.Join(parts, "/")
}

// IDs are the ids of all mailboxes, sorted by path.
func (f *Folders) IDs() []string {
	ids := make([]string, 0, len(f.byID))
	for id := range f.byID {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(f.paths[a], f.paths[b]) })
	return ids
}

// Mailbox is the mailbox with an id.
func (f *Folders) Mailbox(id string) (Mailbox, bool) {
	m, ok := f.byID[id]
	return m, ok
}

// Path is the path of a mailbox id; empty if there is no such mailbox.
func (f *Folders) Path(id string) string { return f.paths[id] }

// ByPath is the id of the mailbox a path names, compared with the fold
// function of the Folders.
func (f *Folders) ByPath(path string) (string, bool) {
	id, ok := f.byFold[f.fold(path)]
	return id, ok
}

// ByRole is the id of the mailbox with a role ("inbox", "archive", ...).
func (f *Folders) ByRole(role string) (string, bool) {
	id, ok := f.byRole[role]
	return id, ok
}

// Subtree is root and every mailbox below it.
func (f *Folders) Subtree(root string) map[string]bool {
	children := map[string][]string{}
	for id, m := range f.byID {
		children[m.ParentID] = append(children[m.ParentID], id)
	}
	out := map[string]bool{root: true}
	stack := []string{root}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, child := range children[id] {
			if !out[child] {
				out[child] = true
				stack = append(stack, child)
			}
		}
	}
	return out
}

// CreatePath returns the id of path, making the folders that are missing,
// one level at a time. A created folder is reported in created, parent first.
// Names are taken as they are: one with spaces around it is an error, since
// ByPath would not find it again.
func (f *Folders) CreatePath(ctx context.Context, path string) (id string, created []string, err error) {
	var built []string
	parent := ""
	for _, name := range strings.Split(path, "/") {
		if strings.TrimSpace(name) == "" {
			return "", created, fmt.Errorf("folder path %q has an empty name", path)
		}
		// Names are used as they are: one that was trimmed here would not be
		// found by ByPath with the path the caller gave.
		if name != strings.TrimSpace(name) {
			return "", created, fmt.Errorf("folder path %q: the name %q has spaces around it", path, name)
		}
		built = append(built, name)
		if existing, ok := f.ByPath(strings.Join(built, "/")); ok {
			parent = existing
			continue
		}
		var parentID any
		if parent != "" {
			parentID = parent
		}
		r, err := Invoke[struct {
			Created    map[string]Mailbox        `json:"created"`
			NotCreated map[string]map[string]any `json:"notCreated"`
		}](ctx, f.client, CapMail, "Mailbox/set", map[string]any{
			"create": map[string]any{"new": map[string]any{"name": name, "parentId": parentID}},
		})
		if err != nil {
			// The server may have made the folder and the answer got lost
			// (the client does not send a create twice): look again before
			// giving up. Whether this run made it is not known, so it is not
			// listed in created.
			if rerr := f.Reload(ctx); rerr == nil {
				if existing, ok := f.ByPath(strings.Join(built, "/")); ok {
					parent = existing
					continue
				}
			}
			return "", created, err
		}
		made, ok := r.Created["new"]
		if !ok || made.ID == "" {
			return "", created, fmt.Errorf("folder %q not created: %v", path, r.NotCreated["new"])
		}
		parent = made.ID
		created = append(created, strings.Join(built, "/"))
		if err := f.Reload(ctx); err != nil {
			return "", created, err
		}
	}
	return parent, created, nil
}
