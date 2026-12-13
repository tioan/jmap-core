package jmapcore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tioan/jmap-core/internal/fakejmap"
)

func readLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var out []map[string]any
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func setup(t *testing.T) (*fakejmap.Server, *Client, *Folders) {
	t.Helper()
	f := newFake(t)
	f.Seed()
	f.AddEmail("e1", "2026-01-01", "inbox")
	f.AddEmail("e2", "2026-01-02", "inbox")
	f.AddEmail("e3", "2026-01-03", "inbox")
	c := clientFor(t, f, Options{})
	folders, err := LoadFolders(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, c, folders
}

func TestApplyMovesWritesTheLogAndMakesFolders(t *testing.T) {
	f, c, folders := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, err := OpenLog(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	var progress []int
	res, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive/2026"}, Keywords: []string{"$seen"}},
		{Email: "e2", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive/2026"}},
	}, ApplyOptions{Account: "a@example.org", Log: log, Progress: func(done, _ int) { progress = append(progress, done) }})
	if err != nil {
		t.Fatal(err)
	}
	if res.Done != 2 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	if !reflect.DeepEqual(progress, []int{1, 2}) {
		t.Errorf("progress %v", progress)
	}

	made, _ := folders.ByPath("Archive/2026")
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{made}) {
		t.Errorf("e1 is in %v, want only %s", got, made)
	}
	if !f.Emails["e1"].Keywords["$seen"] || f.Emails["e2"].Keywords["$seen"] {
		t.Error("only e1 should have got the keyword")
	}
	if got := f.Where("e3"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("e3 was not part of the plan but is in %v", got)
	}
	if n := f.CallCount("Mailbox/set"); n != 1 {
		t.Errorf("the folder was made %d times, want once", n)
	}

	lines := readLog(t, logPath)
	if len(lines) != 3 {
		t.Fatalf("%d log lines, want folder + two moves: %v", len(lines), lines)
	}
	if lines[0]["created_folder"] != "Archive/2026" || lines[0]["id"] != made || lines[0]["account"] != "a@example.org" {
		t.Errorf("folder line %v", lines[0])
	}
	if lines[1]["email"] != "e1" || lines[2]["email"] != "e2" {
		t.Errorf("move lines %v %v", lines[1], lines[2])
	}
	removed, _ := lines[1]["removed"].(map[string]any)
	added, _ := lines[1]["added"].(map[string]any)
	if removed["inbox"] != "Inbox" || added[made] != "Archive/2026" {
		t.Errorf("removed %v added %v", removed, added)
	}
	if kw, _ := lines[1]["keywords"].([]any); len(kw) != 1 || kw[0] != "$seen" {
		t.Errorf("keywords %v", lines[1]["keywords"])
	}
	if _, has := lines[2]["keywords"]; has {
		t.Error("a move without keywords should not write the field")
	}
	if info, err := os.Stat(logPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v, err %v, want 0600", info.Mode().Perm(), err)
	}
}

func TestApplyMovesCountsRefusalsAndGoesOn(t *testing.T) {
	f, c, folders := setup(t)
	f.FailUpdate["e2"] = true
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)
	defer log.Close()

	res, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
		{Email: "e2", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
		{Email: "e3", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
	}, ApplyOptions{Account: "a@example.org", Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if res.Done != 2 || res.Failed != 1 || len(res.Failures) != 1 || res.Failures[0].Email != "e2" {
		t.Fatalf("result %+v", res)
	}
	if !strings.Contains(res.Failures[0].Reason, "notFound") {
		t.Errorf("reason %q", res.Failures[0].Reason)
	}
	if got := f.Where("e3"); !reflect.DeepEqual(got, []string{"archive"}) {
		t.Errorf("the run stopped at the refusal: e3 is in %v", got)
	}
	for _, line := range readLog(t, logPath) {
		if line["email"] == "e2" {
			t.Error("a move the server refused must not be in the log")
		}
	}
}

func TestApplyMovesStopsOnARequestError(t *testing.T) {
	f, c, folders := setup(t)
	f.Mu.Lock()
	f.BusyLeft = 1000
	f.Mu.Unlock()
	res, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
		{Email: "e2", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
	}, ApplyOptions{})
	if err == nil {
		t.Fatal("a failing request must stop the run with an error")
	}
	if res.Done != 0 || res.Failed != 0 {
		t.Errorf("result %+v", res)
	}
}

