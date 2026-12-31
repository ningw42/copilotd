# GitHub Issues

Use `gh` in this checkout. Issues are the request queue, including PRDs;
external PRs do not enter triage. For an ambiguous number, check whether it
is a PR first. Check [prior exclusions](../../.out-of-scope/) before reopening
scope.

Use the canonical labels directly: `needs-triage` (maintainer decision),
`needs-info` (waiting on reporter), `ready-for-agent` (fully specified),
`ready-for-human` (human implementation), or `wontfix`. Apply `ready-for-agent`
to agent-ready tickets unless instructed otherwise.

- Publish blockers first. Native dependencies take the blocker's database ID,
  not its issue number. Fallback: `Blocked by: #123` in the blocked issue.
  With no blockers, write `None — can start immediately`.
- Put the overall spec on the parent. Add `epic` **alongside** its triage
  label and link sub-issues, falling back to a task list in the parent.
