// jmap-snooze brings snoozed mail back to the Inbox when it is due.
//
// A snoozed message sits in the snooze folder with a keyword that carries its
// due time (see snooze.go), or in a folder named after a date below it. Run
// from a timer every minute, the tool moves what is due to the Inbox, unread
// and without the keyword, for every account of its config.
//
//	jmap-snooze --config FILE                     dry run: what would come back
//	jmap-snooze --config FILE --apply --log-dir D moves; a log line per move
//	jmap-snooze --config FILE --apply --expect N --log-dir D
//	                                              moves only if the plan has N
//	jmap-snooze --config FILE --revert LOG        puts a log's moves back
//
// With --metrics FILE (or - for standard output) a run writes Prometheus
// text for the node exporter's textfile collector, with counters that
// persist across runs in --log-dir.
//
// Exit status:
//
//	0  every account was served
//	1  the run is complete but an account or a move failed; the metrics, if
//	   asked for, were written and say so (errors_total)
//	2  wrong usage or config; nothing was done
//	3  the run could not produce what it was asked for: the expect brake
//	   held, or state or metrics could not be written; no metrics came out
//
// A wrapper that publishes the metrics treats 1 as a good run and 2 and
// above as a failure, so a broken run never replaces the file with nothing.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // zone names work on hosts without /usr/share/zoneinfo

	jmapcore "github.com/tioan/jmap-core"
)

// config is the JSON file of a run: the shared part (server, accounts) and
// the snooze options. Unknown fields are an error.
type config struct {
	jmapcore.Config
	// Folder is the snooze folder (a path). Default "Snooze". An account
	// without it is skipped: making the folder is the host's job.
	Folder string `json:"folder"`
	// KeywordPrefix starts the due keyword. Default "snooze-".
	KeywordPrefix string `json:"keywordPrefix"`
	// TimeZone decides when a date folder is due. Default "UTC".
	TimeZone string `json:"timeZone"`
	// CreateFolder makes the snooze folder in an account that has none.
	// Without it such an account is skipped.
	CreateFolder bool `json:"createFolder"`
	// DateFolderHour is the hour of its date at which a date folder comes
	// back. Default 8.
	DateFolderHour *int `json:"dateFolderHour"`
	// PruneDateFolders removes the empty folder of a day that is over.
	PruneDateFolders bool `json:"pruneDateFolders"`
	// Fold is how folder names are compared: "exact" (default) or
	// "stalwart".
	Fold string `json:"fold"`
	// HashAccountLabels puts a salted hash instead of the address into the
	// account label of the metrics; LabelSalt is the salt.
	HashAccountLabels bool   `json:"hashAccountLabels"`
	LabelSalt         string `json:"labelSalt"`
}

