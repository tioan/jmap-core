# jmap-core

A small JMAP client for mail tools, `jmap-snooze`, a job that brings snoozed mail back to the Inbox when it is due, `jmap-archive-sort`, which sorts archived mail with the account's Sieve rules, and `jmap-feed`, which serves newsletters as Atom feeds. Go, standard library only, so there is no dependency to vendor or to bump. MIT licence.

JMAP is the mail protocol of RFC 8620 and RFC 8621. The library is written for and tested against [Stalwart](https://stalw.art), and it speaks to any server that follows the RFCs.

- [`jmap-snooze`](#jmap-snooze): snooze mail to a date. A mail program only has to put a message in a folder and set a keyword; the job does the rest, with the browser closed. The Bulwark webmail plugin [`bulwark-snooze`](https://github.com/tioan/bulwark-snooze) does exactly that.
- [`jmap-archive-sort`](#jmap-archive-sort): sort what the user archives with the account's own Sieve rules, given a program that runs a Sieve script.
- [`jmap-feed`](#jmap-feed): newsletters from a mail folder as one Atom feed each, with a small web interface behind an OpenID Connect login, safe to run in public.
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

## jmap-archive-sort

A mail program archives a message by moving it into the archive folder. Run this from a timer every minute: it replays the account's active Sieve script, every rule, on what reached the archive folder since the last run. A message a rule files elsewhere moves there. A message the rules keep, or file into the Inbox, stays archived. `discard`, `reject`, `redirect`, `vacation` and `notify` are counted and never done.

**It needs a replay program.** The Sieve script is run by a separate program that is not part of this repository (a Sieve interpreter must come from somewhere; this tool only drives one). The tool starts it once per account, as `sieve-replay` from the `PATH`, or the `replay` field of the config, or `--replay`. The protocol is one JSON object per line on standard input, one JSON answer per message on standard output:

```
{"setup":{"user":"a@example.org","active":"main","scripts":{"main":"<text>"},"globals":{"name":"<text>"},"mailboxes":["Inbox","Archive","Invoices"]}}
{"message":"M1","size":1234,"from":"s@example.net","to":"a@example.org"}
<1234 bytes of the message>
{"add_mailbox":"New/Sub"}
```

The answer to a message line is `{"message":"M1","actions":[{"type":"fileinto","folder":"Invoices","create":false,"mailbox_id":"","special_use":"","flags":[]}]}`, or `{"message":"M1","error":"text"}` when the script could not run. `type` is `keep`, `fileinto`, `discard`, `reject`, `redirect`, `vacation` or `notify`. `add_mailbox` tells the program about a folder that a `fileinto :create` of this run made; it gets no answer. The tests use their own test binary as the replay program, with a few rules on the subject of a message.

**The archive folder** is the mailbox with the `archive` role, else the top-level folder named `Archive` (names compared as Stalwart compares them: trimmed, without case; a subfolder of that name is not it). An account with neither is skipped quietly.

**What is read.** The Email state per account is kept in `archive-sort-state.json` in `--log-dir`. A later run asks `Email/changes` and looks only at changed messages that are in the archive folder. Without a state, or when the server lost it (`cannotCalculateChanges`), it reads the whole folder once. The state moves on only when no move failed, so a refused move is tried again.

**Envelope.** The server's envelope is not stored with a message, so the tool takes the recipient from the topmost `Delivered-To` header, else from the first `Received: ... for <address>;`, and the sender from `Return-Path`. A leading `From ` line (a message saved from a mailbox file) is skipped. The parse stops at the first malformed header line. A script that tests the envelope sees the nearest guess.

```sh
go install github.com/tioan/jmap-core/cmd/jmap-archive-sort@latest
jmap-archive-sort --config config.json                          # dry run: what would move
jmap-archive-sort --config config.json --list                   # and one line per planned move
jmap-archive-sort --config config.json --apply --log-dir D      # move; one log per run in D
jmap-archive-sort --config config.json --apply --log-dir D --metrics FILE
jmap-archive-sort --config config.json --revert LOG
```

The config is the one of `jmap-snooze` for `url`, `apiBase` and `accounts`, plus `replay` (the program), `globals` (name to the file with the text of a global script an account script includes), `hashAccountLabels` and `labelSalt`. Unknown fields are refused, so a deployment that shares one config file with another tool gives this one its own file. `--replay` and `--global NAME=FILE` override the config, `--account USER` limits a run (repeatable), `--metrics-prefix` sets the prefix of the metric names (default `jmap_archive_sort_`).

- **One log per run that moved something:** `D/archive-sort-<UTC time>.jsonl`. `--revert LOG` puts that run back. Stop the timer first: a reverted message is in the archive folder again and changed, so the next run would sort it again. A message that was moved on since is left alone and reported.
- **Old logs are the caller's to prune.** A timer every minute can leave one log file per minute in which something moved; nothing removes them. Delete the ones you will not revert (for example those older than a few days) with a cron job or a `systemd-tmpfiles` rule on `--log-dir`. `jmap-snooze` writes its logs the same way.
- **A failing account does not stop the others.** The run exits 1, metrics are written, and the heartbeat `last_success_timestamp_seconds` stays where it was. A run limited with `--account` never sets the heartbeat.
- **A `fileinto :create` with an unusable name** (an empty part, as in `a//b`) files into the Inbox and is counted as a missing folder, so it does not fail the account at every run.
- **Metrics:** `last_success_timestamp_seconds`, then per account `moved_total`, `failed_total`, `errors_total` (messages the replay could not run, counted when the run completed) and `archived_messages` (no sample when the folder could not be counted).
- **Exit status:** 0 served, 1 an account or a move failed, 2 usage or config, 3 state or metrics could not be written.

## jmap-feed

Newsletters as feeds. Give newsletters an address of their own (an alias, or a `+tag` of yours), let a Sieve rule file them into a folder (`Newsletters` by default), and `jmap-feed` reads that folder over JMAP and serves one Atom feed per newsletter for a feed reader such as Miniflux. No second mail server: the mail arrives, is filtered for spam and stays where it is. A small web interface lists the newsletters with their feed addresses, adds and edits their rules, previews their mails and exports all feeds as OPML.

It is one service: a web server and a loop that reads the mail every `interval`. It is meant to be reachable from the internet, behind a TLS reverse proxy; see [Running it in public](#running-it-in-public).

**Rules.** A newsletter takes the mail in the folder (or a subfolder) that matches one of:

- the sender's address (`from`), or the sender's domain and its subdomains (`domain`);
- the `+tag` of a recipient address in To or Cc (`tag`): `me+shop@example.org` has the tag `shop`;
- a subfolder of the newsletter folder (`folder`), for mail a Sieve rule already sorted.

A mail goes to the first newsletter, in the order of the list, that takes it. Mail that none takes is listed by sender on the main page, with a link that makes a newsletter from it. Afterwards a newsletter's mail stays as it is, is marked read, or is moved to a folder outside the newsletter folder. A moved mail stays in its feed: the move sets the keyword `jmap-feed` on it, and of the folder it was moved to only mail with that keyword is read, for the newsletter's rule. Other mail in that folder is never published, even when it matches the rule (an archived security notice of the same sender, say). Removing the keyword takes a mail out of the feed.

**What the feeds are made of.** Each read fetches the headers of the mail in the folders and the bodies of the newest `maxEntries` mails per newsletter that it does not have yet. The server decodes MIME and charsets (`fetchHTMLBodyValues`); the tool sanitises the HTML (below) and keeps the result in memory only. Nothing of the mail is written to disk. After a restart the feeds answer 503 with `Retry-After` until the first read is done, so a reader does not see them empty. A failed read keeps the feeds of the last good one.

**Sanitising.** The mail's HTML is taken apart and written anew from an allowlist of elements and attributes. Scripts, styles, forms, frames, objects, SVG, comments, event handlers and `style` attributes are removed, links keep only http, https and mailto, images only http and https. Images of at most one pixel (tracking pixels) are removed; `stripImages` removes all images. Inline images (`cid:`) are not shown. Plain-text mail becomes paragraphs with clickable links. The preview shows a mail in a sandboxed frame whose policy forbids scripts, so that even a mistake of the sanitiser would not run code in the interface.

### Run it

```sh
go install github.com/tioan/jmap-core/cmd/jmap-feed@latest
jmap-feed --config config.json --check   # config, provider discovery, the URLs to register
jmap-feed --config config.json --once    # read every account once, print what was found
jmap-feed --config config.json           # serve
```

`--once` carries out the actions (mark read, move) as a normal read does. Without `--config` the config is `$XDG_CONFIG_HOME/jmap-feed/config.json`. The newsletters (rules, titles, feed tokens) are kept in `newsletters.json` (mode 0600) in `stateDir`, else `$STATE_DIRECTORY` (systemd's `StateDirectory=`), else `$XDG_STATE_HOME/jmap-feed`. Exit status: 0 stopped by a signal, or `--check`/`--once` worked; 1 a listener, the provider or a read of `--once` failed; 2 usage or config.

### Config

```json
{
  "url": "https://mail.example.org",
  "apiBase": "http://127.0.0.1:8080",
  "accounts": [
    { "user": "a@example.org", "credential": "mail_a", "subject": "2f1c6e0a-..." },
    { "user": "b@example.org", "credential": "mail_b", "subject": "93d0a4b1-..." }
  ],
  "folder": "Newsletters",
  "fold": "stalwart",
  "publicUrl": "https://feeds.example.org",
  "listen": "127.0.0.1:8081",
  "metricsListen": "127.0.0.1:9180",
  "trustedProxies": ["127.0.0.1", "::1"],
  "oidc": {
    "issuer": "https://id.example.org",
    "clientId": "jmap-feed",
    "clientSecretCredential": "oidc_secret",
    "userGroups": ["feeds"],
    "adminGroups": ["admins"]
  }
}
```

| Field | Meaning |
| --- | --- |
| `url`, `apiBase` | The mail server, as for `jmap-snooze`. |
| `accounts` | `user` and its password source as for `jmap-snooze`, plus who owns the account: `subject`, the OIDC `sub` of the owner's login (required with `oidc`), or `remoteUser` (required with `trustedHeader`). One login owns at most one account. |
| `folder` | Where newsletters arrive, with its subfolders. Default `Newsletters`. An account without it shows an error on the status page; making it is the job of whoever sets up the Sieve rule. |
| `fold` | `exact` (default) or `stalwart`, as for `jmap-snooze`. |
| `interval` | Between two reads, default `5m`, at least `30s`. Adding or changing a newsletter, and "Read now", start a read at once. |
| `maxEntries` | Mails per feed, newest first, default 50 (1 to 500). |
| `stripImages` | Remove all images from feeds and previews. |
| `publicUrl` | Scheme and host the interface and the feeds are reached at. https; http only for `localhost`. |
| `listen` | The interface and the feeds, default `127.0.0.1:8080`. |
| `metricsListen` | Prometheus text at `/metrics`, default `127.0.0.1:9180`, `off` to switch it off. Never served on `listen`. |
| `metricsPrefix`, `hashAccountLabels`, `labelSalt` | As for `jmap-snooze`; default prefix `jmap_feed_`. |
| `trustedProxies` | Addresses or CIDRs whose `X-Forwarded-For` is believed, for the client address of rate limits and logs. |
| `sessionIdle`, `sessionMax` | A login ends after so long without a request, and after so long in all. Defaults `8h` and `168h`. |
| `oidc` | `issuer`, `clientId`, exactly one of `clientSecretCredential`, `clientSecretFile`, `clientSecretEnv`; `scopes` (default `profile email groups`, `openid` is always asked), `groupsClaim` (default `groups`), `userGroups`, `adminGroups`. |
| `trustedHeader` | Instead of `oidc`: `proxies` (required), `userHeader` (default `Remote-User`), `groupsHeader` (default `Remote-Groups`, comma separated), `userGroups`, `adminGroups`. |
| `stateDir` | Overrides where `newsletters.json` is kept. |

Unknown fields are refused.

### Login

**OpenID Connect** (`oidc`): the authorization code flow with PKCE (S256), `state` and `nonce`, the provider found by discovery, the ID token's signature checked against the provider's keys (RS, PS, ES and EdDSA algorithms; never `none` or HMAC), its issuer, audience, authorized party, times and nonce. The client authenticates with `client_secret_basic`, or `client_secret_post` when the provider offers only that. Register at the provider, for a confidential client:

- redirect URL `<publicUrl>/auth/callback`,
- post-logout redirect URL `<publicUrl>/logged-out` (logout goes to the provider's `end_session_endpoint` when it has one).

`--check` prints both. Nothing in the code is specific to one provider.

**Who may log in.** Without `userGroups` and `adminGroups` every user of the issuer may log in; with them, only members (the `groupsClaim` of the ID token, else of userinfo). An admin also sees the status of every account. A login maps to a mail account by its `subject` only. The `sub` claim is set by the provider and cannot be changed by the user, unlike an email address, so a user cannot reach another account by changing their profile. A login without an account sees a page with its `sub` to give to the administrator.

**Trusted header** (`trustedHeader`), off by default: for a reverse proxy that logs users in itself. The header counts only on connections from `proxies`; from any other address it is ignored. The proxy must remove or overwrite the user and groups headers a client sends (`Remote-User`, `Remote-Groups` or the names configured) on every path to the interface, also those it does not protect, or anyone can claim any user. With `proxies` on loopback (`127.0.0.1`, `::1`), every process on the host can connect directly and claim any user: use it only on a host where no untrusted user or service runs, or put `listen` on an address only the proxy can reach.

**Sessions** live in memory: a random id in the cookie `__Host-jmap-feed` (`Secure`, `HttpOnly`, `SameSite=Lax`, `Path=/`), the server keeps only its hash. A login always gets a new id. After a restart everyone logs in again, which with a provider session is a redirect and back.

### Running it in public

- **Feed addresses carry a secret.** A feed reader cannot log in, so a feed URL is `<publicUrl>/atom/<id>/<token>` with 256 random bits in the token. A wrong token and an unknown id both answer 404; the token is compared in constant time. "New feed address" on a newsletter's page replaces the token, and the old URL stops working. A URL is like a password: keep it out of access logs that others read (or strip the path there).
- **Every form** is checked against a token bound to the session, and against `Origin` (or `Sec-Fetch-Site`) when the browser sends it. A login is bound to the browser that started it by a second `__Host-` cookie, and is good once for ten minutes. A return path after login is a path on this site only.
- **Headers:** `Content-Security-Policy` without inline code (`default-src 'none'; script-src 'self'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'` plus the provider's logout origin), `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, `Cross-Origin-Opener-Policy` and `Cross-Origin-Resource-Policy`, and `Strict-Transport-Security` when `publicUrl` is https. Pages are `Cache-Control: no-store`; feeds have an `ETag` and answer `If-None-Match` with 304.
- **Limits:** forms at most 64 KiB, headers 16 KiB, read and write timeouts on the server. Per client address (an IPv6 address counts as its /64): 20 logins a minute, 120 feed requests a minute, 600 other requests a minute, each with a burst; over it the answer is 429 with `Retry-After`. Behind a proxy, set `trustedProxies`, or every client shares the proxy's budget.
- **Users see only their own newsletters.** Another account's newsletter answers 404, whatever the request.
- `/healthz` (always `ok`) and `/readyz` (503 until the first read of all accounts is done) need no login. Metrics are on `metricsListen` only.

### Metrics

With the default prefix: `jmap_feed_ready`, `last_pass_timestamp_seconds`, per account `last_run_timestamp_seconds`, `last_success_timestamp_seconds`, `errors_total`, `newsletters`, `feed_entries`, `unmatched_messages`, `actions_total`; and `logins_total{result}` (`ok`, `failed`, `refused`, `no_account`, `expired`), `feed_requests_total{result}` (`ok`, `not_modified`, `not_found`, `not_ready`), `rate_limited_total{class}`, `sessions`. Alert on `last_success_timestamp_seconds` falling behind and on `errors_total` rising.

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
| `internal/oidc/` | The OpenID Connect relying party of `jmap-feed`; `oidctest/` is a fake provider for tests. |
| `internal/sanitize/` | The HTML sanitiser of `jmap-feed`. |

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

The fake OpenID provider of `internal/oidc/oidctest` checks the client, the redirect URL and the PKCE verifier, and can be made to sign with another key, use another algorithm or issue tokens with wrong claims; the tests of `internal/oidc` and `cmd/jmap-feed` see each of these refused. The sanitiser has a fuzz test that checks the output never holds active markup and is stable when sanitised again:

```sh
go test ./internal/sanitize -run XXX -fuzz FuzzHTML -fuzztime 2m
```

## Licence

MIT, see `LICENSE`.
