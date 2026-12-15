# Security

Report a vulnerability privately through GitHub: Security, then "Report a vulnerability" on this repository. Please do not open a public issue for it.

What to know when you run the tools:

- Passwords come from a systemd credential, a file or an environment variable, never from the config file itself. No password is part of an error message or a log.
- The client sends the `Authorization` header only to the host of the session URL and to the hosts the session names. A redirect to any other host fails.
- Move logs and state files are created with mode 0600: they name folders and message ids. Metrics files are 0644.
- `jmap-feed` keeps the mail it serves in memory only. Its state file `newsletters.json` (mode 0600) holds the feed tokens, which are secrets: anyone with a feed URL reads that feed. Its README section "Running it in public" lists what it does against the usual attacks on a public web service.
