package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	jmapcore "github.com/tioan/jmap-core"
	"github.com/tioan/jmap-core/internal/fakejmap"
)

// stubEnv makes the test binary act as sieve-replay: a few rules on the
// subject of a message instead of a Sieve interpreter.
const stubEnv = "JMAP_ARCHIVE_SORT_TEST_REPLAY"

// hangEnv makes the stub read nothing and never answer, like a hung program.
const hangEnv = "JMAP_ARCHIVE_SORT_TEST_HANG"

func TestMain(m *testing.M) {
	if os.Getenv(stubEnv) != "" {
		stubReplay(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

// stubReplay speaks the sieve-replay protocol. Rules, by subject:
//
//	"invoice ..."  fileinto "Invoices"
//	"new ..."      fileinto :create "New / Sub"  (the same folder again once made)
//	"both ..."     keep and fileinto "Invoices"
//	"archive ..."  fileinto "Archive" (the folder it is in)
//	"drop ..."     discard
//	"broken ..."   an error answer
//	otherwise      keep
func stubReplay(in io.Reader, out io.Writer) {
	if os.Getenv(hangEnv) != "" {
		time.Sleep(time.Hour)
	}
	rd := bufio.NewReader(in)
	mailboxes := map[string]bool{}
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			Setup *struct {
				Mailboxes []string `json:"mailboxes"`
			} `json:"setup"`
			AddMailbox string  `json:"add_mailbox"`
			Message    string  `json:"message"`
			Size       int     `json:"size"`
			From       *string `json:"from"`
			To         *string `json:"to"`
		}
		if json.Unmarshal(line, &req) != nil {
			return
		}
		switch {
		case req.Setup != nil:
			for _, p := range req.Setup.Mailboxes {
				mailboxes[strings.ToLower(p)] = true
			}
		case req.AddMailbox != "":
			mailboxes[strings.ToLower(req.AddMailbox)] = true
		case req.Message != "":
			raw := make([]byte, req.Size+1)
			if _, err := io.ReadFull(rd, raw); err != nil {
				return
			}
			subject := ""
			for _, l := range strings.Split(string(raw), "\n") {
				if s, ok := strings.CutPrefix(l, "Subject: "); ok {
					subject = strings.TrimSpace(s)
				}
			}
			ans := map[string]any{"message": req.Message}
			var actions []map[string]any
			switch strings.Fields(subject + " x")[0] {
			case "invoice":
				actions = []map[string]any{{"type": "fileinto", "folder": "Invoices"}}
			case "new":
				actions = []map[string]any{{"type": "fileinto", "folder": " New / Sub ", "create": !mailboxes["new/sub"]}}
			case "both":
				actions = []map[string]any{{"type": "keep"}, {"type": "fileinto", "folder": "Invoices"}}
			case "archive":
				actions = []map[string]any{{"type": "fileinto", "folder": "Archive"}}
			case "drop":
				actions = []map[string]any{{"type": "discard"}}
			case "broken":
				ans["error"] = "script failed"
			default:
				actions = []map[string]any{{"type": "keep"}}
			}
			ans["actions"] = actions
			data, _ := json.Marshal(ans)
			out.Write(append(data, '\n'))
		}
	}
}

type env struct {
	t    *testing.T
	f    *fakejmap.Server
	dir  string
	cfg  string
	now  time.Time
	out  safeBuffer
	errb safeBuffer
}

// safeBuffer is a buffer that the copier goroutine of a child's standard
// error and the run itself may write to.
type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *safeBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

var testNow = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

// newEnv is a fake account with an Inbox, an archive folder (with the
// archive role unless noRole) and a folder Invoices, an active Sieve script
// and the stub as sieve-replay.
func newEnv(t *testing.T, noRole bool, extra map[string]any) *env {
	t.Helper()
	t.Setenv(stubEnv, "1")
	e := &env{t: t, f: fakejmap.New(t), dir: t.TempDir(), now: testNow}
	e.f.AddMailbox("inbox", "Inbox", "", "inbox")
	role := "archive"
	if noRole {
		role = ""
	}
	e.f.AddMailbox("arch", "Archive", "", role)
	e.f.AddMailbox("inv", "Invoices", "", "")
	e.f.Scripts = []fakejmap.Script{{ID: "s1", Name: "rules", Active: true}}
	e.f.Blobs["script-s1"] = "require \"fileinto\"; # test"
	pw := filepath.Join(e.dir, "pw")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"url":      "https://" + fakejmap.PublicHost,
		"apiBase":  e.f.URL,
		"accounts": []map[string]any{{"user": "a@example.org", "passwordFile": pw}},
		"replay":   os.Args[0],
	}
	for k, v := range extra {
		cfg[k] = v
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.cfg = filepath.Join(e.dir, "config.json")
	if err := os.WriteFile(e.cfg, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return e
}

// mail adds a message with a subject to a mailbox.
func (e *env) mail(id, subject string, mailboxes ...string) {
	e.f.Mu.Lock()
	defer e.f.Mu.Unlock()
	e.f.AddEmail(id, "2026-12-01T00:00:"+id, mailboxes...)
	e.f.Blobs["blob-"+id] = "Delivered-To: a@example.org\r\nSubject: " + subject + "\r\n\r\nbody\r\n"
}

// archive is what a mail program does: the message leaves the Inbox for the
// archive folder.
func (e *env) archive(id string) {
	e.f.Mu.Lock()
	defer e.f.Mu.Unlock()
	m := e.f.Emails[id]
	m.MailboxIDs = map[string]bool{"arch": true}
	e.f.EmailSeq++
	m.Changed = e.f.EmailSeq
}

func (e *env) run(args ...string) int {
	e.out.Reset()
	e.errb.Reset()
	a := app{now: func() time.Time { return e.now }, stdout: &e.out, stderr: &e.errb}
	return a.run(context.Background(), append([]string{"--config", e.cfg}, args...))
}

func (e *env) apply(args ...string) int {
	return e.run(append([]string{"--apply", "--log-dir", e.dir}, args...)...)
}

func (e *env) where(id string) []string { return e.f.Where(id) }

func (e *env) calls(method string) int { return e.f.CallCount(method) }

func (e *env) state() state {
	e.t.Helper()
	var st state
	data, err := os.ReadFile(filepath.Join(e.dir, "archive-sort-state.json"))
	if err != nil {
		e.t.Fatal(err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		e.t.Fatal(err)
	}
	return st
}

func TestFirstRunScansTheWholeArchiveAndMovesWhatARuleFilesElsewhere(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 17", "arch")
	e.mail("m2", "hello", "arch")
	e.mail("m3", "invoice 18", "inbox") // not archived: not touched
	if rc := e.run(); rc != 0 {
		t.Fatalf("dry run exit %d: %s%s", rc, e.out.String(), e.errb.String())
	}
	if !strings.Contains(e.out.String(), "2 archived, 1 to sort, 0 moved, 0 failed") || !strings.Contains(e.out.String(), "dry run") {
		t.Errorf("dry run report = %q", e.out.String())
	}
	if !reflect.DeepEqual(e.where("m1"), []string{"arch"}) {
		t.Errorf("a dry run moved m1: %v", e.where("m1"))
	}
	if _, err := os.Stat(filepath.Join(e.dir, "archive-sort-state.json")); err == nil {
		t.Error("a dry run kept a state")
	}
	if rc := e.apply(); rc != 0 {
		t.Fatalf("apply exit %d: %s%s", rc, e.out.String(), e.errb.String())
	}
	if !strings.Contains(e.out.String(), "2 archived, 1 to sort, 1 moved, 0 failed") {
		t.Errorf("report = %q", e.out.String())
	}
	if got := e.where("m1"); !reflect.DeepEqual(got, []string{"inv"}) {
		t.Errorf("m1 is in %v, want Invoices", got)
	}
	if got := e.where("m2"); !reflect.DeepEqual(got, []string{"arch"}) {
		t.Errorf("m2 (kept) is in %v, want to stay archived", got)
	}
	if got := e.where("m3"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("m3 (in the Inbox) is in %v", got)
	}
	if e.state().Accounts["a@example.org"].EmailState == "" {
		t.Error("no Email state kept")
	}
	if e.calls("Email/changes") != 0 {
		t.Error("the first run asked for changes")
	}
}

func TestLaterRunReadsOnlyWhatChangedAndIsQuietWithNothingNew(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "hello", "arch")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	e.mail("m2", "invoice 1", "inbox")
	e.mail("m3", "hello", "inbox")
	e.archive("m2")
	e.archive("m3")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d: %s", rc, e.errb.String())
	}
	if !strings.Contains(e.out.String(), "2 archived, 1 to sort, 1 moved") {
		t.Errorf("the second run read %q, not the 2 changed messages", e.out.String())
	}
	if e.calls("Email/changes") == 0 {
		t.Error("the second run did not use Email/changes")
	}
	if !reflect.DeepEqual(e.where("m2"), []string{"inv"}) || !reflect.DeepEqual(e.where("m3"), []string{"arch"}) {
		t.Errorf("m2 %v m3 %v", e.where("m2"), e.where("m3"))
	}
	if rc := e.apply(); rc != 0 || e.out.String() != "" {
		t.Errorf("a run with nothing new: exit %d, output %q", rc, e.out.String())
	}
}

func TestLostStateScansTheWholeFolderOnce(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "hello", "arch")
	e.apply()
	st := e.state()
	st.Accounts["a@example.org"].EmailState = "lost"
	data, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(e.dir, "archive-sort-state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if rc := e.apply(); rc != 0 || !strings.Contains(e.out.String(), "1 archived, 0 to sort, 0 moved") {
		t.Errorf("exit %d, output %q", rc, e.out.String())
	}
	if e.state().Accounts["a@example.org"].EmailState == "lost" {
		t.Error("the lost state stayed")
	}
}