var keywordPrefixOK = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// settings validates the options and fills in the defaults.
func (c *config) settings() (settings, error) {
	s := settings{
		Folder:           c.Folder,
		KeywordPrefix:    strings.ToLower(c.KeywordPrefix),
		DateFolderHour:   8,
		PruneDateFolders: c.PruneDateFolders,
		CreateFolder:     c.CreateFolder,
	}
	if s.Folder == "" {
		s.Folder = "Snooze"
	}
	if s.KeywordPrefix == "" {
		s.KeywordPrefix = "snooze-"
	}
	if !keywordPrefixOK.MatchString(s.KeywordPrefix) {
		return s, fmt.Errorf("keywordPrefix %q: letters, digits, . _ - only, and not starting with $ or -", c.KeywordPrefix)
	}
	if c.DateFolderHour != nil {
		if *c.DateFolderHour < 0 || *c.DateFolderHour > 23 {
			return s, fmt.Errorf("dateFolderHour %d is not an hour of the day", *c.DateFolderHour)
		}
		s.DateFolderHour = *c.DateFolderHour
	}
	zone := c.TimeZone
	if zone == "" {
		zone = "UTC"
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return s, fmt.Errorf("timeZone %q: %w", zone, err)
	}
	s.Location = loc
	switch c.Fold {
	case "", "exact":
		s.Fold = jmapcore.FoldExact
	case "stalwart":
		s.Fold = jmapcore.FoldStalwart
	default:
		return s, fmt.Errorf("fold %q: exact or stalwart", c.Fold)
	}
	if c.URL == "" || len(c.Accounts) == 0 {
		return s, errors.New("the config needs url and at least one account")
	}
	return s, nil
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

// runFlags are the command line of one run.
type runFlags struct {
	config        string
	apply         bool
	expect        int
	revert        string
	logDir        string
	metrics       string
	metricsPrefix string
	accounts      []string
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func (a app) run(ctx context.Context, args []string) int {
	var fl runFlags
	var only stringList
	fs := flag.NewFlagSet("jmap-snooze", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	fs.StringVar(&fl.config, "config", "", "JSON config file (required)")
	fs.BoolVar(&fl.apply, "apply", false, "move what is due (default: only report)")
	fs.IntVar(&fl.expect, "expect", -1, "with --apply: stop unless the plan has exactly this many moves")
	fs.StringVar(&fl.revert, "revert", "", "put the moves of this log back")
	fs.StringVar(&fl.logDir, "log-dir", "", "directory for the move logs and the state of the counters (needed with --apply)")
	fs.StringVar(&fl.metrics, "metrics", "", "with --apply: write Prometheus text to this file, or - for standard output")
	fs.StringVar(&fl.metricsPrefix, "metrics-prefix", "jmap_snooze_", "prefix of the metric names")
	fs.Var(&only, "account", "only this account (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fl.accounts = only
	if fl.config == "" {
		fmt.Fprintln(a.stderr, "jmap-snooze: --config is required")
		return 2
	}
	if fl.apply && fl.revert != "" {
		fmt.Fprintln(a.stderr, "jmap-snooze: --apply and --revert do not go together")
		return 2
	}
	if fl.apply && fl.logDir == "" {
		fmt.Fprintln(a.stderr, "jmap-snooze: --apply needs --log-dir")
		return 2
	}
	if fl.metrics != "" && !fl.apply {
		fmt.Fprintln(a.stderr, "jmap-snooze: --metrics needs --apply: a dry run does not count")
		return 2
	}
	if fl.expect >= 0 && !fl.apply {
		fmt.Fprintln(a.stderr, "jmap-snooze: --expect needs --apply")
		return 2
	}

	var cfg config
	if err := jmapcore.LoadConfig(fl.config, &cfg); err != nil {
		fmt.Fprintf(a.stderr, "jmap-snooze: %v\n", err)
		return 2
	}
	s, err := cfg.settings()
	if err != nil {
		fmt.Fprintf(a.stderr, "jmap-snooze: %v\n", err)
		return 2
	}
	accounts, err := jmapcore.ResolveAccounts(cfg.Accounts, a.credentialsDir)
	if err != nil {
		fmt.Fprintf(a.stderr, "jmap-snooze: %v\n", err)
		return 2
	}
	if len(fl.accounts) > 0 {
		var kept []jmapcore.Account
		for _, acc := range accounts {
			for _, want := range fl.accounts {
				if acc.User == want {
					kept = append(kept, acc)
				}
			}
		}
		if len(kept) == 0 {
			fmt.Fprintln(a.stderr, "jmap-snooze: none of the --account names is in the config")
			return 2
		}
		accounts = kept
	}

	// The report goes to standard output, except when that carries metrics.
	report := a.stdout
	if fl.metrics == "-" {
		report = a.stderr
	}
	r := &runner{app: a, cfg: &cfg, set: s, fl: fl, accounts: accounts, report: report}
	if fl.revert != "" {
		return r.revertAll(ctx)
	}
	return r.snoozeAll(ctx)
}

// runner is one run over all accounts.
type runner struct {
	app
	cfg      *config
	set      settings
	fl       runFlags
	accounts []jmapcore.Account
	report   io.Writer
}

// client is a logged-in client and the folders of one account.
func (r *runner) connect(ctx context.Context, acc jmapcore.Account) (*jmapcore.Client, *jmapcore.Folders, error) {
	c, err := jmapcore.New(ctx, jmapcore.Options{URL: r.cfg.URL, APIBase: r.cfg.APIBase, Auth: acc.Auth})
	if err != nil {
		return nil, nil, err
	}
	f, err := jmapcore.LoadFolders(ctx, c, r.set.Fold)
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
			fmt.Fprintf(r.stderr, "jmap-snooze: %s: %v\n", acc.User, err)
			failed = true
			continue
		}
		res, err := jmapcore.RevertMoves(ctx, c, acc.User, r.fl.revert)
		if err != nil {
			fmt.Fprintf(r.stderr, "jmap-snooze: %s: %v\n", acc.User, err)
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

// accountRun is what one account did in a run.
type accountRun struct {
	user     string
	client   *jmapcore.Client
	folders  *jmapcore.Folders
	plan     *plan
	returned int
	errors   int
	pruned   int
	// madeFolder is set when this run made the snooze folder.
	madeFolder bool
	err        error
}

func (r *runner) snoozeAll(ctx context.Context) int {
	now := r.now()
	var runs []*accountRun
	total := 0
	for _, acc := range r.accounts {
		ar := &accountRun{user: acc.User}
		runs = append(runs, ar)
		c, f, err := r.connect(ctx, acc)
		if err == nil {
			ar.client, ar.folders = c, f
			ar.plan, err = planAccount(ctx, c, f, r.set, now)
		}
		if err != nil {
			ar.err = err
			ar.errors++
			continue
		}
		total += len(ar.plan.Moves)
	}

	if r.fl.apply {
		if err := jmapcore.CheckExpect(total, r.fl.expect); err != nil {
			fmt.Fprintf(r.stderr, "jmap-snooze: %v\n", err)
			return exitNoOutput
		}
		r.applyAll(ctx, runs, now)
	}

	failed := false
	for _, ar := range runs {
		r.printAccount(ar)
		if ar.err != nil || ar.errors > 0 {
			failed = true
		}
	}
	if !r.fl.apply {
		fmt.Fprintf(r.report, "== total returns: %d (dry run, nothing changed)\n", total)
	}
	if r.fl.apply {
		if err := r.writeStateAndMetrics(runs, now, !failed); err != nil {
			fmt.Fprintf(r.stderr, "jmap-snooze: %v\n", err)
			return exitNoOutput
		}
	}
	if failed {
		return 1
	}
	return 0
}

// exitNoOutput is the exit status of a run that could not produce its state
// or metrics (see the exit status in the package documentation).
const exitNoOutput = 3

// applyAll carries out the plans: the moves of every account with a log, then
// the empty date folders.
func (r *runner) applyAll(ctx context.Context, runs []*accountRun, now time.Time) {
	var log *jmapcore.Log
	var logPath string
	defer func() {
		if log != nil {
			log.Close()
		}
	}()
	for _, ar := range runs {
		if ar.err != nil || ar.plan == nil {
			continue
		}
		if ar.plan.MakeFolder {
			if _, _, err := ar.folders.CreatePath(ctx, r.set.Folder); err != nil {
				ar.err, ar.errors = err, ar.errors+1
			} else {
				ar.madeFolder = true
			}
			continue
		}
		if len(ar.plan.Moves) > 0 {
			if log == nil {
				if err := os.MkdirAll(r.fl.logDir, 0o700); err != nil {
					ar.err, ar.errors = err, ar.errors+1
					continue
				}
				// One file per run that moved something, none for a run
				// that did not: a revert of a log then covers exactly one
				// run, not a month of mail that has been handled since.
				logPath = filepath.Join(r.fl.logDir, "snooze-"+now.UTC().Format("20060102T150405Z")+".jsonl")
				l, err := jmapcore.OpenLog(logPath)
				if err != nil {
					ar.err, ar.errors = err, ar.errors+1
					continue
				}
				log = l
			}
			res, err := jmapcore.ApplyMoves(ctx, ar.client, ar.folders, ar.plan.Moves, jmapcore.ApplyOptions{Account: ar.user, Log: log})
			ar.returned = res.Done
			ar.errors += res.Failed
			if err != nil {
				ar.err = err
				ar.errors++
			}
		}
		if ar.err == nil && len(ar.plan.Prune) > 0 {
			ar.pruned, ar.err = pruneFolders(ctx, ar.client, ar.plan.Prune)
			if ar.err != nil {
				ar.errors++
			}
		}
	}
	if logPath != "" {
		fmt.Fprintf(r.report, "== log: %s (revert with --revert %s)\n", logPath, logPath)
	}
}

// pruneFolders removes empty folders, never with their messages: a folder
// that got a message since the plan stays (the server refuses). It returns
// how many are gone.
func pruneFolders(ctx context.Context, c *jmapcore.Client, folders []folderToPrune) (int, error) {
	ids := make([]string, len(folders))
	for i, f := range folders {
		ids[i] = f.ID
	}
	res, err := jmapcore.Invoke[struct {
		Destroyed []string `json:"destroyed"`
	}](ctx, c, jmapcore.CapMail, "Mailbox/set", map[string]any{"destroy": ids, "onDestroyRemoveEmails": false})
	if err != nil {
		return 0, err
	}
	return len(res.Destroyed), nil
}

func (r *runner) printAccount(ar *accountRun) {
	if ar.err != nil {
		fmt.Fprintf(r.report, "== %s: error: %v\n", ar.user, ar.err)
		return
	}
	p := ar.plan
	if p.MakeFolder {
		if r.fl.apply {
			fmt.Fprintf(r.report, "== %s: made the folder %q\n", ar.user, r.set.Folder)
		} else {
			fmt.Fprintf(r.report, "== %s: would make the folder %q\n", ar.user, r.set.Folder)
		}
		return
	}
	if p.Skipped != "" {
		if !r.fl.apply {
			fmt.Fprintf(r.report, "== %s: skipped: %s\n", ar.user, p.Skipped)
		}
		return
	}
	// A run every minute stays quiet unless something happened.
	if r.fl.apply && len(p.Moves) == 0 && len(p.Prune) == 0 && ar.errors == 0 {
		return
	}
	line := fmt.Sprintf("== %s: %d due, %d waiting, %d without a due time", ar.user, len(p.Moves), p.Waiting, p.Unscheduled)
	if r.fl.apply {
		line += fmt.Sprintf(", %d returned, %d failed", ar.returned, ar.errors)
		if len(p.Prune) > 0 {
			line += fmt.Sprintf(", %d empty date folders removed", ar.pruned)
		}
	} else if len(p.Prune) > 0 {
		line += fmt.Sprintf(", %d empty date folders to remove", len(p.Prune))
	}
	fmt.Fprintln(r.report, line)
}

// state is what persists between runs: the counters of the metrics.
type state struct {
	Accounts    map[string]*counters `json:"accounts"`
	LastSuccess int64                `json:"lastSuccess"`
}

type counters struct {
	Returned int `json:"returned"`
	Errors   int `json:"errors"`
}

func (r *runner) writeStateAndMetrics(runs []*accountRun, now time.Time, clean bool) error {
	path := filepath.Join(r.fl.logDir, "state.json")
	st := state{Accounts: map[string]*counters{}}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &st); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if st.Accounts == nil {
			st.Accounts = map[string]*counters{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, ar := range runs {
		c := st.Accounts[ar.user]
		if c == nil {
			c = &counters{}
			st.Accounts[ar.user] = c
		}
		c.Returned += ar.returned
		c.Errors += ar.errors
	}
	if clean {
		st.LastSuccess = now.Unix()
	}
	if err := os.MkdirAll(r.fl.logDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if r.fl.metrics == "" {
		return nil
	}

	label := func(user string) map[string]string {
		return map[string]string{"account": jmapcore.AccountLabel(user, r.cfg.HashAccountLabels, r.cfg.LabelSalt)}
	}
	var waiting, unscheduled, returned, errs []jmapcore.Sample
	for _, ar := range runs {
		w, u := 0, 0
		if ar.plan != nil {
			w, u = ar.plan.Waiting, ar.plan.Unscheduled
		}
		waiting = append(waiting, jmapcore.Sample{Labels: label(ar.user), Value: float64(w)})
		unscheduled = append(unscheduled, jmapcore.Sample{Labels: label(ar.user), Value: float64(u)})
		c := st.Accounts[ar.user]
		returned = append(returned, jmapcore.Sample{Labels: label(ar.user), Value: float64(c.Returned)})
		errs = append(errs, jmapcore.Sample{Labels: label(ar.user), Value: float64(c.Errors)})
	}
	metrics := []jmapcore.Metric{
		{Name: "last_run_timestamp_seconds", Help: "Start of the last run.", Type: jmapcore.Gauge,
			Samples: []jmapcore.Sample{{Value: float64(now.Unix())}}},
		{Name: "last_success_timestamp_seconds", Help: "Start of the last run in which every account succeeded.", Type: jmapcore.Gauge,
			Samples: []jmapcore.Sample{{Value: float64(st.LastSuccess)}}},
		{Name: "waiting_messages", Help: "Snoozed messages that are not due yet.", Type: jmapcore.Gauge, Samples: waiting},
		{Name: "unscheduled_messages", Help: "Messages in the snooze folder without a due time, left alone.", Type: jmapcore.Gauge, Samples: unscheduled},
		{Name: "returned_total", Help: "Messages brought back to the Inbox.", Type: jmapcore.Counter, Samples: returned},
		{Name: "errors_total", Help: "Accounts that failed and moves the server refused.", Type: jmapcore.Counter, Samples: errs},
	}
	for _, m := range metrics {
		jmapcore.SortSamples(m.Samples)
	}
	if r.fl.metrics == "-" {
		return jmapcore.WriteMetrics(r.stdout, r.fl.metricsPrefix, metrics)
	}
	return jmapcore.WriteMetricsFile(r.fl.metrics, r.fl.metricsPrefix, metrics)
}
