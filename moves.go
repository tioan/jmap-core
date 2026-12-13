package jmapcore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
)

// Move changes where a message is and which keywords it has.
type Move struct {
	// Email is the message id.
	Email string
	// Remove are the mailboxes the message leaves, id to path (the path is
	// for the log).
	Remove map[string]string
	// Add are the paths of the folders the message joins; a folder that does
	// not exist is made. A path has no spaces around its names.
	Add []string
	// Keep are the mailboxes the message is in and stays in, id to path, that
	// a revert must still find it in: without this, a message that leaves one
	// mailbox for none new (it was in the target already) has no trace of
	// where it belongs, and a revert would undo a later move of the user.
	// Nothing is changed in them. Optional.
	Keep map[string]string
	// Keywords are set on the message. List only keywords the message does
	// not have yet: a revert removes every keyword the move set, so one the
	// message had before would be gone after it.
	Keywords []string
	// RemoveKeywords are taken off the message. List only keywords the
	// message has: a revert sets them again. A keyword in both lists is an
	// error.
	RemoveKeywords []string
}

// moveEntry is a log line of a move; the field names are the log format
// (see the package documentation).
type moveEntry struct {
	Account string            `json:"account"`
	Email   string            `json:"email"`
	Removed map[string]string `json:"removed"`
	Added   map[string]string `json:"added"`
	// Kept is absent from older logs, which stay valid.
	Kept     map[string]string `json:"kept,omitempty"`
	Keywords []string          `json:"keywords,omitempty"`
	// KeywordsRemoved is absent from older logs, which stay valid.
	KeywordsRemoved []string `json:"keywordsRemoved,omitempty"`
}

// folderEntry is the log line of a folder a run made.
type folderEntry struct {
	Account       string `json:"account"`
	CreatedFolder string `json:"created_folder"`
	ID            string `json:"id"`
}

// Log is an append-only move log. Every line is on disk before Write returns.
type Log struct {
	f *os.File
}

// OpenLog opens a log file for appending, creating it with mode 0600: it
// names folders and message ids.
func OpenLog(path string) (*Log, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &Log{f: f}, nil
}

// Write appends one JSON line and syncs the file.
func (l *Log) Write(entry any) error {
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if _, err := l.f.Write(append(line, '\n')); err != nil {
		return err
	}
	return l.f.Sync()
}

// Close closes the file.
func (l *Log) Close() error { return l.f.Close() }

// Failure is a move the server refused.
type Failure struct {
	Email  string
	Reason string
}

// ApplyResult is what ApplyMoves did.
type ApplyResult struct {
	Done     int
	Failed   int
	Failures []Failure
}

// ApplyOptions configure ApplyMoves.
type ApplyOptions struct {
	// Account is written to every log line (the address of the account).
	Account string
	// Log gets one line per move and per folder made, before the next move.
	// nil: no log (a dry run needs none; a real run should have one).
	Log *Log
	// Progress is called after every move that worked, with the number done.
	Progress func(done, total int)
}

// ApplyMoves carries out the moves one by one. A move the server refuses is
// counted and reported in the result, the run goes on; a request that fails
// (network, server error) stops it and returns the error with what was done
// so far.
func ApplyMoves(ctx context.Context, c *Client, f *Folders, moves []Move, o ApplyOptions) (ApplyResult, error) {
	var res ApplyResult
	// A plan that contradicts itself is refused before the first change.
	for _, m := range moves {
		for _, k := range m.Keywords {
			if slices.Contains(m.RemoveKeywords, k) {
				return res, fmt.Errorf("move of %s: keyword %q is both set and removed", m.Email, k)
			}
		}
	}
	for _, m := range moves {
		add := map[string]string{}
		for _, path := range m.Add {
			id, ok := f.ByPath(path)
			if !ok {
				var created []string
				var err error
				id, created, err = f.CreatePath(ctx, path)
				if err != nil {
					return res, err
				}
				if o.Log != nil {
					for _, name := range created {
						made, _ := f.ByPath(name)
						if err := o.Log.Write(folderEntry{Account: o.Account, CreatedFolder: name, ID: made}); err != nil {
							return res, err
						}
					}
				}
			}
			add[id] = path
		}
		patch := map[string]any{}
		for id := range add {
			patch["mailboxIds/"+Pointer(id)] = true
		}
		for id := range m.Remove {
			patch["mailboxIds/"+Pointer(id)] = nil
		}
		for _, k := range m.Keywords {
			patch["keywords/"+Pointer(k)] = true
		}
		for _, k := range m.RemoveKeywords {
			patch["keywords/"+Pointer(k)] = nil
		}
		failure, err := emailUpdate(ctx, c, m.Email, patch)
		if err != nil {
			return res, err
		}
		if failure != "" {
			res.Failed++
			res.Failures = append(res.Failures, Failure{Email: m.Email, Reason: failure})
			continue
		}
		if o.Log != nil {
			removed := m.Remove
			if removed == nil {
				removed = map[string]string{}
			}
			if err := o.Log.Write(moveEntry{
				Account: o.Account, Email: m.Email, Removed: removed, Added: add, Kept: m.Keep,
				Keywords: m.Keywords, KeywordsRemoved: m.RemoveKeywords,
			}); err != nil {
				return res, err
			}
		}
		res.Done++
		if o.Progress != nil {
			o.Progress(res.Done, len(moves))
		}
	}
	return res, nil
}