// The archive folder of an account without the archive role is the
// top-level folder named Archive.
func TestFallsBackToTheTopLevelFolderNamedArchive(t *testing.T) {
	e := newEnv(t, true, nil)
	// A subfolder of that name is not it.
	e.f.AddMailbox("deep", "Archive", "inv", "")
	e.mail("m1", "invoice 17", "arch")
	e.mail("m2", "invoice 18", "deep")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d: %s%s", rc, e.out.String(), e.errb.String())
	}
	if got := e.where("m1"); !reflect.DeepEqual(got, []string{"inv"}) {
		t.Errorf("m1 is in %v, want Invoices", got)
	}
	if got := e.where("m2"); !reflect.DeepEqual(got, []string{"deep"}) {
		t.Errorf("m2 in a folder below Invoices was touched: %v", got)
	}
}

func TestFallbackNameIsComparedLikeStalwart(t *testing.T) {
	e := newEnv(t, true, nil)
	e.f.Mailboxes["arch"].Name = " archive "
	e.mail("m1", "invoice 17", "arch")
	if rc := e.apply(); rc != 0 || !reflect.DeepEqual(e.where("m1"), []string{"inv"}) {
		t.Errorf("exit %d, m1 in %v", rc, e.where("m1"))
	}
}

func TestRoleWinsOverTheName(t *testing.T) {
	e := newEnv(t, false, nil)
	e.f.AddMailbox("real", "Old mail", "", "archive")
	e.f.Mailboxes["arch"].Role = ""
	e.mail("m1", "invoice 17", "real")
	e.mail("m2", "invoice 18", "arch")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	if !reflect.DeepEqual(e.where("m1"), []string{"inv"}) || !reflect.DeepEqual(e.where("m2"), []string{"arch"}) {
		t.Errorf("m1 %v m2 %v: the role folder is the archive", e.where("m1"), e.where("m2"))
	}
}