func TestPatchPathsEscapeMailboxIDs(t *testing.T) {
	f, c, folders := setup(t)
	f.Mu.Lock()
	f.AddMailbox("x/y~z", "Odd", "", "")
	f.Mu.Unlock()
	if err := folders.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Odd"}},
	}, ApplyOptions{})
	if err != nil || res.Done != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"x/y~z"}) {
		t.Errorf("e1 is in %v", got)
	}
}

func TestCheckExpect(t *testing.T) {
	if err := CheckExpect(6, 6); err != nil {
		t.Errorf("matching size: %v", err)
	}
	if err := CheckExpect(6, -1); err != nil {
		t.Errorf("a negative expectation switches the brake off: %v", err)
	}
	err := CheckExpect(7, 6)
	if !errors.Is(err, ErrExpect) || !strings.Contains(err.Error(), "7") || !strings.Contains(err.Error(), "6") {
		t.Errorf("got %v", err)
	}
	if err := CheckExpect(0, 0); err != nil {
		t.Errorf("an empty plan that was expected empty: %v", err)
	}
}

func TestRevertPutsEverythingBack(t *testing.T) {
	f, c, folders := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)
	_, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive/2026"}, Keywords: []string{"$seen"}},
		{Email: "e2", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive/2026"}},
	}, ApplyOptions{Account: "a@example.org", Log: log})
	if err != nil {
		t.Fatal(err)
	}
	// A line of another account must not be touched.
	if err := log.Write(moveEntry{Account: "other@example.org", Email: "e3", Removed: map[string]string{"inbox": "Inbox"}, Added: map[string]string{"sent": "Sent"}}); err != nil {
		t.Fatal(err)
	}
	log.Close()
	f.Mu.Lock()
	f.Emails["e3"].MailboxIDs = map[string]bool{"sent": true}
	f.Mu.Unlock()

	res, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err != nil {
		t.Fatal(err)
	}
	if res.Done != 2 || res.Failed != 0 {
		t.Fatalf("result %+v", res)
	}
	if !reflect.DeepEqual(res.CreatedFolders, []string{"Archive/2026"}) {
		t.Errorf("CreatedFolders %v", res.CreatedFolders)
	}
	for _, id := range []string{"e1", "e2"} {
		if got := f.Where(id); !reflect.DeepEqual(got, []string{"inbox"}) {
			t.Errorf("%s is in %v after the revert", id, got)
		}
	}
	if f.Emails["e1"].Keywords["$seen"] {
		t.Error("the keyword the move set should be gone")
	}
	if got := f.Where("e3"); !reflect.DeepEqual(got, []string{"sent"}) {
		t.Errorf("another account's line changed e3: %v", got)
	}
	if _, ok := folders.ByPath("Archive/2026"); !ok {
		t.Error("the folder the run made stays")
	}
}

