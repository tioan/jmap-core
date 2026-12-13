// jmap-archive-sort sorts what the user archives, with the account's own
// Sieve rules.
//
// A mail program archives a message by moving it into the archive folder.
// This tool, run from a timer every minute, replays the account's Sieve
// script (with every rule, also the ones that only run at delivery) on what
// reached the archive folder since the last run. A message a rule files
// elsewhere moves there; the rest stays archived. The script is run by a
// replay program (see the README for its protocol), which this tool feeds
// over a pipe and whose answer it carries out over JMAP.
//
// The archive folder is the mailbox with the archive role. An account whose
// server does not set the role has a top-level folder named "Archive"
// instead, and that is used.
//
//	jmap-archive-sort --config FILE                    dry run: what would move
//	jmap-archive-sort --config FILE --list             and one line per move
//	jmap-archive-sort --config FILE --apply --log-dir D
//	jmap-archive-sort --config FILE --apply --log-dir D --metrics -
//	jmap-archive-sort --config FILE --revert LOG       puts a log's moves back
//
// The state of a run (the JMAP Email state per account, and the totals of the
// metrics) is archive-sort-state.json in --log-dir. The moves of a run go to
// archive-sort-<UTC time>.jsonl in the same directory, one file per run that
// moved something, so that a --revert puts back that run and nothing else. A
// message is read again only when it changed since the last run; a server
// that lost the state gets the whole archive folder once.
//
// Metrics (Prometheus text for the node exporter's textfile collector, names
// start with --metrics-prefix): last_success_timestamp_seconds, moved_total,
// failed_total, errors_total, archived_messages, with an account label.
//
// Exit status:
//
//	0  every account was served
//	1  the run is complete but an account failed or the server refused a
//	   move; state and metrics, if asked for, were written
//	2  wrong usage or config; nothing was done
//	3  state or metrics could not be written
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	jmapcore "github.com/tioan/jmap-core"
)

// config is the JSON file of a run: the shared part (server, accounts) and
// the options of the archive sort. Unknown fields are an error.
type config struct {
	jmapcore.Config
	// Replay is the replay program; the --replay flag wins. Default
	// "sieve-replay" from the PATH.
	Replay string `json:"replay"`
	// Globals are the global Sieve scripts a user script includes: name to
	// the file with its text (an account cannot read them over JMAP).
	Globals map[string]string `json:"globals"`
	// HashAccountLabels puts a salted hash instead of the address into the
	// account label of the metrics; LabelSalt is the salt.
	HashAccountLabels bool   `json:"hashAccountLabels"`
	LabelSalt         string `json:"labelSalt"`
}

// app is what a run needs from its surroundings, so that tests can give it
// a clock and output.
type app struct {
	now            func() time.Time
	stdout, stderr io.Writer
	// credentialsDir is where credentials are read; empty: the environment's
	// CREDENTIALS_DIRECTORY.
	credentialsDir string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := app{now: time.Now, stdout: os.Stdout, stderr: os.Stderr}
	os.Exit(a.run(ctx, os.Args[1:]))
}