func TestAccountWithoutArchiveFolderIsQuiet(t *testing.T) {
	e := newEnv(t, false, nil)
	delete(e.f.Mailboxes, "arch")
	if rc := e.apply(); rc != 0 || e.out.String() != "" {
		t.Errorf("exit %d, output %q", rc, e.out.String())
	}
	if e.calls("Email/query")+e.calls("Email/changes") != 0 {
		t.Error("looked for messages without an archive folder")
	}
}

func TestCreateMakesTheFolderOnceAndLogsIt(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "new 1", "arch")
	e.mail("m2", "new 2", "arch")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d: %s%s", rc, e.out.String(), e.errb.String())
	}
	id := e.f.MailboxByPath("New/Sub")
	if id == "" {
		t.Fatal("folder New/Sub was not made (names are trimmed)")
	}
	if !reflect.DeepEqual(e.where("m1"), []string{id}) || !reflect.DeepEqual(e.where("m2"), []string{id}) {
		t.Errorf("m1 %v m2 %v, want both in %s", e.where("m1"), e.where("m2"), id)
	}
	log := readLog(t, e)
	made := 0
	for _, l := range log {
		if l["created_folder"] != nil {
			made++
		}
	}
	if made != 2 { // New and New/Sub
		t.Errorf("%d created_folder lines, want 2: %v", made, log)
	}
}

