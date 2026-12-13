# jmap-core

A small JMAP client for mail tools, and `jmap-snooze`, a job that brings snoozed mail back to the Inbox when it is due. Go, standard library only, so there is no dependency to vendor or to bump. MIT licence.

JMAP is the mail protocol of RFC 8620 and RFC 8621. The library is written for and tested against [Stalwart](https://stalw.art), and it speaks to any server that follows the RFCs.

- [`jmap-snooze`](#jmap-snooze): snooze mail to a date. A mail program only has to put a message in a folder and set a keyword; the job does the rest, with the browser closed. The Bulwark webmail plugin [`bulwark-snooze`](https://github.com/tioan/bulwark-snooze) does exactly that.
- [The library](#the-library): session, folders, moves with a log and a revert, Prometheus text, accounts config.

## jmap-snooze

Run it from a timer every minute, for every account of a config. It needs nothing but JMAP.

**The contract with whatever snoozes a message** (the Bulwark plugin follows it, so does any program that files mail into a folder):

- The snooze folder (config `folder`, default `Snooze`) holds snoozed mail.
- A message in it comes back when its **keyword** is due: the keyword prefix (`keywordPrefix`, default `snooze-`), the date as `YYYYMMDD`, the letter `t` and the time as `HHMM`, **in UTC**, lower case: `snooze-20261220t0900`. The comparison ignores case, since JMAP keywords are case-insensitive and servers may fold them. There is no `$` in front: that namespace belongs to IANA. With several keywords, the latest counts.
- A message in a folder `YYYY-MM-DD` directly below the snooze folder comes back at `dateFolderHour` (default 8) of that date in `timeZone` (default UTC).
- A message in the snooze folder without a due time, or in another subfolder, is left alone and counted.
- Coming back means: into the Inbox (the mailbox with role `inbox`), unread (`$seen` off), the due keyword off, every other keyword kept, any other folder of the message kept.

### Run it

```sh
go install github.com/tioan/jmap-core/cmd/jmap-snooze@latest
jmap-snooze --config config.json                      # dry run: what would come back
jmap-snooze --config config.json --apply --log-dir D  # move; one log per run in D
```

`--expect N` with `--apply` stops unless the plan has exactly N moves (the number from a dry run). `--metrics FILE|-` writes Prometheus text for the node exporter's textfile collector; counters live in `D/state.json`. `--metrics-prefix` sets the metric names' prefix (default `jmap_snooze_`).

`--revert LOG` puts one log's moves back. Stop the timer first: the revert puts the mail back into the snooze folder with its due keyword, which is in the past, so the next run would bring it to the Inbox again. A message that is gone, or that was moved on since the logged run, is left alone and reported.

Exit status: 0 served, 1 complete but something failed (metrics written), 2 usage or config, 3 state or metrics could not be produced (including the expect brake). A wrapper that publishes the metrics should treat 1 as a good run.

### Config

JSON, unknown fields are refused:

```json
{
  "url": "https://mail.example.org",
  "apiBase": "http://127.0.0.1:8080",
  "accounts": [
    { "user": "a@example.org", "credential": "mail_a" },
    { "user": "b@example.org", "passwordEnv": "PASSWORD_B" }
  ],
  "folder": "Snooze",
  "keywordPrefix": "snooze-",
  "timeZone": "Europe/Berlin",
  "dateFolderHour": 8,
  "createFolder": true,
  "pruneDateFolders": true,
  "fold": "stalwart"
}
```

| Field | Meaning |
| --- | --- |
| `url` | The server, as it announces itself in `/.well-known/jmap`. |
| `apiBase` | Optional: where this host reaches the server (for example loopback), when the announced address is not reachable from here. |
| `accounts` | `user` and exactly one of `credential` (a systemd credential, a file of that name in `$CREDENTIALS_DIRECTORY`), `passwordFile`, `passwordEnv`. |
| `folder` | The snooze folder, a path. An account without it is skipped unless `createFolder` is set. |
| `keywordPrefix` | Default `snooze-`. |
| `timeZone`, `dateFolderHour` | When a date folder is due. |
| `createFolder` | Make the snooze folder where it is missing. |
| `pruneDateFolders` | Remove the empty folder of a day that is over. The server never removes one with mail in it. |
| `fold` | `exact` (default) or `stalwart`: how two folder names are compared. Stalwart compares per path component, case-insensitive and trimmed. |
| `hashAccountLabels`, `labelSalt` | Label metrics with a salted hash of the address instead of the address. This keeps addresses out of a casual look at the metrics; it is not anonymisation. |

### Metrics

With prefix `mail_snooze_` the metric names are: `last_run_timestamp_seconds`, `last_success_timestamp_seconds`, `waiting_messages`, `unscheduled_messages`, `returned_total`, `errors_total` (the last four per account). The exact output of a run is `cmd/jmap-snooze/testdata/metrics.golden`.

## The library

```go
c, err := jmapcore.New(ctx, jmapcore.Options{
	URL:     "https://mail.example.org", // what the server announces
	APIBase: "http://127.0.0.1:8080",    // where this tool reaches it
	Auth:    jmapcore.BasicAuth(user, password),
})
folders, err := jmapcore.LoadFolders(ctx, c, jmapcore.FoldStalwart)
ids, err := c.Query(ctx, map[string]any{"inMailbox": inbox})
res, err := jmapcore.ApplyMoves(ctx, c, folders, moves, jmapcore.ApplyOptions{Account: user, Log: log})
```

A dry run builds the `[]Move` and prints it; a real run checks it with `CheckExpect(len(moves), expected)` before `ApplyMoves`.

| File | What it is |
| --- | --- |
| `client.go` | `Client`: session from `/.well-known/jmap`, `apiUrl` and redirects rebased onto an API base, one kept-alive connection, retry when the server says "busy", problem details in errors, `Call`, `Invoke`, `Query`, `GetAll`, `Download`. |
| `folders.go` | `Folders`: mailboxes by id, path and role, `Subtree`, `CreatePath`. `FoldExact` (default) and `FoldStalwart` decide when two folder names are the same. |
| `moves.go` | `ApplyMoves`, `RevertMoves`, `Log`, `CheckExpect`: changes to `mailboxIds` and keywords, one synced log line per move, the brake that stops a run whose plan has another size than the dry run's. |
| `metrics.go` | `WriteMetrics`, `WriteMetricsFile`, `AccountLabel`: Prometheus text for the textfile collector, prefix chosen by the tool. |
| `accounts.go` | `Config`, `LoadConfig`, `ResolveAccounts`. |
| `internal/fakejmap/` | The in-memory JMAP server of the tests. |

### Decisions worth knowing

- **Credentials stay on the session's host.** Redirects are followed by hand. The client sends the `Authorization` header only to the host of the session URL and to the hosts the session itself names (`apiUrl`, `downloadUrl`). A redirect to any other host fails with an error.
- **`DownloadURL` is not rebased in `Session()`:** it is a template, and rewriting would escape its `{braces}`. `Download` rebases the finished URL.
- **Names are compared exactly by default.** RFC 8621 does not make folder names case-insensitive; Stalwart does. Pass `FoldStalwart` when the tool must agree with Stalwart about which folder a name means.
- **Stale connections:** a request that fails with a closed connection is sent once more on a fresh one, but not a call that creates objects (a `create` argument): the server may have processed it before the answer was lost, and a second try would make a second folder. That call fails with "not sent again". `Folders.CreatePath` then reloads the folders and takes the one the first try made. A busy answer is retried after `Options.BusyWaits` (default 0.5 s up to 60 s, eight tries); an empty non-nil slice switches it off.
- **Folder names are used as given.** `CreatePath` refuses a name with spaces around it instead of trimming it, since `ByPath` would not find the folder again with the path the caller passed.
- **Keywords:** `Move.Keywords` are set, `Move.RemoveKeywords` are taken off. List only what is missing in the first and only what is there in the second: a revert unsets the first list and sets the second again, so a keyword the message already had would be lost by it. A keyword in both lists is an error, found before the first change.
- **No default paths.** Log, state and metrics files are where the caller puts them. Logs and state are created with mode 0600, metrics files with 0644.
- **A client is not safe for concurrent use.** Servers count concurrent requests per account, and the owner's other clients count too.

### Move log

One JSON line per move, written and synced before the next move:

```json
{"account":"a@example.org","email":"M1","removed":{"mbx4":"Snooze"},"added":{"mbx2":"Archive"},"kept":{"mbx1":"Inbox"},"keywords":["$answered"],"keywordsRemoved":["$seen"]}
{"account":"a@example.org","created_folder":"Archive/2026","id":"mbx3"}
```

`removed`, `added` and `kept` map mailbox ids to their paths at the time of the move. `kept` are the mailboxes the message stayed in and a revert must still find it in, for example the Inbox of a message that was in it and in the snooze folder. `kept`, `keywords` and `keywordsRemoved` are left out when empty, so logs of the first version of the format stay valid.

`RevertMoves` reverses the lines of one account, newest first, and leaves created folders in place. It leaves a message alone that is gone or no longer in every mailbox the move added or kept (someone filed it on since) and lists it in `Skipped`: a revert must not undo what was decided after the logged run. Keep one log to one run, so that a revert undoes one run; `jmap-snooze` does. A line that is not JSON stops the revert before anything changes.

## Tests

```sh
go vet ./... && go test -race ./...
```

The fake server is strict where a lenient one would hide mistakes: it rejects a patch path with an unescaped `/` or `~`, a query that is not sorted oldest first, and a `get` over the page limit it announced. It can also close the connection after it processed a call, without an answer. `UPDATE_GOLDEN=1 go test ./cmd/...` rewrites `testdata/metrics.golden`.

## Licence

MIT, see `LICENSE`.
