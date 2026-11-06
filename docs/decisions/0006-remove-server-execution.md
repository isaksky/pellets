# ADR 0006: Remove server-side execution and planning

- Status: Accepted
- Date: 2026-11-05

> This record supersedes the Codex supervision, planning, and checkpoint review
> parts of [ADR 0005](0005-foreground-codex-server.md). ADR 0005's `pl server`
> command, loopback listener, and browser controls remain accepted.

## Context

ADR 0005 let the foreground server run Codex against queued pellets, hold
planning chats, and run review checkpoints through a separate Codex reviewer.
In practice agents are driven from outside Pellets: an orchestrating agent
claims pellets with `pl start`/`start-next`, delegates each one to a worker,
and lands the result. The in-server runtime duplicated that workflow and
brought a large supervision, recovery, and evidence surface with it.

## Decision

- `pl server` is a browser view over the database. It never starts an agent,
  claims work, edits a repository, or commits.
- The managed Codex runtime, app-server client, execution supervisor and
  scheduler (Run one, Drain, Watch, Resume), run settings, interactions,
  activity feed, planning chats, model catalog, and workspace group routing
  are removed.
- A review checkpoint is an ordinary claimable pellet kind with an explicit
  target list. It is ready when every target is closed; a purged target was
  closed before purge and counts as done. The agent that claims it reviews the
  targets' changes, adds follow-up pellets, and closes it. Pellets records no
  review findings or triage of its own.
- Per-pellet `model` and `reasoning_effort` remain as free-text preferences for
  external orchestrators. Pellets does not validate them against any catalog.
- Migration 0028 drops the execution, planning, model catalog, routing, run
  settings, and triage tables and their settings keys. Checkpoint targets,
  removals, and scope history are kept.

## Consequences

Execution history from earlier versions is deleted on upgrade, and a database
at schema 28 cannot be opened by an older `pl`. The checkpoint web rows keep
their layout; only the labels that described server review runs change.