func TestKeepAndFileintoStaysAndJoins(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "both 1", "arch")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	// keep is the Inbox, fileinto Invoices: the message leaves the archive.
	if got := e.where("m1"); !reflect.DeepEqual(got, []string{"inbox", "inv"}) {
		t.Errorf("m1 is in %v", got)
	}
}

func TestFileintoTheArchiveFolderItselfKeepsTheMessage(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "archive 1", "arch")
	if rc := e.apply(); rc != 0 || !reflect.DeepEqual(e.where("m1"), []string{"arch"}) {
		t.Errorf("exit %d, m1 in %v", rc, e.where("m1"))
	}
	if e.calls("Email/set") != 0 {
		t.Error("a message that stays was written")
	}
}

func TestDiscardAndReplayErrors(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "drop 1", "arch")
	e.mail("m2", "broken 1", "arch")
	if rc := e.apply("--metrics", "-"); rc != 0 {
		t.Fatalf("exit %d: %s", rc, e.errb.String())
	}
	if !reflect.DeepEqual(e.where("m1"), []string{"arch"}) || !reflect.DeepEqual(e.where("m2"), []string{"arch"}) {
		t.Error("a discard or an error moved a message")
	}
	if !strings.Contains(e.out.String(), `jmap_archive_sort_errors_total{account="a@example.org"} 1`) {
		t.Errorf("metrics: %s", e.out.String())
	}
}

func TestNoActiveScriptSortsNothing(t *testing.T) {
	e := newEnv(t, false, nil)
	e.f.Scripts[0].Active = false
	e.mail("m1", "invoice 1", "arch")
	if rc := e.apply(); rc != 0 || !reflect.DeepEqual(e.where("m1"), []string{"arch"}) {
		t.Errorf("exit %d, m1 in %v", rc, e.where("m1"))
	}
}

func TestRefusedMoveKeepsTheStateSoTheNextRunTriesAgain(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 1", "arch")
	e.f.FailUpdate["m1"] = true
	if rc := e.apply(); rc != 1 {
		t.Fatalf("exit %d, want 1", rc)
	}
	if e.state().Accounts["a@example.org"] != nil && e.state().Accounts["a@example.org"].EmailState != "" {
		t.Error("the state moved on over a refused move")
	}
	if e.state().Totals["a@example.org"].Failed != 1 {
		t.Error("the failure was not counted")
	}
	delete(e.f.FailUpdate, "m1")
	if rc := e.apply(); rc != 0 || !reflect.DeepEqual(e.where("m1"), []string{"inv"}) {
		t.Errorf("exit %d, m1 in %v", rc, e.where("m1"))
	}
}

func TestOneAccountFailingDoesNotStopTheOthers(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 1", "arch")
	var cfg map[string]any
	data, _ := os.ReadFile(e.cfg)
	_ = json.Unmarshal(data, &cfg)
	bad := filepath.Join(e.dir, "pw2")
	os.WriteFile(bad, []byte("wrong\n"), 0o600)
	cfg["accounts"] = []map[string]any{
		{"user": "b@example.org", "passwordFile": bad},
		{"user": "a@example.org", "passwordFile": filepath.Join(e.dir, "pw")},
	}
	data, _ = json.Marshal(cfg)
	os.WriteFile(e.cfg, data, 0o600)
	e.f.RejectAuth[jmapcore.BasicAuth("b@example.org", "wrong")] = true
	rc := e.apply("--metrics", "-")
	if rc != 1 {
		t.Fatalf("exit %d, want 1: %s", rc, e.errb.String())
	}
	if !reflect.DeepEqual(e.where("m1"), []string{"inv"}) {
		t.Errorf("the good account was not served: %v", e.where("m1"))
	}
	if !strings.Contains(e.errb.String(), "== b@example.org: error") {
		t.Errorf("no error line for the failing account: %q", e.errb.String())
	}
	if !strings.Contains(e.out.String(), "jmap_archive_sort_last_success_timestamp_seconds 0") {
		t.Errorf("the heartbeat moved although an account failed:\n%s", e.out.String())
	}
}