type runFlags struct {
	config        string
	apply         bool
	list          bool
	revert        string
	logDir        string
	metrics       string
	metricsPrefix string
	replay        string
	accounts      []string
	globals       []string
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// progressEvery is how many messages pass between two progress lines, so a
// long run shows in the journal where it is.
const progressEvery = 500

// exitNoOutput is the exit status of a run that could not write its state or
// metrics.
const exitNoOutput = 3

func (a app) run(ctx context.Context, args []string) int {
	var fl runFlags
	var only, globals stringList
	fs := flag.NewFlagSet("jmap-archive-sort", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	fs.StringVar(&fl.config, "config", "", "JSON config file (required)")
	fs.BoolVar(&fl.apply, "apply", false, "carry out the moves (default: only report)")
	fs.BoolVar(&fl.list, "list", false, "also print one line per planned move")
	fs.StringVar(&fl.revert, "revert", "", "put the moves of this log back")
	fs.StringVar(&fl.logDir, "log-dir", ".", "directory for the move logs and the state")
	fs.StringVar(&fl.metrics, "metrics", "", "with --apply: write Prometheus text to this file, or - for standard output")
	fs.StringVar(&fl.metricsPrefix, "metrics-prefix", "jmap_archive_sort_", "prefix of the metric names")
	fs.StringVar(&fl.replay, "replay", "", "the sieve-replay program (default: replay in the config, else sieve-replay)")
	fs.Var(&only, "account", "only this account (repeatable)")
	fs.Var(&globals, "global", "a global Sieve script, NAME=FILE (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fl.accounts, fl.globals = only, globals
	if fl.config == "" {
		fmt.Fprintln(a.stderr, "jmap-archive-sort: --config is required")
		return 2
	}
	if fl.apply && fl.revert != "" {
		fmt.Fprintln(a.stderr, "jmap-archive-sort: --apply and --revert do not go together")
		return 2
	}
	if fl.metrics != "" && !fl.apply {
		fmt.Fprintln(a.stderr, "jmap-archive-sort: --metrics needs --apply: a dry run does not count")
		return 2
	}

	var cfg config
	if err := jmapcore.LoadConfig(fl.config, &cfg); err != nil {
		fmt.Fprintf(a.stderr, "jmap-archive-sort: %v\n", err)
		return 2
	}
	if cfg.URL == "" || len(cfg.Accounts) == 0 {
		fmt.Fprintln(a.stderr, "jmap-archive-sort: the config needs url and at least one account")
		return 2
	}
	accounts, err := jmapcore.ResolveAccounts(cfg.Accounts, a.credentialsDir)
	if err != nil {
		fmt.Fprintf(a.stderr, "jmap-archive-sort: %v\n", err)
		return 2
	}
	if len(fl.accounts) > 0 {
		accounts = slices.DeleteFunc(accounts, func(acc jmapcore.Account) bool { return !slices.Contains(fl.accounts, acc.User) })
		if len(accounts) == 0 {
			fmt.Fprintln(a.stderr, "jmap-archive-sort: none of the --account names is in the config")
			return 2
		}
	}
	texts, err := loadGlobals(cfg.Globals, fl.globals)
	if err != nil {
		fmt.Fprintf(a.stderr, "jmap-archive-sort: %v\n", err)
		return 2
	}
	replayCmd := cmp.Or(fl.replay, cfg.Replay, "sieve-replay")

	// The report goes to standard output, except when that carries metrics.
	report := a.stdout
	if fl.metrics == "-" {
		report = a.stderr
	}
	r := &runner{app: a, cfg: &cfg, fl: fl, accounts: accounts, report: report}
	if fl.revert != "" {
		return r.revertAll(ctx)
	}
	r.sorter = &sorter{
		replayCmd: replayCmd,
		globals:   texts,
		stderr:    a.stderr,
		progress: func(user, what string, n, total int) {
			if n%progressEvery == 0 || n == total {
				fmt.Fprintf(report, "   ... %s: %s %d of %d\n", user, what, n, total)
			}
		},
	}
	return r.sortAll(ctx)
}

// loadGlobals reads the global scripts named in the config and by --global.
func loadGlobals(cfg map[string]string, flags []string) (map[string]string, error) {
	files := map[string]string{}
	for name, path := range cfg {
		files[name] = path
	}
	for _, item := range flags {
		name, path, ok := strings.Cut(item, "=")
		if !ok || name == "" || path == "" {
			return nil, fmt.Errorf("--global %q: use NAME=FILE", item)
		}
		files[name] = path
	}
	out := make(map[string]string, len(files))
	for name, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("global script %q: %w", name, err)
		}
		out[name] = string(data)
	}
	return out, nil
}

// runner is one run over all accounts.
type runner struct {
	app
	cfg      *config
	fl       runFlags
	sorter   *sorter
	accounts []jmapcore.Account
	report   io.Writer
}

func (r *runner) connect(ctx context.Context, acc jmapcore.Account) (*jmapcore.Client, *jmapcore.Folders, error) {
	c, err := jmapcore.New(ctx, jmapcore.Options{URL: r.cfg.URL, APIBase: r.cfg.APIBase, Auth: acc.Auth})
	if err != nil {
		return nil, nil, err
	}
	// Stalwart's way of comparing folder names, as the Sieve interpreter
	// does it: the sort and the server must agree on which folder a name is.
	f, err := jmapcore.LoadFolders(ctx, c, jmapcore.FoldStalwart)
	if err != nil {
		return nil, nil, err
	}
	return c, f, nil
}

func (r *runner) revertAll(ctx context.Context) int {
	failed := false
	for _, acc := range r.accounts {
		c, _, err := r.connect(ctx, acc)
		if err != nil {
			fmt.Fprintf(r.stderr, "jmap-archive-sort: %s: %v\n", acc.User, err)
			failed = true
			continue
		}
		res, err := jmapcore.RevertMoves(ctx, c, acc.User, r.fl.revert)
		if err != nil {
			fmt.Fprintf(r.stderr, "jmap-archive-sort: %s: %v\n", acc.User, err)
			failed = true
			continue
		}
		fmt.Fprintf(r.report, "== %s: %d reverted, %d skipped, %d failed\n", acc.User, res.Done, len(res.Skipped), res.Failed)
		for _, s := range res.Skipped {
			fmt.Fprintf(r.report, "   skipped %s: %s\n", s.Email, s.Reason)
		}
		if res.Failed > 0 {
			failed = true
		}
	}
	if failed {
		return 1
	}
	return 0
}

// state is what persists between runs.
type state struct {
	Accounts    map[string]*accountState `json:"accounts"`
	Totals      map[string]*totals       `json:"totals"`
	LastSuccess int64                    `json:"lastSuccess,omitempty"`
}

type accountState struct {
	EmailState string `json:"emailState,omitempty"`
}

type totals struct {
	Moved  int `json:"moved"`
	Failed int `json:"failed"`
	Errors int `json:"errors"`
}

func (r *runner) statePath() string { return filepath.Join(r.fl.logDir, "archive-sort-state.json") }

func (r *runner) loadState() (*state, error) {
	st := &state{}
	data, err := os.ReadFile(r.statePath())
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, st); err != nil {
			return nil, fmt.Errorf("%s: %w", r.statePath(), err)
		}
	}
	if st.Accounts == nil {
		st.Accounts = map[string]*accountState{}
	}
	if st.Totals == nil {
		st.Totals = map[string]*totals{}
	}
	return st, nil
}