func TestApplyMovesRemovesKeywordsAndRevertSetsThemAgain(t *testing.T) {
	f, c, folders := setup(t)
	f.Mu.Lock()
	f.Emails["e1"].Keywords = map[string]bool{"$seen": true, "wv-20261220t0900": true, "$flagged": true}
	f.Mu.Unlock()
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)

	res, err := ApplyMoves(context.Background(), c, folders, []Move{{
		Email:          "e1",
		Remove:         map[string]string{"inbox": "Inbox"},
		Add:            []string{"Archive"},
		Keywords:       []string{"$answered"},
		RemoveKeywords: []string{"$seen", "wv-20261220t0900"},
	}}, ApplyOptions{Account: "a@example.org", Log: log})
	log.Close()
	if err != nil || res.Done != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := f.Emails["e1"].Keywords; !reflect.DeepEqual(got, map[string]bool{"$flagged": true, "$answered": true}) {
		t.Errorf("keywords after the move: %v", got)
	}
	lines := readLog(t, logPath)
	if len(lines) != 1 {
		t.Fatalf("log lines: %v", lines)
	}
	if kw, _ := lines[0]["keywords"].([]any); len(kw) != 1 || kw[0] != "$answered" {
		t.Errorf("keywords in the log: %v", lines[0]["keywords"])
	}
	if kw, _ := lines[0]["keywordsRemoved"].([]any); len(kw) != 2 || kw[0] != "$seen" || kw[1] != "wv-20261220t0900" {
		t.Errorf("keywordsRemoved in the log: %v", lines[0]["keywordsRemoved"])
	}

	rev, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err != nil || rev.Done != 1 {
		t.Fatalf("%+v %v", rev, err)
	}
	want := map[string]bool{"$seen": true, "wv-20261220t0900": true, "$flagged": true}
	if got := f.Emails["e1"].Keywords; !reflect.DeepEqual(got, want) {
		t.Errorf("keywords after the revert: %v, want %v", got, want)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("e1 is in %v after the revert", got)
	}
}

func TestLogLineWithoutRemovedKeywordsOmitsTheField(t *testing.T) {
	_, c, folders := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)
	_, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}, Keywords: []string{"$seen"}},
	}, ApplyOptions{Account: "a@example.org", Log: log})
	log.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, has := readLog(t, logPath)[0]["keywordsRemoved"]; has {
		t.Error("a move that removes nothing must not write keywordsRemoved: logs without it stay valid")
	}
}

func TestApplyMovesRefusesAContradictingPlanBeforeChangingAnything(t *testing.T) {
	f, c, folders := setup(t)
	_, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
		{Email: "e2", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}, Keywords: []string{"$seen"}, RemoveKeywords: []string{"$seen"}},
	}, ApplyOptions{})
	if err == nil || !strings.Contains(err.Error(), "both set and removed") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("the first move ran although the plan was refused: e1 is in %v", got)
	}
	if n := f.CallCount("Email/set"); n != 0 {
		t.Errorf("%d Email/set calls before the refusal", n)
	}
}

func TestRevertLeavesMessagesThatMovedOnOrAreGone(t *testing.T) {
	f, c, folders := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)
	_, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
		{Email: "e2", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
		{Email: "e3", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
	}, ApplyOptions{Account: "a@example.org", Log: log})
	log.Close()
	if err != nil {
		t.Fatal(err)
	}
	// After the logged run: e1 was filed on into Sent, e2 was deleted.
	f.Mu.Lock()
	f.Emails["e1"].MailboxIDs = map[string]bool{"sent": true}
	delete(f.Emails, "e2")
	f.Mu.Unlock()

	res, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err != nil {
		t.Fatal(err)
	}
	if res.Done != 1 || res.Failed != 0 || len(res.Skipped) != 2 {
		t.Fatalf("result %+v", res)
	}
	reasons := map[string]string{}
	for _, s := range res.Skipped {
		reasons[s.Email] = s.Reason
	}
	if reasons["e1"] != "no longer in Archive, moved on since" || reasons["e2"] != "the message is gone" {
		t.Errorf("reasons: %v", reasons)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"sent"}) {
		t.Errorf("e1 was pulled back from where it was filed: %v", got)
	}
	if got := f.Where("e3"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("e3, still where the move put it, should be back: %v", got)
	}
}