func TestMetrics(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 1", "arch")
	e.mail("m2", "hello", "arch")
	prom := filepath.Join(e.dir, "out.prom")
	if rc := e.apply("--metrics", prom, "--metrics-prefix", "test_archive_sort_"); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	data, err := os.ReadFile(prom)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"test_archive_sort_last_success_timestamp_seconds " + strconv.FormatInt(testNow.Unix(), 10),
		`test_archive_sort_moved_total{account="a@example.org"} 1`,
		`test_archive_sort_failed_total{account="a@example.org"} 0`,
		`test_archive_sort_errors_total{account="a@example.org"} 0`,
		`test_archive_sort_archived_messages{account="a@example.org"} 1`,
	}
	for _, w := range want {
		if !strings.Contains(string(data), w+"\n") {
			t.Errorf("missing %q in\n%s", w, data)
		}
	}
	// A second run adds to the counters.
	e.mail("m3", "invoice 2", "inbox")
	e.archive("m3")
	e.apply("--metrics", prom, "--metrics-prefix", "test_archive_sort_")
	data, _ = os.ReadFile(prom)
	if !strings.Contains(string(data), `moved_total{account="a@example.org"} 2`+"\n") {
		t.Errorf("counters did not accumulate:\n%s", data)
	}
}

func TestStateFileOfAnEarlierVersionIsTakenOver(t *testing.T) {
	e := newEnv(t, false, nil)
	// A state written by an earlier version is taken over.
	py := `{"accounts": {"a@example.org": {"emailState": "0"}}, "totals": {"a@example.org": {"moved": 5, "failed": 1, "errors": 2}}}`
	if err := os.WriteFile(filepath.Join(e.dir, "archive-sort-state.json"), []byte(py), 0o600); err != nil {
		t.Fatal(err)
	}
	e.mail("m1", "invoice 1", "arch")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d: %s", rc, e.errb.String())
	}
	st := e.state()
	if st.Totals["a@example.org"].Moved != 6 || st.Totals["a@example.org"].Failed != 1 || st.Totals["a@example.org"].Errors != 2 {
		t.Errorf("totals = %+v", *st.Totals["a@example.org"])
	}
	var raw map[string]any
	data, _ := os.ReadFile(filepath.Join(e.dir, "archive-sort-state.json"))
	_ = json.Unmarshal(data, &raw)
	if _, ok := raw["accounts"].(map[string]any)["a@example.org"].(map[string]any)["emailState"]; !ok {
		t.Errorf("state = %s", data)
	}
}

func TestLogFormatAndRevert(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 1", "arch")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	logPath := filepath.Join(e.dir, "archive-sort-20261220T100000Z.jsonl")
	log := readLog(t, e)
	if len(log) != 1 || log[0]["email"] != "m1" || log[0]["account"] != "a@example.org" {
		t.Fatalf("log = %v", log)
	}
	removed, _ := log[0]["removed"].(map[string]any)
	added, _ := log[0]["added"].(map[string]any)
	if removed["arch"] != "Archive" || added["inv"] != "Invoices" {
		t.Errorf("removed %v added %v: ids to paths expected", removed, added)
	}
	if rc := e.run("--revert", logPath); rc != 0 || !strings.Contains(e.out.String(), "1 reverted") {
		t.Fatalf("revert exit %d: %s%s", rc, e.out.String(), e.errb.String())
	}
	if !reflect.DeepEqual(e.where("m1"), []string{"arch"}) {
		t.Errorf("m1 is in %v after the revert", e.where("m1"))
	}
}

