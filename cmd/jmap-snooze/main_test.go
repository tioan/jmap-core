package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	jmapcore "github.com/tioan/jmap-core"
	"github.com/tioan/jmap-core/internal/fakejmap"
)

// env is a fake server with a snooze folder, a config for it and a clock.
type env struct {
	t    *testing.T
	f    *fakejmap.Server
	dir  string
	cfg  string
	now  time.Time
	out  bytes.Buffer
	errb bytes.Buffer
}

// 10:00 UTC, 11:00 in Berlin.
var testNow = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

func newEnv(t *testing.T, extra map[string]any) *env {
	t.Helper()
	e := &env{t: t, f: fakejmap.New(t), dir: t.TempDir(), now: testNow}
	e.f.AddMailbox("inbox", "Inbox", "", "inbox")
	e.f.AddMailbox("snz", "Snooze", "", "")
	e.f.AddMailbox("arch", "Archive", "", "archive")

	pw := filepath.Join(e.dir, "pw")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"url":              "https://" + fakejmap.PublicHost,
		"apiBase":          e.f.URL,
		"accounts":         []map[string]any{{"user": "a@example.org", "passwordFile": pw}},
		"timeZone":         "Europe/Berlin",
		"pruneDateFolders": true,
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

// mail adds a message to a mailbox with keywords.
func (e *env) mail(id, mailbox string, keywords ...string) {
	e.f.Mu.Lock()
	defer e.f.Mu.Unlock()
	e.f.AddEmail(id, "2026-12-01T00:00:00Z-"+id, mailbox)
	for _, k := range keywords {
		e.f.Emails[id].Keywords[k] = true
	}
}

func (e *env) keywords(id string) []string {
	e.f.Mu.Lock()
	defer e.f.Mu.Unlock()
	var out []string
	for k := range e.f.Emails[id].Keywords {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

// run is jmap-snooze with the config of the env; extra flags follow.
func (e *env) run(args ...string) int {
	e.t.Helper()
	e.out.Reset()
	e.errb.Reset()
	a := app{now: func() time.Time { return e.now }, stdout: &e.out, stderr: &e.errb}
	return a.run(context.Background(), append([]string{"--config", e.cfg}, args...))
}

func (e *env) apply(args ...string) int {
	e.t.Helper()
	return e.run(append([]string{"--apply", "--log-dir", filepath.Join(e.dir, "state")}, args...)...)
}

// logFile is the one log file of the state directory.
func (e *env) logFile() string {
	e.t.Helper()
	files, _ := filepath.Glob(filepath.Join(e.dir, "state", "snooze-*.jsonl"))
	if len(files) != 1 {
		e.t.Fatalf("want one log file, got %v", files)
	}
	return files[0]
}

func (e *env) logFiles() []string {
	files, _ := filepath.Glob(filepath.Join(e.dir, "state", "snooze-*.jsonl"))
	return files
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (e *env) where(id string) []string { return e.f.Where(id) }

func TestDryRunReportsAndChangesNothing(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("due", "snz", "$seen", "snooze-20261220t0900")
	e.mail("later", "snz", "snooze-20261220t1100")
	e.mail("plain", "snz")

	if code := e.run(); code != 0 {
		t.Fatalf("exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	for _, want := range []string{
		"== a@example.org: 1 due, 1 waiting, 1 without a due time",
		"== total returns: 1 (dry run, nothing changed)",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, e.out.String())
		}
	}
	if n := e.f.CallCount("Email/set"); n != 0 {
		t.Errorf("a dry run made %d Email/set calls", n)
	}
	if got := e.where("due"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("the due message moved in a dry run: %v", got)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "state")); err == nil {
		t.Error("a dry run wrote a state directory")
	}
}

func TestApplyBringsDueMailBackUnreadAndWithoutTheKeyword(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("due", "snz", "$seen", "$flagged", "snooze-20261220t0900")
	e.mail("later", "snz", "$seen", "snooze-20261220t1100")
	e.mail("plain", "snz", "$seen")

	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	if got := e.where("due"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("due is in %v, want the Inbox", got)
	}
	// Unread again, the due time gone, everything else kept.
	if got := e.keywords("due"); !reflect.DeepEqual(got, []string{"$flagged"}) {
		t.Errorf("keywords of the returned message: %v", got)
	}
	for _, id := range []string{"later", "plain"} {
		if got := e.where(id); !reflect.DeepEqual(got, []string{"snz"}) {
			t.Errorf("%s left the snooze folder: %v", id, got)
		}
		if !e.f.HasKeyword(id, "$seen") {
			t.Errorf("%s lost $seen", id)
		}
	}
	if !strings.Contains(e.out.String(), "== a@example.org: 1 due, 1 waiting, 1 without a due time, 1 returned, 0 failed") {
		t.Errorf("report:\n%s", e.out.String())
	}

	log := readFile(t, e.logFile())
	if strings.Count(log, "\n") != 1 || !strings.Contains(log, `"email":"due"`) ||
		!strings.Contains(log, `"keywordsRemoved":["$seen","snooze-20261220t0900"]`) {
		t.Errorf("log:\n%s", log)
	}
	if info, err := os.Stat(e.logFile()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("log mode: %v %v", info, err)
	}

	// The next minute there is nothing to do: no log line, no report line.
	before := e.f.CallCount("Email/set")
	if code := e.apply(); code != 0 {
		t.Fatalf("second run: exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	if e.f.CallCount("Email/set") != before {
		t.Error("the second run changed something")
	}
	if strings.Count(readFile(t, e.logFile()), "\n") != 1 {
		t.Error("the second run wrote to the log")
	}
	if strings.TrimSpace(e.out.String()) != "" {
		t.Errorf("a run with nothing to do should be quiet:\n%s", e.out.String())
	}
}

func TestTheLatestKeywordCounts(t *testing.T) {
	e := newEnv(t, nil)
	// Snoozed again with the old keyword still on it.
	e.mail("again", "snz", "snooze-20261220t0800", "snooze-20261221t0800")
	e.mail("both-past", "snz", "snooze-20261219t0800", "snooze-20261220t0800")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("again"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("again came back although its later keyword is not due: %v", got)
	}
	if got := e.where("both-past"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("both-past: %v", got)
	}
	if got := e.keywords("both-past"); len(got) != 0 {
		t.Errorf("both due keywords should go: %v", got)
	}
}

func TestKeywordInUpperCaseCounts(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("m", "snz", "SNOOZE-20261220T0900")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("m"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("m: %v", got)
	}
	if got := e.keywords("m"); len(got) != 0 {
		t.Errorf("keywords left: %v", got)
	}
}

func TestAnotherKeywordPrefix(t *testing.T) {
	e := newEnv(t, map[string]any{"keywordPrefix": "WV-"})
	e.mail("mine", "snz", "wv-20261220t0900")
	e.mail("theirs", "snz", "snooze-20261220t0900")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("mine"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("mine: %v", got)
	}
	if got := e.where("theirs"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("a keyword with another prefix is not a due time: %v", got)
	}
}

func TestDateFoldersComeBackAtTheirHourInTheTimeZone(t *testing.T) {
	e := newEnv(t, nil)
	e.f.AddMailbox("d20", "2026-12-20", "snz", "")
	e.mail("dm", "d20", "$seen", "$flagged")

	// 07:30 in Berlin: not yet.
	e.now = time.Date(2026, 12, 20, 6, 30, 0, 0, time.UTC)
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("dm"); !reflect.DeepEqual(got, []string{"d20"}) {
		t.Fatalf("returned before 08:00 local: %v", got)
	}

	// 08:00 in Berlin.
	e.now = time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("dm"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("not returned at 08:00 local: %v", got)
	}
	if got := e.keywords("dm"); !reflect.DeepEqual(got, []string{"$flagged"}) {
		t.Errorf("keywords: %v", got)
	}
}

func TestADateFolderHourOfItsOwn(t *testing.T) {
	e := newEnv(t, map[string]any{"dateFolderHour": 18, "timeZone": "UTC"})
	e.f.AddMailbox("d20", "2026-12-20", "snz", "")
	e.mail("dm", "d20")
	e.now = time.Date(2026, 12, 20, 17, 59, 0, 0, time.UTC)
	e.apply()
	if got := e.where("dm"); !reflect.DeepEqual(got, []string{"d20"}) {
		t.Fatalf("returned at 17:59: %v", got)
	}
	e.now = time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	e.apply()
	if got := e.where("dm"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("not returned at 18:00: %v", got)
	}
}

func TestOtherSubfoldersAreLeftAlone(t *testing.T) {
	e := newEnv(t, nil)
	e.f.AddMailbox("proj", "Project", "snz", "")
	e.mail("pm", "proj", "snooze-20261220t0900")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("pm"); !reflect.DeepEqual(got, []string{"proj"}) {
		t.Errorf("a message in a folder that is not a date folder moved: %v", got)
	}
}

func TestMailAlreadyInTheInboxIsOnlyTakenOutOfTheSnoozeFolder(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("m", "snz", "snooze-20261220t0900")
	e.f.Mu.Lock()
	e.f.Emails["m"].MailboxIDs["inbox"] = true
	e.f.Mu.Unlock()
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("m"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("m: %v", got)
	}
	// Nothing was added: the log would put it back into the snooze folder
	// only, and not twice into the Inbox.
	if log := readFile(t, e.logFile()); !strings.Contains(log, `"added":{}`) || !strings.Contains(log, `"removed":{"snz":"Snooze"}`) {
		t.Errorf("log:\n%s", log)
	}
}

func TestMailAlsoInAnotherFolderKeepsIt(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("m", "snz", "snooze-20261220t0900")
	e.f.Mu.Lock()
	e.f.Emails["m"].MailboxIDs["arch"] = true
	e.f.Mu.Unlock()
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("m"); !reflect.DeepEqual(got, []string{"arch", "inbox"}) {
		t.Errorf("m: %v", got)
	}
}

func TestPruneEmptyDateFoldersOfDaysThatAreOver(t *testing.T) {
	e := newEnv(t, nil)
	e.f.AddMailbox("d19", "2026-12-19", "snz", "") // over, holds mail that is due: returned, then removed
	e.f.AddMailbox("d18", "2026-12-18", "snz", "") // over and empty: removed
	e.f.AddMailbox("d20", "2026-12-20", "snz", "") // today, empty: stays until the day is over
	e.f.AddMailbox("d17", "2026-12-17", "snz", "") // over, has a subfolder: stays
	e.f.AddMailbox("d17s", "Old", "d17", "")
	e.f.AddMailbox("misc", "Misc", "snz", "") // not a date: stays
	e.mail("dm", "d19")

	// The dry run says what it would remove and removes nothing.
	if code := e.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if !strings.Contains(e.out.String(), "2 empty date folders to remove") {
		t.Errorf("dry run report:\n%s", e.out.String())
	}
	if e.f.MailboxByPath("Snooze/2026-12-18") == "" {
		t.Fatal("a dry run removed a folder")
	}

	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	for path, want := range map[string]bool{
		"Snooze/2026-12-19":     false,
		"Snooze/2026-12-18":     false,
		"Snooze/2026-12-20":     true,
		"Snooze/2026-12-17":     true,
		"Snooze/2026-12-17/Old": true,
		"Snooze/Misc":           true,
		"Snooze":                true,
	} {
		if got := e.f.MailboxByPath(path) != ""; got != want {
			t.Errorf("folder %s exists: %v, want %v", path, got, want)
		}
	}
	if got := e.where("dm"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("dm: %v", got)
	}
	if !strings.Contains(e.out.String(), "2 empty date folders removed") {
		t.Errorf("report:\n%s", e.out.String())
	}
}

func TestDateFoldersStayWhenPruningIsOff(t *testing.T) {
	e := newEnv(t, map[string]any{"pruneDateFolders": false})
	e.f.AddMailbox("d18", "2026-12-18", "snz", "")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if e.f.MailboxByPath("Snooze/2026-12-18") == "" {
		t.Error("the folder was removed although pruning is off")
	}
}

func TestPruneNeverTakesMessagesWithIt(t *testing.T) {
	e := newEnv(t, nil)
	e.f.AddMailbox("d18", "2026-12-18", "snz", "")
	e.mail("late", "d18")
	// The plan saw an empty folder; a message arrived before the removal.
	c, err := jmapcore.New(context.Background(), jmapcore.Options{URL: "https://" + fakejmap.PublicHost, APIBase: e.f.URL})
	if err != nil {
		t.Fatal(err)
	}
	n, err := pruneFolders(context.Background(), c, []folderToPrune{{ID: "d18", Path: "Snooze/2026-12-18"}})
	if err != nil || n != 0 {
		t.Errorf("pruneFolders = %d, %v; want 0, nil", n, err)
	}
	if got := e.where("late"); !reflect.DeepEqual(got, []string{"d18"}) {
		t.Errorf("late: %v", got)
	}
}

func TestExpectBrake(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("due", "snz", "snooze-20261220t0900")
	if code := e.apply("--expect", "2"); code != exitNoOutput {
		t.Fatalf("exit %d, want %d: a brake that holds produces no metrics", code, exitNoOutput)
	}
	if !strings.Contains(e.errb.String(), "the plan has 1 changes, expected 2") {
		t.Errorf("stderr: %s", e.errb.String())
	}
	if got := e.where("due"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("the brake did not hold: %v", got)
	}
	if code := e.apply("--expect", "1"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("due"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("due: %v", got)
	}
}

func TestRevert(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("due", "snz", "$seen", "snooze-20261220t0900")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if code := e.run("--revert", e.logFile()); code != 0 {
		t.Fatalf("revert: exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	if got := e.where("due"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("due is in %v after the revert", got)
	}
	if got := e.keywords("due"); !reflect.DeepEqual(got, []string{"$seen", "snooze-20261220t0900"}) {
		t.Errorf("keywords after the revert: %v", got)
	}
	if !strings.Contains(e.out.String(), "== a@example.org: 1 reverted, 0 skipped, 0 failed") {
		t.Errorf("report:\n%s", e.out.String())
	}
}

func TestTheSnoozeFolderCanBeMadeByTheRun(t *testing.T) {
	e := newEnv(t, map[string]any{"folder": "Snoozed", "createFolder": true})

	if code := e.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if !strings.Contains(e.out.String(), `would make the folder "Snoozed"`) {
		t.Errorf("dry run report:\n%s", e.out.String())
	}
	if e.f.MailboxByPath("Snoozed") != "" || e.f.CallCount("Mailbox/set") != 0 {
		t.Fatal("a dry run made the folder")
	}

	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	if e.f.MailboxByPath("Snoozed") == "" {
		t.Fatal("the folder was not made")
	}
	if !strings.Contains(e.out.String(), `made the folder "Snoozed"`) {
		t.Errorf("report:\n%s", e.out.String())
	}

	// Made once; the next minute is quiet and asks the server for nothing.
	before := e.f.CallCount("Mailbox/set")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if e.f.CallCount("Mailbox/set") != before || strings.TrimSpace(e.out.String()) != "" {
		t.Errorf("second run: %d new Mailbox/set calls, output %q", e.f.CallCount("Mailbox/set")-before, e.out.String())
	}
}

func TestMetricsGolden(t *testing.T) {
	// The exact output of a run, with a metric prefix of the caller's choice.
	e := newEnv(t, nil)
	e.mail("due", "snz", "snooze-20261220t0900")
	e.mail("later", "snz", "snooze-20261220t1100")
	e.mail("plain", "snz")
	if code := e.apply("--metrics", "-", "--metrics-prefix", "mail_snooze_"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	golden := filepath.Join("testdata", "metrics.golden")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(golden, e.out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := readFile(t, golden)
	if e.out.String() != want {
		t.Errorf("metrics differ from %s (UPDATE_GOLDEN=1 rewrites it; then copy it into tests/metrics/fixtures/mail-snooze.prom):\ngot:\n%s\nwant:\n%s", golden, e.out.String(), want)
	}
}

func TestOneLogPerRunThatMovedSomething(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("first", "snz", "snooze-20261220t0900")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	first := e.logFile()
	if filepath.Base(first) != "snooze-20261220T100000Z.jsonl" {
		t.Errorf("log name %s", filepath.Base(first))
	}

	e.now = e.now.Add(time.Minute)
	e.mail("second", "snz", "snooze-20261220t0900")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	// A run that moves nothing makes no log.
	e.now = e.now.Add(time.Minute)
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if files := e.logFiles(); len(files) != 2 {
		t.Fatalf("log files: %v, want one for each run that moved mail", files)
	}

	// A revert of the first log undoes the first run only.
	if code := e.run("--revert", first); code != 0 {
		t.Fatalf("revert: exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	if got := e.where("first"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("first: %v", got)
	}
	if got := e.where("second"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("second was part of another run and must stay: %v", got)
	}
}

func TestRevertLeavesMailThatWasFiledSince(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("handled", "snz", "$seen", "snooze-20261220t0900")
	e.mail("untouched", "snz", "$seen", "snooze-20261220t0900")
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	// The user archived one of them after it came back.
	e.f.Mu.Lock()
	e.f.Emails["handled"].MailboxIDs = map[string]bool{"arch": true}
	e.f.Mu.Unlock()

	if code := e.run("--revert", e.logFile()); code != 0 {
		t.Fatalf("revert: exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	if got := e.where("handled"); !reflect.DeepEqual(got, []string{"arch"}) {
		t.Errorf("the archived message was pulled back: %v", got)
	}
	if got := e.where("untouched"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("untouched: %v", got)
	}
	for _, want := range []string{"1 reverted, 1 skipped, 0 failed", "skipped handled: no longer in Inbox, moved on since"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, e.out.String())
		}
	}
}

func TestAccountWithoutASnoozeFolderIsSkipped(t *testing.T) {
	e := newEnv(t, map[string]any{"folder": "Snoozed"})
	e.mail("m", "snz", "snooze-20261220t0900")
	if code := e.run(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if !strings.Contains(e.out.String(), `skipped: no folder "Snoozed"`) {
		t.Errorf("report:\n%s", e.out.String())
	}
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if strings.TrimSpace(e.out.String()) != "" {
		t.Errorf("an applied run should say nothing about a skipped account:\n%s", e.out.String())
	}
}

func TestFolderNamesCompareExactlyUnlessToldOtherwise(t *testing.T) {
	exact := newEnv(t, map[string]any{"folder": "snooze"})
	exact.mail("m", "snz", "snooze-20261220t0900")
	exact.run()
	if !strings.Contains(exact.out.String(), "skipped") {
		t.Errorf("exact comparison found the folder:\n%s", exact.out.String())
	}

	stalwart := newEnv(t, map[string]any{"folder": "snooze", "fold": "stalwart"})
	stalwart.mail("m", "snz", "snooze-20261220t0900")
	if code := stalwart.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, stalwart.errb.String())
	}
	if got := stalwart.where("m"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("stalwart comparison: %v", got)
	}
}

func TestARefusedMoveIsCountedAndTheRunGoesOn(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("bad", "snz", "snooze-20261220t0900")
	e.mail("good", "snz", "snooze-20261220t0900")
	e.f.FailUpdate["bad"] = true
	metrics := filepath.Join(e.dir, "snooze.prom")

	if code := e.apply("--metrics", metrics); code != 1 {
		t.Fatalf("exit %d, want 1: %s%s", code, e.out.String(), e.errb.String())
	}
	if got := e.where("good"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("good: %v", got)
	}
	if got := e.where("bad"); !reflect.DeepEqual(got, []string{"snz"}) {
		t.Errorf("bad: %v", got)
	}
	prom := readFile(t, metrics)
	for _, want := range []string{
		`jmap_snooze_returned_total{account="a@example.org"} 1`,
		`jmap_snooze_errors_total{account="a@example.org"} 1`,
		"jmap_snooze_last_success_timestamp_seconds 0\n",
	} {
		if !strings.Contains(prom, want) {
			t.Errorf("metrics lack %q:\n%s", want, prom)
		}
	}
}

func TestMetricsAndCountersAcrossRuns(t *testing.T) {
	e := newEnv(t, nil)
	metrics := filepath.Join(e.dir, "snooze.prom")
	e.mail("a", "snz", "snooze-20261220t0900")
	e.mail("later", "snz", "snooze-20261220t2300")
	e.mail("plain", "snz")
	if code := e.apply("--metrics", metrics, "--metrics-prefix", "example_"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	e.now = e.now.Add(time.Minute)
	e.mail("b", "snz", "snooze-20261220t0900")
	if code := e.apply("--metrics", metrics, "--metrics-prefix", "example_"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}

	prom := readFile(t, metrics)
	for _, want := range []string{
		"# TYPE example_returned_total counter",
		`example_returned_total{account="a@example.org"} 2`,
		`example_errors_total{account="a@example.org"} 0`,
		`example_waiting_messages{account="a@example.org"} 1`,
		`example_unscheduled_messages{account="a@example.org"} 1`,
		"example_last_run_timestamp_seconds " + itoa(e.now.Unix()),
		"example_last_success_timestamp_seconds " + itoa(e.now.Unix()),
	} {
		if !strings.Contains(prom, want+"\n") && !strings.Contains(prom, want) {
			t.Errorf("metrics lack %q:\n%s", want, prom)
		}
	}
	if info, _ := os.Stat(metrics); info.Mode().Perm() != 0o644 {
		t.Errorf("metrics mode %v", info.Mode().Perm())
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestMetricsToStandardOutputKeepTheReportOnStandardError(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("a", "snz", "snooze-20261220t0900")
	if code := e.apply("--metrics", "-"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if strings.Contains(e.out.String(), "==") || !strings.Contains(e.out.String(), "# TYPE jmap_snooze_returned_total counter") {
		t.Errorf("standard output should be metrics only:\n%s", e.out.String())
	}
	if !strings.Contains(e.errb.String(), "== a@example.org: 1 due") {
		t.Errorf("standard error should carry the report:\n%s", e.errb.String())
	}
}

func TestHashedAccountLabels(t *testing.T) {
	e := newEnv(t, map[string]any{"hashAccountLabels": true, "labelSalt": "pepper"})
	if code := e.apply("--metrics", "-"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	want := jmapcore.AccountLabel("a@example.org", true, "pepper")
	if !strings.Contains(e.out.String(), `account="`+want+`"`) || strings.Contains(e.out.String(), "example.org") {
		t.Errorf("metrics:\n%s", e.out.String())
	}
}

func TestTwoAccountsHaveTheirOwnNumbers(t *testing.T) {
	e := newEnv(t, nil)
	pw := filepath.Join(e.dir, "pw")
	e.rewriteConfig(map[string]any{"accounts": []map[string]any{
		{"user": "a@example.org", "passwordFile": pw},
		{"user": "b@example.org", "passwordFile": pw},
	}})
	e.mail("m", "snz", "snooze-20261220t0900")
	if code := e.apply("--metrics", "-"); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	// The fake has one account behind both names, so both plan the same
	// message; what counts here is one series per account.
	for _, want := range []string{
		`jmap_snooze_returned_total{account="a@example.org"} `,
		`jmap_snooze_returned_total{account="b@example.org"} `,
		`jmap_snooze_waiting_messages{account="a@example.org"} `,
		`jmap_snooze_waiting_messages{account="b@example.org"} `,
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, e.out.String())
		}
	}
	if code := e.run("--account", "b@example.org"); code != 0 || !strings.Contains(e.out.String(), "b@example.org") || strings.Contains(e.out.String(), "a@example.org") {
		t.Errorf("--account b: exit %d\n%s", code, e.out.String())
	}
	if code := e.run("--account", "nobody@example.org"); code != 2 {
		t.Errorf("an unknown --account should be a usage error, got %d", code)
	}
}

func (e *env) rewriteConfig(extra map[string]any) {
	e.t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(readFile(e.t, e.cfg)), &cfg); err != nil {
		e.t.Fatal(err)
	}
	for k, v := range extra {
		cfg[k] = v
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(e.cfg, data, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func TestAnAccountThatFailsDoesNotStopTheOthers(t *testing.T) {
	e := newEnv(t, nil)
	pw := filepath.Join(e.dir, "pw")
	// b comes first and is refused by the server; a must still be served.
	e.rewriteConfig(map[string]any{"accounts": []map[string]any{
		{"user": "b@example.org", "passwordFile": pw},
		{"user": "a@example.org", "passwordFile": pw},
	}})
	e.f.RejectAuth[jmapcore.BasicAuth("b@example.org", "secret")] = true
	e.mail("m", "snz", "snooze-20261220t0900")

	if code := e.apply("--metrics", "-"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if got := e.where("m"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("the working account was not served: %v", got)
	}
	if !strings.Contains(e.errb.String(), "== b@example.org: error: ") || !strings.Contains(e.errb.String(), "HTTP 401") {
		t.Errorf("report:\n%s", e.errb.String())
	}
	for _, want := range []string{
		`jmap_snooze_errors_total{account="b@example.org"} 1`,
		`jmap_snooze_errors_total{account="a@example.org"} 0`,
		`jmap_snooze_returned_total{account="a@example.org"} 1`,
		"jmap_snooze_last_success_timestamp_seconds 0\n",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, e.out.String())
		}
	}
}

func TestStateThatCannotBeWrittenIsNotAGoodRunAndPrintsNoMetrics(t *testing.T) {
	e := newEnv(t, nil)
	// A directory below a file cannot be made: the wrapper must see an exit
	// status above 1 and publish nothing, not an empty file.
	bad := filepath.Join(e.cfg, "state")
	if code := e.run("--apply", "--log-dir", bad, "--metrics", "-"); code != exitNoOutput {
		t.Fatalf("exit %d, want %d: %s", code, exitNoOutput, e.errb.String())
	}
	if e.out.Len() != 0 {
		t.Errorf("metrics were printed although the state could not be kept:\n%s", e.out.String())
	}
}

func TestACompleteRunWithErrorsStillPrintsItsMetrics(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("bad", "snz", "snooze-20261220t0900")
	e.f.FailUpdate["bad"] = true
	if code := e.apply("--metrics", "-"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(e.out.String(), `errors_total{account="a@example.org"} 1`) {
		t.Errorf("a wrapper that treats 1 as a good run needs the metrics:\n%s", e.out.String())
	}
}

func TestAnAccountWithoutAnInboxIsAnError(t *testing.T) {
	e := newEnv(t, nil)
	e.f.Mu.Lock()
	e.f.Mailboxes["inbox"].Role = ""
	e.f.Mu.Unlock()
	if code := e.apply(); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(e.errb.String()+e.out.String(), "the account has no Inbox") {
		t.Errorf("output:\n%s%s", e.out.String(), e.errb.String())
	}
}

func TestUsageAndConfigErrors(t *testing.T) {
	e := newEnv(t, nil)
	run := func(cfg string, args ...string) int {
		e.out.Reset()
		e.errb.Reset()
		a := app{now: func() time.Time { return e.now }, stdout: &e.out, stderr: &e.errb}
		if cfg != "" {
			args = append([]string{"--config", cfg}, args...)
		}
		return a.run(context.Background(), args)
	}
	state := filepath.Join(e.dir, "state")
	cases := map[string]int{
		"no config":               run(""),
		"apply without a log dir": run(e.cfg, "--apply"),
		"metrics without apply":   run(e.cfg, "--metrics", "-"),
		"expect without apply":    run(e.cfg, "--expect", "1"),
		"apply and revert":        run(e.cfg, "--apply", "--log-dir", state, "--revert", "x"),
		"unknown flag":            run(e.cfg, "--nope"),
		"missing config file":     run(filepath.Join(e.dir, "none.json")),
	}
	for name, got := range cases {
		if got != 2 {
			t.Errorf("%s: exit %d, want 2", name, got)
		}
	}
	// A log that is not there is a failed run, not a usage error.
	if code := run(e.cfg, "--revert", filepath.Join(e.dir, "none.jsonl")); code != 1 {
		t.Errorf("revert of a missing log: exit %d, want 1", code)
	}

	bad := map[string]map[string]any{
		"unknown option":      {"folderr": "x"},
		"bad time zone":       {"timeZone": "Mars/Base"},
		"bad hour":            {"dateFolderHour": 24},
		"bad prefix":          {"keywordPrefix": "$snooze-"},
		"bad prefix, a space": {"keywordPrefix": "my snooze-"},
		"bad fold":            {"fold": "loose"},
		"no accounts":         {"accounts": []map[string]any{}},
		"account without pw":  {"accounts": []map[string]any{{"user": "a@example.org"}}},
	}
	for name, extra := range bad {
		e2 := newEnv(t, extra)
		if code := e2.run(); code != 2 {
			t.Errorf("%s: exit %d, want 2 (%s)", name, code, e2.errb.String())
		}
	}
}

// A message in the Inbox and in the snooze folder at once gets nothing added,
// but the log keeps the Inbox, so a revert after the user archived it leaves
// it alone, and a revert of one still in the Inbox puts it back.
func TestRevertOfMailThatWasInTheInboxAlready(t *testing.T) {
	e := newEnv(t, nil)
	e.mail("archived", "snz", "$seen", "snooze-20261220t0900")
	e.mail("still", "snz", "$seen", "snooze-20261220t0900")
	e.f.Mu.Lock()
	e.f.Emails["archived"].MailboxIDs = map[string]bool{"snz": true, "inbox": true}
	e.f.Emails["still"].MailboxIDs = map[string]bool{"snz": true, "inbox": true}
	e.f.Mu.Unlock()
	if code := e.apply(); code != 0 {
		t.Fatalf("exit %d: %s", code, e.errb.String())
	}
	if got := e.where("archived"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Fatalf("after the run: %v", got)
	}
	e.f.Mu.Lock()
	e.f.Emails["archived"].MailboxIDs = map[string]bool{"arch": true}
	e.f.Mu.Unlock()
	if code := e.run("--revert", e.logFile()); code != 0 {
		t.Fatalf("revert: exit %d: %s%s", code, e.out.String(), e.errb.String())
	}
	if got := e.where("archived"); !reflect.DeepEqual(got, []string{"arch"}) {
		t.Errorf("the archived message was pulled back: %v", got)
	}
	if got := e.where("still"); !reflect.DeepEqual(got, []string{"inbox", "snz"}) {
		t.Errorf("the message still in the Inbox should be back in the folder too: %v", got)
	}
	if !strings.Contains(e.out.String(), "skipped archived: no longer in Inbox, moved on since") {
		t.Errorf("report:\n%s", e.out.String())
	}
}