func TestRevertOfAMessageMovedTwiceInOneLogGoesBackStepByStep(t *testing.T) {
	f, c, folders := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)
	for _, m := range []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
		{Email: "e1", Remove: map[string]string{"archive": "Archive"}, Add: []string{"Sent"}},
	} {
		if res, err := ApplyMoves(context.Background(), c, folders, []Move{m}, ApplyOptions{Account: "a@example.org", Log: log}); err != nil || res.Done != 1 {
			t.Fatalf("%+v %v", res, err)
		}
	}
	log.Close()
	res, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err != nil || res.Done != 2 || len(res.Skipped) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("e1 is in %v after the revert", got)
	}
}

func TestRevertReadsALogWithoutNewerFields(t *testing.T) {
	f, c, _ := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	// A line as the first version of the format had it: no keywordsRemoved, no kept.
	line := `{"account": "a@example.org", "email": "e1", "removed": {"inbox": "Inbox"}, "added": {"archive": "Archive"}}` + "\n"
	if err := os.WriteFile(logPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	f.Mu.Lock()
	f.Emails["e1"].MailboxIDs = map[string]bool{"archive": true}
	f.Mu.Unlock()
	res, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err != nil || res.Done != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"inbox"}) {
		t.Errorf("e1 is in %v", got)
	}
}

func TestRevertStopsOnABrokenLogBeforeChangingAnything(t *testing.T) {
	f, c, _ := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	good := `{"account":"a@example.org","email":"e1","removed":{"inbox":"Inbox"},"added":{"archive":"Archive"}}`
	if err := os.WriteFile(logPath, []byte(good+"\n{not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.Mu.Lock()
	f.Emails["e1"].MailboxIDs = map[string]bool{"archive": true}
	f.Mu.Unlock()
	_, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("want an error naming line 2, got %v", err)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"archive"}) {
		t.Errorf("a broken log must change nothing, e1 is in %v", got)
	}
	if n := f.CallCount("Email/set"); n != 0 {
		t.Errorf("%d Email/set calls before the error", n)
	}
}
func TestRevertChecksTheMailboxesAMessageWasKeptIn(t *testing.T) {
	f, c, folders := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)
	_, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"sent": "Sent"}, Keep: map[string]string{"inbox": "Inbox"}},
		{Email: "e2", Remove: map[string]string{"sent": "Sent"}, Keep: map[string]string{"inbox": "Inbox"}},
	}, ApplyOptions{Account: "a@example.org", Log: log})
	log.Close()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(raw), `"kept":{"inbox":"Inbox"}`) {
		t.Errorf("log line lacks kept: %s", raw)
	}
	f.Mu.Lock()
	f.Emails["e1"].MailboxIDs = map[string]bool{"sent": true}
	f.Mu.Unlock()
	res, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err != nil {
		t.Fatal(err)
	}
	if res.Done != 1 || len(res.Skipped) != 1 || res.Skipped[0].Email != "e1" || res.Skipped[0].Reason != "no longer in Inbox, moved on since" {
		t.Fatalf("result %+v", res)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"sent"}) {
		t.Errorf("e1: %v", got)
	}
	if got := f.Where("e2"); !reflect.DeepEqual(got, []string{"inbox", "sent"}) {
		t.Errorf("e2 is still in the Inbox and goes back to Sent: %v", got)
	}
}
func TestLogWithoutKeptIsAsBefore(t *testing.T) {
	_, c, folders := setup(t)
	logPath := filepath.Join(t.TempDir(), "moves.jsonl")
	log, _ := OpenLog(logPath)
	if _, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
	}, ApplyOptions{Account: "a@example.org", Log: log}); err != nil {
		t.Fatal(err)
	}
	log.Close()
	raw, _ := os.ReadFile(logPath)
	if strings.Contains(string(raw), "kept") {
		t.Errorf("an empty kept must be left out: %s", raw)
	}
	res, err := RevertMoves(context.Background(), c, "a@example.org", logPath)
	if err != nil || res.Done != 1 || len(res.Skipped) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}