// A log holds one run, so that a revert puts back that run and not a month.
func TestEveryRunThatMovesHasALogOfItsOwn(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 1", "arch")
	e.apply()
	e.now = e.now.Add(time.Minute)
	e.apply() // nothing new: no log
	e.now = e.now.Add(time.Minute)
	e.mail("m2", "invoice 2", "inbox")
	e.archive("m2")
	e.apply()
	logs, _ := filepath.Glob(filepath.Join(e.dir, "archive-sort-*.jsonl"))
	want := []string{
		filepath.Join(e.dir, "archive-sort-20261220T100000Z.jsonl"),
		filepath.Join(e.dir, "archive-sort-20261220T100200Z.jsonl"),
	}
	if !reflect.DeepEqual(logs, want) {
		t.Fatalf("logs = %v, want %v", logs, want)
	}
	// Reverting the first run leaves the second one alone.
	if rc := e.run("--revert", want[0]); rc != 0 {
		t.Fatalf("revert exit %d: %s", rc, e.errb.String())
	}
	if !reflect.DeepEqual(e.where("m1"), []string{"arch"}) || !reflect.DeepEqual(e.where("m2"), []string{"inv"}) {
		t.Errorf("m1 %v m2 %v", e.where("m1"), e.where("m2"))
	}
}

// The heartbeat says every account was served: a run for one account
// (--account) must not set it.
func TestHeartbeatIsNotSetByARunForSomeAccountsOnly(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "hello", "arch")
	if rc := e.apply("--account", "a@example.org"); rc != 0 {
		t.Fatalf("exit %d: %s", rc, e.errb.String())
	}
	if got := e.state().LastSuccess; got != 0 {
		t.Errorf("a run for some accounts set the heartbeat: %d", got)
	}
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	if got := e.state().LastSuccess; got != testNow.Unix() {
		t.Errorf("heartbeat = %d, want %d", got, testNow.Unix())
	}
}

// Email/changes comes in pages when many messages changed.
func TestChangesInSeveralPages(t *testing.T) {
	old := changesPerCall
	changesPerCall = 2
	t.Cleanup(func() { changesPerCall = old })
	e := newEnv(t, false, nil)
	e.mail("m0", "hello", "arch")
	e.apply()
	for _, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		e.mail(id, "invoice "+id, "inbox")
		e.archive(id)
	}
	before := e.calls("Email/changes")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d: %s", rc, e.errb.String())
	}
	if pages := e.calls("Email/changes") - before; pages != 3 {
		t.Errorf("%d Email/changes calls, want 3 pages of at most 2", pages)
	}
	for _, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		if got := e.where(id); !reflect.DeepEqual(got, []string{"inv"}) {
			t.Errorf("%s is in %v, want Invoices (a page was lost)", id, got)
		}
	}
}

// Messages the replay cannot run are counted once, not at every retry of a
// run whose move was refused.
func TestReplayErrorsAreCountedOnceWhenARunIsRepeated(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 1", "arch")
	e.mail("m2", "broken 1", "arch")
	e.f.FailUpdate["m1"] = true
	for i := 0; i < 2; i++ {
		if rc := e.apply(); rc != 1 {
			t.Fatalf("exit %d, want 1", rc)
		}
	}
	if got := e.state().Totals["a@example.org"].Errors; got != 0 {
		t.Errorf("errors = %d while the run is not done", got)
	}
	delete(e.f.FailUpdate, "m1")
	if rc := e.apply(); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	if got := e.state().Totals["a@example.org"].Errors; got != 1 {
		t.Errorf("errors = %d, want 1", got)
	}
}

func TestListPrintsThePlan(t *testing.T) {
	e := newEnv(t, false, nil)
	e.mail("m1", "invoice 1", "arch")
	if rc := e.run("--list"); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	if !strings.Contains(e.out.String(), "a@example.org: m1: Archive -> Invoices") {
		t.Errorf("output = %q", e.out.String())
	}
}