// emailUpdate patches one message; a refusal by the server is returned as
// text, anything else as an error.
func emailUpdate(ctx context.Context, c *Client, id string, patch map[string]any) (string, error) {
	r, err := Invoke[struct {
		NotUpdated map[string]json.RawMessage `json:"notUpdated"`
	}](ctx, c, CapMail, "Email/set", map[string]any{"update": map[string]any{id: patch}})
	if err != nil {
		return "", err
	}
	if why, ok := r.NotUpdated[id]; ok {
		return string(why), nil
	}
	return "", nil
}

// ErrExpect is returned by CheckExpect when the plan has another size than
// the caller expected.
var ErrExpect = errors.New("the plan does not have the expected size")

// CheckExpect is the brake of a real run: it fails unless the plan has
// exactly the number of changes the caller saw in a dry run. A negative
// expected disables the brake.
func CheckExpect(planned, expected int) error {
	if expected >= 0 && planned != expected {
		return fmt.Errorf("%w: the plan has %d changes, expected %d: nothing changed", ErrExpect, planned, expected)
	}
	return nil
}

// RevertResult is what RevertMoves did.
type RevertResult struct {
	Done   int
	Failed int
	// Failures lists the messages the server refused to put back.
	Failures []Failure
	// Skipped lists the messages that were left as they are, with the reason:
	// they were deleted, or are no longer in the folders the logged move put
	// them in or kept them in, so someone moved them on since and a revert must not undo that.
	Skipped []Failure
	// CreatedFolders are the folders the logged run made; they stay.
	CreatedFolders []string
}

// RevertMoves puts every message of the account's lines in a log back, newest
// move first: it leaves the mailboxes the move added, joins the ones it
// removed, drops the keywords it set and sets again the ones it removed.
// Lines of other accounts and lines that are not moves are skipped. A line
// that is not valid JSON stops the revert before anything is changed.
//
// A message that is gone, or no longer in every mailbox the move added or kept, is
// left alone and reported in Skipped: whoever moved it on since (the user
// filing or archiving it) decided after the logged run, and a revert would
// undo that. Keep a log to one run, so that what it reverts is one run.
func RevertMoves(ctx context.Context, c *Client, account, logPath string) (RevertResult, error) {
	var res RevertResult
	fh, err := os.Open(logPath)
	if err != nil {
		return res, err
	}
	defer fh.Close()
	type line struct {
		Account         string            `json:"account"`
		Email           string            `json:"email"`
		Removed         map[string]string `json:"removed"`
		Added           map[string]string `json:"added"`
		Kept            map[string]string `json:"kept"`
		Keywords        []string          `json:"keywords"`
		KeywordsRemoved []string          `json:"keywordsRemoved"`
		CreatedFolder   string            `json:"created_folder"`
	}
	var entries []line
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		text := sc.Bytes()
		if len(text) == 0 {
			continue
		}
		var e line
		if err := json.Unmarshal(text, &e); err != nil {
			return res, fmt.Errorf("%s line %d: %w", logPath, n, err)
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return res, err
	}
	for _, e := range entries {
		if e.Account == account && e.CreatedFolder != "" {
			res.CreatedFolders = append(res.CreatedFolders, e.CreatedFolder)
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Account != account || e.Email == "" {
			continue
		}
		why, err := movedSince(ctx, c, e.Email, e.Added, e.Kept)
		if err != nil {
			return res, err
		}
		if why != "" {
			res.Skipped = append(res.Skipped, Failure{Email: e.Email, Reason: why})
			continue
		}
		patch := map[string]any{}
		for id := range e.Added {
			patch["mailboxIds/"+Pointer(id)] = nil
		}
		for id := range e.Removed {
			patch["mailboxIds/"+Pointer(id)] = true
		}
		for _, k := range e.Keywords {
			patch["keywords/"+Pointer(k)] = nil
		}
		for _, k := range e.KeywordsRemoved {
			patch["keywords/"+Pointer(k)] = true
		}
		failure, err := emailUpdate(ctx, c, e.Email, patch)
		if err != nil {
			return res, err
		}
		if failure != "" {
			res.Failed++
			res.Failures = append(res.Failures, Failure{Email: e.Email, Reason: failure})
			continue
		}
		res.Done++
	}
	return res, nil
}

// movedSince says why a logged move must not be reverted: the message is gone
// or has left a mailbox the move put it in or kept it in. Empty when it is still where the
// move left it.
func movedSince(ctx context.Context, c *Client, email string, added, kept map[string]string) (string, error) {
	want := map[string]string{}
	for id, path := range kept {
		want[id] = path
	}
	for id, path := range added {
		want[id] = path
	}
	r, err := Invoke[struct {
		List []struct {
			ID         string          `json:"id"`
			MailboxIDs map[string]bool `json:"mailboxIds"`
		} `json:"list"`
	}](ctx, c, CapMail, "Email/get", map[string]any{"ids": []string{email}, "properties": []string{"mailboxIds"}})
	if err != nil {
		return "", err
	}
	if len(r.List) == 0 {
		return "the message is gone", nil
	}
	for _, id := range sortedKeys(want) {
		if !r.List[0].MailboxIDs[id] {
			return fmt.Sprintf("no longer in %s, moved on since", want[id]), nil
		}
	}
	return "", nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
