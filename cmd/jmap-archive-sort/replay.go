package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/textproto"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// The replay protocol (see the README): the program runs an account's Sieve
// script on stored messages with a Sieve interpreter and says what the script
// would do with each. One JSON object per line goes in; one JSON answer per
// message comes out.

// replaySetup is the first line sent: the account's scripts and the folders
// it has.
type replaySetup struct {
	User      string            `json:"user"`
	Active    string            `json:"active"`
	Scripts   map[string]string `json:"scripts"`
	Globals   map[string]string `json:"globals"`
	Mailboxes []string          `json:"mailboxes"`
}

// action is one thing a script does with a message.
type action struct {
	// Type is keep, fileinto, discard, reject, redirect, vacation or notify.
	Type       string   `json:"type"`
	Folder     string   `json:"folder"`
	Create     bool     `json:"create"`
	MailboxID  string   `json:"mailbox_id"`
	SpecialUse string   `json:"special_use"`
	Flags      []string `json:"flags"`
}

// answer is the replay's reply for one message.
type answer struct {
	Message string   `json:"message"`
	Actions []action `json:"actions"`
	// Error is set when the script could not run on the message.
	Error string `json:"error"`
}

// replay is a running sieve-replay for one account.
type replay struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

// startReplay starts the program and sends the setup. When ctx ends (SIGTERM
// of the tool, say) the program is killed, so a replay that hangs cannot keep
// the tool from stopping: the pipe closes and a pending read returns.
func startReplay(ctx context.Context, command string, stderr io.Writer, setup replaySetup) (*replay, error) {
	cmd := exec.CommandContext(ctx, command)
	// Wait returns even when something else still holds the pipes open.
	cmd.WaitDelay = 5 * time.Second
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start %s: %w", command, err)
	}
	r := &replay{cmd: cmd, in: in, out: bufio.NewReader(out)}
	if err := r.send(map[string]any{"setup": setup}, nil); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

func (r *replay) send(obj any, raw []byte) error {
	line, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	buf := append(line, '\n')
	if len(raw) > 0 {
		buf = append(append(buf, raw...), '\n')
	}
	if _, err := r.in.Write(buf); err != nil {
		return fmt.Errorf("sieve-replay: %w", err)
	}
	return nil
}

// addMailbox tells the replay about a folder that an earlier `:create` of
// this run would make.
func (r *replay) addMailbox(path string) error {
	return r.send(map[string]string{"add_mailbox": path}, nil)
}

// run asks what the script does with a message.
func (r *replay) run(id string, raw []byte, sender, to string) (answer, error) {
	msg := map[string]any{"message": id, "size": len(raw), "from": nilIfEmpty(sender), "to": nilIfEmpty(to)}
	if err := r.send(msg, raw); err != nil {
		return answer{}, err
	}
	line, err := r.out.ReadBytes('\n')
	if err != nil {
		return answer{}, fmt.Errorf("sieve-replay ended: %w", err)
	}
	var a answer
	if err := json.Unmarshal(line, &a); err != nil {
		return answer{}, fmt.Errorf("sieve-replay answered with something that is not JSON: %w", err)
	}
	return a, nil
}

// nilIfEmpty is JSON null for an empty string.
func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *replay) close() {
	r.in.Close()
	_ = r.cmd.Wait()
}

var receivedFor = regexp.MustCompile(`(?i)\bfor\s+<?([^\s<>;]+@[^\s<>;]+?)>?\s*;`)

// envelope is (from, to) as the server most likely saw them, from the
// headers of the stored message: To from the topmost Delivered-To, else the
// first `Received: ... for <addr>`; From from Return-Path. The envelope is
// not stored, so this is the nearest guess; to is empty when there is none.
func envelope(raw []byte) (sender, to string) {
	// A message saved from a mailbox file starts with a "From " line, which
	// is no header.
	if bytes.HasPrefix(raw, []byte("From ")) {
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			raw = raw[i+1:]
		}
	}
	// ReadMIMEHeader stops at the first malformed line and returns what it
	// has read, which is what a lenient parse needs here.
	h, _ := textproto.NewReader(bufio.NewReader(bytes.NewReader(raw))).ReadMIMEHeader()
	if d := h.Values("Delivered-To"); len(d) > 0 {
		to = strings.Trim(strings.TrimSpace(d[0]), "<>")
	} else {
		for _, rec := range h.Values("Received") {
			if m := receivedFor.FindStringSubmatch(strings.Join(strings.Fields(rec), " ")); m != nil {
				to = m[1]
				break
			}
		}
	}
	sender = strings.Trim(strings.TrimSpace(h.Get("Return-Path")), "<>")
	return sender, to
}
