# Changelog

## v0.2.0 – 2026-12-13

Adds `jmap-archive-sort`, a second job next to `jmap-snooze`.

- `jmap-archive-sort` sorts archived mail with the account's own Sieve rules, given a program that runs a Sieve script. See the README for the usage.
- The test fake `internal/fakejmap` covers what the new job needs.

## v0.1.0 – 2026-12-13

First version: a small JMAP client library and the `jmap-snooze` job.

- The library covers the session, folders, moves with a log and a revert, Prometheus text output and the accounts config.
- `jmap-snooze` brings snoozed mail back to the Inbox when its keyword or date folder is due, for every account of a config. It runs a dry run unless `--apply` is given.