func (r *runner) saveState(st *state) error {
	if err := os.MkdirAll(r.fl.logDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := r.statePath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.statePath())
}

func (r *runner) sortAll(ctx context.Context) int {
	st, err := r.loadState()
	if err != nil {
		fmt.Fprintf(r.stderr, "jmap-archive-sort: %v\n", err)
		return exitNoOutput
	}
	now := r.now()
	var log *jmapcore.Log
	defer func() {
		if log != nil {
			log.Close()
		}
	}()
	var reports []*sortReport
	bad := false
	for _, acc := range r.accounts {
		rep := r.sortAccount(ctx, acc, st, now, &log)
		reports = append(reports, rep)
		if rep.Err != nil || rep.Failed > 0 {
			bad = true
		}
		r.printAccount(rep)
	}
	if !r.fl.apply {
		fmt.Fprintln(r.report, "== dry run, nothing changed")
		return btoi(bad)
	}
	// The heartbeat says that every account was served: a run for some
	// accounts only (--account) cannot say that.
	if !bad && len(r.fl.accounts) == 0 {
		st.LastSuccess = now.Unix()
	}
	if err := r.saveState(st); err != nil {
		fmt.Fprintf(r.stderr, "jmap-archive-sort: %v\n", err)
		return exitNoOutput
	}
	if r.fl.metrics != "" {
		if err := r.writeMetrics(st, reports); err != nil {
			fmt.Fprintf(r.stderr, "jmap-archive-sort: %v\n", err)
			return exitNoOutput
		}
	}
	return btoi(bad)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sortAccount plans and, with --apply, carries out the sort of one account.
// An account that fails does not stop the others: its error is in the report.
func (r *runner) sortAccount(ctx context.Context, acc jmapcore.Account, st *state, now time.Time, log **jmapcore.Log) *sortReport {
	fail := func(err error) *sortReport { return &sortReport{User: acc.User, Err: err, Notes: map[string]int{}} }
	c, f, err := r.connect(ctx, acc)
	if err != nil {
		return fail(err)
	}
	as := st.Accounts[acc.User]
	if as == nil {
		as = &accountState{}
	}
	rep, err := r.sorter.planAccount(ctx, c, f, acc.User, as.EmailState)
	if err != nil {
		return fail(err)
	}
	if r.fl.list {
		for _, m := range rep.Moves {
			fmt.Fprintf(r.report, "   %s: %s\n", acc.User, describe(m))
		}
	}
	if !r.fl.apply {
		return rep
	}
	if len(rep.Moves) > 0 {
		if *log == nil {
			if err := os.MkdirAll(r.fl.logDir, 0o700); err != nil {
				rep.Err = err
				return rep
			}
			// One file per run, so that a revert puts back one run.
			l, err := jmapcore.OpenLog(filepath.Join(r.fl.logDir, "archive-sort-"+now.UTC().Format("20060102T150405Z")+".jsonl"))
			if err != nil {
				rep.Err = err
				return rep
			}
			*log = l
		}
		res, err := jmapcore.ApplyMoves(ctx, c, f, rep.Moves, jmapcore.ApplyOptions{Account: acc.User, Log: *log})
		rep.Moved, rep.Failed = res.Done, res.Failed
		for _, fl := range res.Failures {
			fmt.Fprintf(r.stderr, "  not moved %s: %s\n", fl.Email, fl.Reason)
		}
		if err != nil {
			rep.Err = err
		}
	}
	if rep.root != "" {
		// What stays archived, counted after the moves. Without a count the
		// metric has no sample for the account: a gap, not a stale number.
		if n, err := countMessages(ctx, c, rep.root); err == nil {
			rep.Archived, rep.archivedKnown = n, true
		} else {
			fmt.Fprintf(r.stderr, "jmap-archive-sort: %s: archive folder not counted: %v\n", acc.User, err)
		}
	}
	t := st.Totals[acc.User]
	if t == nil {
		t = &totals{}
		st.Totals[acc.User] = t
	}
	t.Moved += rep.Moved
	t.Failed += rep.Failed
	// The state moves on only when nothing was refused or failed, so that
	// the next run sees the same messages again. The messages the replay
	// could not run are counted then only: a run that is repeated would count
	// them again.
	if rep.Err == nil && rep.Failed == 0 {
		t.Errors += rep.Errors
		if rep.NewState != "" {
			st.Accounts[acc.User] = &accountState{EmailState: rep.NewState}
		}
	}
	return rep
}

// printAccount is quiet unless something was archived: the tool runs every
// minute, and an account without an archive folder has nothing to say.
func (r *runner) printAccount(rep *sortReport) {
	if rep.Err != nil {
		fmt.Fprintf(r.report, "== %s: error: %v\n", rep.User, rep.Err)
		return
	}
	if rep.Candidates == 0 {
		return
	}
	fmt.Fprintf(r.report, "== %s: %d archived, %d to sort, %d moved, %d failed\n", rep.User, rep.Candidates, rep.Planned, rep.Moved, rep.Failed)
	if !r.fl.apply {
		for _, p := range rep.Created {
			fmt.Fprintf(r.report, "   would make the folder %q\n", p)
		}
		keys := make([]string, 0, len(rep.Notes))
		for k := range rep.Notes {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(r.report, "   %6d  %s\n", rep.Notes[k], k)
		}
	}
	if rep.Errors > 0 {
		fmt.Fprintf(r.report, "   %6d  messages the replay could not run\n", rep.Errors)
	}
}

func (r *runner) writeMetrics(st *state, reports []*sortReport) error {
	label := func(user string) map[string]string {
		return map[string]string{"account": jmapcore.AccountLabel(user, r.cfg.HashAccountLabels, r.cfg.LabelSalt)}
	}
	users := make([]string, 0, len(st.Totals))
	for u := range st.Totals {
		users = append(users, u)
	}
	slices.Sort(users)
	counter := func(name, help string, value func(*totals) int) jmapcore.Metric {
		m := jmapcore.Metric{Name: name, Help: help, Type: jmapcore.Counter}
		for _, u := range users {
			m.Samples = append(m.Samples, jmapcore.Sample{Labels: label(u), Value: float64(value(st.Totals[u]))})
		}
		return m
	}
	var archivedSamples []jmapcore.Sample
	for _, rep := range reports {
		// An account that failed has no count to give: no sample, rather
		// than a stale zero.
		if rep.Err == nil && rep.archivedKnown {
			archivedSamples = append(archivedSamples, jmapcore.Sample{Labels: label(rep.User), Value: float64(rep.Archived)})
		}
	}
	jmapcore.SortSamples(archivedSamples)
	metrics := []jmapcore.Metric{
		{Name: "last_success_timestamp_seconds", Help: "End of the last run in which every account succeeded.", Type: jmapcore.Gauge,
			Samples: []jmapcore.Sample{{Value: float64(st.LastSuccess)}}},
		counter("moved_total", "Archived messages a rule filed elsewhere.", func(t *totals) int { return t.Moved }),
		counter("failed_total", "Moves the server refused.", func(t *totals) int { return t.Failed }),
		counter("errors_total", "Messages the replay could not run.", func(t *totals) int { return t.Errors }),
		{Name: "archived_messages", Help: "Messages in the archive folder after the run.", Type: jmapcore.Gauge, Samples: archivedSamples},
	}
	if r.fl.metrics == "-" {
		return jmapcore.WriteMetrics(r.stdout, r.fl.metricsPrefix, metrics)
	}
	return jmapcore.WriteMetricsFile(r.fl.metrics, r.fl.metricsPrefix, metrics)
}