func TestUsageErrors(t *testing.T) {
	e := newEnv(t, false, nil)
	for _, args := range [][]string{
		{"--metrics", "-"},
		{"--apply", "--revert", "x"},
		{"--account", "nobody@example.org"},
		{"--global", "nofile"},
	} {
		if rc := e.run(args...); rc != 2 {
			t.Errorf("%v: exit %d, want 2", args, rc)
		}
	}
	a := app{now: time.Now, stdout: &e.out, stderr: &e.errb}
	if rc := a.run(context.Background(), nil); rc != 2 {
		t.Errorf("no --config: exit %d", rc)
	}
}

func TestEnvelope(t *testing.T) {
	cases := []struct {
		name, raw, from, to string
	}{
		{"delivered-to wins", "Delivered-To: <x@example.org>\r\nDelivered-To: y@example.org\r\nReceived: from a by b for <z@example.org>; Mon\r\nReturn-Path: <s@example.net>\r\n\r\n", "s@example.net", "x@example.org"},
		{"received for", "Received: from a\r\n by b with ESMTP\r\n for <z@example.org>; Mon, 1 Jan 2026\r\n\r\n", "", "z@example.org"},
		{"none", "Subject: x\r\n\r\nbody", "", ""},
		{"mbox From line is no header", "From s@example.net Mon Dec 1 00:00:00 2026\r\nDelivered-To: x@example.org\r\nReturn-Path: <s@example.net>\r\n\r\n", "s@example.net", "x@example.org"},
		{"malformed header line stops the parse", "Delivered-To: x@example.org\r\nnot a header\r\nReturn-Path: <s@example.net>\r\n\r\n", "", "x@example.org"},
	}
	for _, c := range cases {
		from, to := envelope([]byte(c.raw))
		if from != c.from || to != c.to {
			t.Errorf("%s: envelope = (%q, %q), want (%q, %q)", c.name, from, to, c.from, c.to)
		}
	}
}

func TestTargets(t *testing.T) {
	f := folders(t)
	created := map[string]string{}
	paths, notes := targets([]action{
		{Type: "fileinto", Folder: "invoices", Flags: []string{`\Seen`}},
		{Type: "fileinto", Folder: "Nowhere"},
		{Type: "fileinto", Folder: "Fresh / One", Create: true},
		{Type: "fileinto", Folder: "fresh/one"},
		{Type: "fileinto", Folder: "x//y", Create: true},
		{Type: "fileinto", SpecialUse: `\Archive`, Folder: "whatever"},
		{Type: "fileinto", MailboxID: "inv", Folder: "whatever"},
		{Type: "redirect"},
		{Type: "keep"},
	}, f, "Inbox", created)
	want := []string{"Invoices", "Inbox", "Fresh/One", "Archive"}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}
	kinds := map[string]int{}
	for _, n := range notes {
		kinds[n.Kind]++
	}
	if kinds["create"] != 1 || kinds["flag"] != 1 || kinds["not done"] != 1 || kinds["missing folder"] != 2 {
		t.Errorf("notes = %v", notes)
	}
}

func folders(t *testing.T) *jmapcore.Folders {
	t.Helper()
	fs := fakejmap.New(t)
	fs.AddMailbox("inbox", "Inbox", "", "inbox")
	fs.AddMailbox("arch", "Archive", "", "archive")
	fs.AddMailbox("inv", "Invoices", "", "")
	c, err := jmapcore.New(context.Background(), jmapcore.Options{URL: "https://" + fakejmap.PublicHost, APIBase: fs.URL, Auth: "Basic dGVzdDp0ZXN0"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := jmapcore.LoadFolders(context.Background(), c, jmapcore.FoldStalwart)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func readLog(t *testing.T, e *env) []map[string]any {
	t.Helper()
	logs, _ := filepath.Glob(filepath.Join(e.dir, "archive-sort-*.jsonl"))
	if len(logs) != 1 {
		t.Fatalf("%d move logs, want 1: %v", len(logs), logs)
	}
	data, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, m)
	}
	return out
}

func TestEndedContextStopsAReplayThatHangs(t *testing.T) {
	t.Setenv(stubEnv, "1")
	t.Setenv(hangEnv, "1")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	r, err := startReplay(ctx, os.Args[0], io.Discard, replaySetup{User: "a@example.org"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.run("m1", []byte("Subject: x\n"), "", "")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a hung replay answered")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read of a hung replay was not stopped when the context ended")
	}
	r.close()
}
