// Package jmapcore is a small JMAP (RFC 8620, RFC 8621) client for tools that
// move mail around on a server they run themselves. Standard library only.
//
// What it has:
//
//   - Client: session discovery through /.well-known/jmap, the announced
//     apiUrl and downloadUrl rewritten onto an API base (for a tool that talks
//     to the server on loopback while the server announces its public name),
//     one kept-alive connection, a wait-and-retry when the server answers
//     "busy" (Stalwart's maxConcurrentRequests), and the problem details of a
//     failed request in the error.
//   - Folders: the mailboxes of an account by id, path and role, with a
//     configurable comparison of folder names (FoldExact, FoldStalwart).
//   - Moves: changing the mailboxIds and keywords of messages, one log line per
//     move (written and synced before the next move), a brake that stops when
//     the plan has a different size than expected, and a revert from a log.
//   - Metrics: Prometheus text files for the node exporter's textfile
//     collector, with a configurable name prefix and an optional hashed
//     account label.
//   - Accounts: a JSON config with the accounts of a run, whose passwords come
//     from systemd credentials, a password file or an environment variable.
//
// A Client is not safe for concurrent use: one request at a time, as the
// servers it was written for count concurrent requests per account.
//
// Move log format. One JSON object per line:
//
//	{"account":"a@example.org","email":"M1","removed":{"mbx1":"Inbox"},"added":{"mbx2":"Archive"},"keywords":["$seen"]}
//	{"account":"a@example.org","created_folder":"Archive/2026","id":"mbx3"}
//
// "removed" and "added" map mailbox ids to their paths at the time of the
// move; "kept" does the same for the mailboxes the message stayed in and a
// revert must still find it in (left out when empty, so older logs stay
// valid). "keywords" lists the keywords the move set, "keywordsRemoved" the ones
// it took off (left out when there were none, so logs of tools that do not
// remove keywords look as they always did). A revert reverses the "email"
// lines of one account, newest first: it unsets what the move set and sets
// again what it removed. Folders in "created_folder" lines stay. A message that
// is gone, or no longer in every mailbox the move added or kept, is skipped and
// reported: someone moved it on after the logged run. Keep a log to one run.
package jmapcore
