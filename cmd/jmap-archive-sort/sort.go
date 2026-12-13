package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	jmapcore "github.com/tioan/jmap-core"
)

// archiveRoot is the archive folder of an account: the mailbox with the
// archive role, else a top-level folder named Archive (compared as Stalwart
// compares names: trimmed, without case). Some servers do not set the role on
// any mailbox; the name is what such an account has. False if there is
// neither.
func archiveRoot(f *jmapcore.Folders) (string, bool) {
	if id, ok := f.ByRole("archive"); ok {
		return id, true
	}
	for _, id := range f.IDs() {
		m, _ := f.Mailbox(id)
		if m.ParentID == "" && jmapcore.FoldStalwart(m.Name) == "archive" {
			return id, true
		}
	}
	return "", false
}

// cleanPath trims the spaces around each name of a path, as Stalwart does
// when it makes the folders of a `:create`. False if a name is then empty.
func cleanPath(path string) (string, bool) {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
		if parts[i] == "" {
			return "", false
		}
	}
	return strings.Join(parts, "/"), true
}

// note is something about a message that the sort counts or acts on: a
// folder a `:create` makes, a flag it would set, an action it does not do.
type note struct{ Kind, Value string }

// targets are the folder paths one message's actions file it into, and the
// notes about them. created holds the folders an earlier `:create` of this
// run makes (folded path to path); this call adds to it.
func targets(actions []action, f *jmapcore.Folders, inbox string, created map[string]string) (paths []string, notes []note) {
	keep := false
	add := func(p string) {
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	for _, a := range actions {
		switch a.Type {
		case "keep":
			keep = true
		case "fileinto":
			path := ""
			if _, ok := f.Mailbox(a.MailboxID); ok && a.MailboxID != "" {
				path = f.Path(a.MailboxID)
			} else if a.SpecialUse != "" {
				if id, ok := f.ByRole(strings.ToLower(strings.TrimLeft(a.SpecialUse, `\`))); ok {
					path = f.Path(id)
				}
			}
			if path == "" {
				key := jmapcore.FoldStalwart(a.Folder)
				if id, ok := f.ByPath(a.Folder); ok {
					path = f.Path(id)
				} else if p, ok := created[key]; ok {
					path = p
				} else if p, valid := cleanPath(a.Folder); a.Create && valid {
					path = p
					created[key] = p
					notes = append(notes, note{"create", p})
				} else {
					// Stalwart files into the Inbox when the folder is
					// missing and not to be made (and a name it could not
					// make is no better).
					path = inbox
					notes = append(notes, note{"missing folder", a.Folder})
				}
			}
			add(path)
			for _, flag := range a.Flags {
				notes = append(notes, note{"flag", flag})
			}
		default:
			notes = append(notes, note{"not done", a.Type})
		}
	}
	if keep && !slices.Contains(paths, inbox) {
		paths = append(paths, inbox)
	}
	return paths, notes
}

// sortReport is what one account's archive sort found and did.
type sortReport struct {
	User string
	// Candidates are the messages in the archive folder that changed since
	// the last run (all of them, on a first run).
	Candidates int
	// Planned are the moves a rule asks for.
	Planned int
	Moved   int
	// Failed are moves the server refused.
	Failed int
	// Errors are messages the replay could not run.
	Errors int
	// Archived is how many messages the archive folder holds after the run;
	// archivedKnown is false when it could not be counted.
	Archived      int
	archivedKnown bool
	// Skipped is why the account has nothing to sort.
	Skipped string
	// Created are the folders a rule's `:create` makes.
	Created []string
	// Notes count the flags and actions that are not carried out.
	Notes map[string]int
	// NoEnvelope counts messages without a recipient in their headers.
	NoEnvelope int
	// Moves is the plan.
	Moves []jmapcore.Move
	// NewState is the Email state to remember if the run went well.
	NewState string
	// Err is what stopped the account.
	Err error

	root string
}

// changesPerCall is how many changed messages one Email/changes may name.
// A variable, so that a test can make the server page.
var changesPerCall = 5000

// emailChanges are the ids of messages created or updated since a state, and
// the new state. A server that no longer has the state answers
// cannotCalculateChanges, which the caller handles.
func emailChanges(ctx context.Context, c *jmapcore.Client, since string) ([]string, string, error) {
	var ids []string
	state := since
	for {
		r, err := jmapcore.Invoke[struct {
			Created        []string `json:"created"`
			Updated        []string `json:"updated"`
			NewState       string   `json:"newState"`
			HasMoreChanges bool     `json:"hasMoreChanges"`
		}](ctx, c, jmapcore.CapMail, "Email/changes", map[string]any{"sinceState": state, "maxChanges": changesPerCall})
		if err != nil {
			return nil, "", err
		}
		for _, id := range append(r.Created, r.Updated...) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		state = r.NewState
		if !r.HasMoreChanges {
			return ids, state, nil
		}
	}
}

// archived are the archive folder's messages that are to be looked at: the
// ones in it among the changed ids, and the Email state to remember. Without
// a state, or when the server lost it, the whole folder.
func archived(ctx context.Context, c *jmapcore.Client, root, since string) (ids []string, newState string, err error) {
	if since != "" {
		ids, newState, err = emailChanges(ctx, c, since)
		var me *jmapcore.MethodError
		switch {
		case err == nil:
		case errors.As(err, &me) && me.Type == "cannotCalculateChanges":
			newState = ""
		default:
			return nil, "", err
		}
	}
	if newState == "" {
		// Before the scan: whatever changes from here on is the next run's.
		r, err := jmapcore.Invoke[struct {
			State string `json:"state"`
		}](ctx, c, jmapcore.CapMail, "Email/get", map[string]any{"ids": []string{}, "properties": []string{"id"}})
		if err != nil {
			return nil, "", err
		}
		newState = r.State
		ids, err = c.Query(ctx, map[string]any{"inMailbox": root})
		if err != nil {
			return nil, "", err
		}
	}
	list, err := c.GetAll(ctx, jmapcore.CapMail, "Email/get", ids, []string{"mailboxIds"})
	if err != nil {
		return nil, "", err
	}
	var here []string
	for _, e := range list {
		if boxes, _ := e["mailboxIds"].(map[string]any); boxes[root] == true {
			here = append(here, e["id"].(string))
		}
	}
	return here, newState, nil
}

// sorter is what the archive sort of one run needs.
type sorter struct {
	replayCmd string
	globals   map[string]string
	stderr    io.Writer
	progress  func(user, what string, n, total int)
}

// planAccount replays every rule on what was archived since the last run
// and returns the moves of the messages a rule files elsewhere. A message
// that the rules keep (or file into the Inbox) stays archived. It changes
// nothing on the server.
func (s *sorter) planAccount(ctx context.Context, c *jmapcore.Client, f *jmapcore.Folders, user, since string) (*sortReport, error) {
	rep := &sortReport{User: user, Notes: map[string]int{}}
	root, ok := archiveRoot(f)
	if !ok {
		rep.Skipped = "no archive folder"
		// Nothing to count: the folder holds no message.
		rep.archivedKnown = true
		return rep, nil
	}
	inbox, ok := f.ByRole("inbox")
	if !ok {
		return nil, errors.New("the account has no Inbox")
	}
	inboxPath, rootPath := f.Path(inbox), f.Path(root)

	ids, newState, err := archived(ctx, c, root, since)
	if err != nil {
		return nil, err
	}
	rep.NewState = newState
	rep.Candidates = len(ids)
	if len(ids) > 0 {
		if err := s.replayAll(ctx, c, f, rep, ids, root, rootPath, inboxPath); err != nil {
			return nil, err
		}
	}
	rep.root = root
	return rep, nil
}

// countMessages is how many messages a folder holds.
func countMessages(ctx context.Context, c *jmapcore.Client, mailbox string) (int, error) {
	mb, err := jmapcore.Invoke[struct {
		List []struct {
			TotalEmails int `json:"totalEmails"`
		} `json:"list"`
	}](ctx, c, jmapcore.CapMail, "Mailbox/get", map[string]any{"ids": []string{mailbox}, "properties": []string{"totalEmails"}})
	if err != nil || len(mb.List) == 0 {
		return 0, err
	}
	return mb.List[0].TotalEmails, nil
}

// replayAll runs the account's active Sieve script on the messages.
func (s *sorter) replayAll(ctx context.Context, c *jmapcore.Client, f *jmapcore.Folders, rep *sortReport, ids []string, root, rootPath, inboxPath string) error {
	q, err := jmapcore.Invoke[struct {
		IDs []string `json:"ids"`
	}](ctx, c, jmapcore.CapSieve, "SieveScript/query", map[string]any{})
	if err != nil {
		return err
	}
	scripts, err := c.GetAll(ctx, jmapcore.CapSieve, "SieveScript/get", q.IDs, []string{"name", "blobId", "isActive"})
	if err != nil {
		return err
	}
	active := ""
	texts := map[string]string{}
	for _, sc := range scripts {
		name, _ := sc["name"].(string)
		blob, _ := sc["blobId"].(string)
		if on, _ := sc["isActive"].(bool); on && active == "" {
			active = name
		}
		data, err := c.Download(ctx, jmapcore.CapSieve, blob)
		if err != nil {
			return err
		}
		texts[name] = string(data)
	}
	if active == "" {
		rep.Skipped = "no active Sieve script"
		return nil
	}

	r, err := startReplay(ctx, s.replayCmd, s.stderr, replaySetup{
		User: rep.User, Active: active, Scripts: texts, Globals: s.globals, Mailboxes: pathsOf(f),
	})
	if err != nil {
		return err
	}
	defer r.close()

	emails, err := c.GetAll(ctx, jmapcore.CapMail, "Email/get", ids, []string{"blobId", "mailboxIds", "receivedAt"})
	if err != nil {
		return err
	}
	slices.SortStableFunc(emails, func(a, b map[string]any) int {
		x, _ := a["receivedAt"].(string)
		y, _ := b["receivedAt"].(string)
		return strings.Compare(x, y)
	})
	created := map[string]string{}
	for n, e := range emails {
		s.progress(rep.User, "read", n+1, len(emails))
		id, _ := e["id"].(string)
		blob, _ := e["blobId"].(string)
		raw, err := c.Download(ctx, jmapcore.CapMail, blob)
		if err != nil {
			return err
		}
		sender, to := envelope(raw)
		if to == "" {
			rep.NoEnvelope++
		}
		ans, err := r.run(id, raw, sender, to)
		if err != nil {
			return err
		}
		if ans.Error != "" {
			rep.Errors++
			continue
		}
		paths, notes := targets(ans.Actions, f, inboxPath, created)
		for _, nt := range notes {
			if nt.Kind == "create" {
				rep.Created = append(rep.Created, nt.Value)
				if err := r.addMailbox(nt.Value); err != nil {
					return err
				}
			} else {
				rep.Notes[nt.Kind+": "+nt.Value]++
			}
		}
		// What leaves the archive folder and what joins a folder the
		// message is not in yet. A message the rules keep (or file into the
		// Inbox) stays where it is, archived.
		var add []string
		for _, p := range paths {
			if p != rootPath {
				add = append(add, p)
			}
		}
		moved := len(add) > 0 && !(len(paths) == 1 && paths[0] == inboxPath)
		if !moved {
			continue
		}
		// A rule that files into the archive folder itself leaves the
		// message in it.
		remove := map[string]string{}
		if !slices.Contains(paths, rootPath) {
			remove[root] = rootPath
		}
		rep.Moves = append(rep.Moves, jmapcore.Move{Email: id, Remove: remove, Add: add})
	}
	rep.Planned = len(rep.Moves)
	return nil
}

func pathsOf(f *jmapcore.Folders) []string {
	ids := f.IDs()
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = f.Path(id)
	}
	return out
}

// describe is a plan line for --list.
func describe(m jmapcore.Move) string {
	var from []string
	for _, p := range m.Remove {
		from = append(from, p)
	}
	slices.Sort(from)
	return fmt.Sprintf("%s: %s -> %s", m.Email, strings.Join(from, " + "), strings.Join(m.Add, " + "))
}
