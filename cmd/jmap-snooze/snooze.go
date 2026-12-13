package main

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	jmapcore "github.com/tioan/jmap-core"
)

// The snooze contract, shared with the Bulwark plugin that sets it.
//
// A message is snoozed by moving it into the snooze folder and giving it a
// keyword that carries the time it comes back: the keyword prefix, the date
// as YYYYMMDD, the letter t and the time as HHMM, all in UTC and lower case
// (JMAP keywords are case-insensitive and Stalwart lower-cases them):
// "snooze-20261220t0900" is the 20th of December 2026, 09:00 UTC. The keyword
// has no "$" in front: that namespace belongs to IANA.
//
// For mail programs without the plugin, a folder named YYYY-MM-DD directly
// below the snooze folder does the same: everything in it comes back at the
// configured hour of that date in the configured time zone.

// dueKeyword is the keyword that snoozes a message until t.
func dueKeyword(prefix string, t time.Time) string {
	u := t.UTC()
	return strings.ToLower(prefix) + u.Format("20060102") + "t" + u.Format("1504")
}

// parseDueKeyword reads the time out of a snooze keyword; false for any
// other keyword. The comparison ignores case.
func parseDueKeyword(prefix, keyword string) (time.Time, bool) {
	k, p := strings.ToLower(keyword), strings.ToLower(prefix)
	if !strings.HasPrefix(k, p) {
		return time.Time{}, false
	}
	rest := k[len(p):]
	if len(rest) != len("20261220t0900") || rest[8] != 't' {
		return time.Time{}, false
	}
	digits := rest[:8] + rest[9:]
	for _, r := range digits {
		if r < '0' || r > '9' {
			return time.Time{}, false
		}
	}
	t, err := time.ParseInLocation("200601021504", digits, time.UTC)
	return t, err == nil
}

var dateFolderName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// dateFolderDue is when the mail in a date folder comes back: the hour of
// that date in loc. False if the name is not a date.
func dateFolderDue(name string, loc *time.Location, hour int) (time.Time, bool) {
	if !dateFolderName.MatchString(name) {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation("2006-01-02", name, loc)
	if err != nil {
		return time.Time{}, false
	}
	return time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, loc), true
}

// settings are the options of one run, from the config file.
type settings struct {
	Folder           string
	KeywordPrefix    string
	Location         *time.Location
	DateFolderHour   int
	PruneDateFolders bool
	CreateFolder     bool
	Fold             jmapcore.FoldFunc
}

// folderToPrune is an empty date folder of a day that is over.
type folderToPrune struct {
	ID   string
	Path string
}

// plan is what a run would do for one account.
type plan struct {
	// Moves are the messages that are due.
	Moves []jmapcore.Move
	// Waiting are the snoozed messages that are not due yet.
	Waiting int
	// Unscheduled are the messages in the snooze folder without a due time:
	// no valid keyword, or in a subfolder that is not a date folder. They are
	// left alone.
	Unscheduled int
	// Prune are the date folders to remove.
	Prune []folderToPrune
	// Skipped is why the account has nothing to do (no snooze folder).
	Skipped string
	// MakeFolder says the snooze folder is missing and is to be made.
	MakeFolder bool
}

// planAccount looks at the snooze folder of an account and decides what comes
// back at now. It changes nothing.
func planAccount(ctx context.Context, c *jmapcore.Client, f *jmapcore.Folders, s settings, now time.Time) (*plan, error) {
	p := &plan{}
	root, ok := f.ByPath(s.Folder)
	if !ok {
		// Nothing can be snoozed without the folder; with createFolder the
		// run makes it, so a mail program or the plugin can move mail there.
		if s.CreateFolder {
			p.MakeFolder = true
		} else {
			p.Skipped = fmt.Sprintf("no folder %q", s.Folder)
		}
		return p, nil
	}
	inbox, ok := f.ByRole("inbox")
	if !ok {
		return nil, fmt.Errorf("the account has no Inbox")
	}
	inboxPath := f.Path(inbox)

	tree := f.Subtree(root)
	dateDue := map[string]time.Time{}
	for id := range tree {
		m, _ := f.Mailbox(id)
		if id != root && m.ParentID == root {
			if due, ok := dateFolderDue(m.Name, s.Location, s.DateFolderHour); ok {
				dateDue[id] = due
			}
		}
	}

	// Mailboxes in path order, so that a message in two of them is judged
	// the same way on every run.
	var order []string
	for _, id := range f.IDs() {
		if tree[id] {
			order = append(order, id)
		}
	}

	handled := map[string]bool{}
	for _, id := range order {
		ids, err := c.Query(ctx, map[string]any{"inMailbox": id})
		if err != nil {
			return nil, err
		}
		var fresh []string
		for _, e := range ids {
			if !handled[e] {
				handled[e] = true
				fresh = append(fresh, e)
			}
		}
		emails, err := c.GetAll(ctx, jmapcore.CapMail, "Email/get", fresh, []string{"mailboxIds", "keywords"})
		if err != nil {
			return nil, err
		}
		for _, e := range emails {
			keywords := keys(e["keywords"])
			var due time.Time
			scheduled := false
			if id == root {
				// The latest keyword counts: a message snoozed again keeps
				// the later time if a program left the old keyword on it.
				for _, k := range keywords {
					if t, ok := parseDueKeyword(s.KeywordPrefix, k); ok && (!scheduled || t.After(due)) {
						due, scheduled = t, true
					}
				}
			} else if d, ok := dateDue[id]; ok {
				due, scheduled = d, true
			}
			if !scheduled {
				p.Unscheduled++
				continue
			}
			if now.Before(due) {
				p.Waiting++
				continue
			}
			boxes := keys(e["mailboxIds"])
			move := jmapcore.Move{Email: fmt.Sprint(e["id"]), Remove: map[string]string{}}
			inInbox := false
			for _, b := range boxes {
				switch {
				case b == inbox:
					inInbox = true
				case tree[b]:
					move.Remove[b] = f.Path(b)
				}
			}
			if inInbox {
				// Already there: nothing to add, but a revert must find it
				// there, or an archiving after the run would be undone.
				move.Keep = map[string]string{inbox: inboxPath}
			} else {
				move.Add = []string{inboxPath}
			}
			// Unread again, and the due time off: only what is there.
			for _, k := range keywords {
				if k == "$seen" {
					move.RemoveKeywords = append(move.RemoveKeywords, k)
				} else if _, ok := parseDueKeyword(s.KeywordPrefix, k); ok {
					move.RemoveKeywords = append(move.RemoveKeywords, k)
				}
			}
			slices.Sort(move.RemoveKeywords)
			p.Moves = append(p.Moves, move)
		}
	}

	// A date folder of a day that is over holds only mail that is due, which
	// this run moves out; so it is empty afterwards unless a move fails or a
	// message arrives meanwhile, and then the server refuses to remove it
	// (the removal never takes messages with it, see pruneFolders).
	if s.PruneDateFolders {
		today := now.In(s.Location)
		start := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, s.Location)
		for id, due := range dateDue {
			day := due.In(s.Location)
			over := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, s.Location).Before(start)
			if over && len(f.Subtree(id)) == 1 {
				p.Prune = append(p.Prune, folderToPrune{ID: id, Path: f.Path(id)})
			}
		}
		slices.SortFunc(p.Prune, func(a, b folderToPrune) int { return strings.Compare(a.Path, b.Path) })
	}
	return p, nil
}

// keys is the sorted keys of a JSON object decoded into a map; nil for
// anything else.
func keys(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(m))
	for k, on := range m {
		if b, isBool := on.(bool); isBool && b {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
