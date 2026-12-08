---
name: live-results-experiment:quality-check
description: Run the linters and tests of the whole project the way CI does and report what fails. Use when asked to run the tests and linters, to check quality, to check that everything is green before a push or a commit, or to find out what CI would complain about.
---

# Quality check

Work inline (no subagents). The check has two parts: the static and unit part, which is one script, and the end-to-end
part, which runs in batches. Only run the full check when the user asks for it; while working, run what covers the change.

## 1. Linters, unit tests, builds

```bash
.claude/skills/live-results-experiment-quality-check/scripts/check.sh
```

One line per step (`ok`, `FAIL` with the path of its log, or `skip` for a tool that is not installed). It covers, per Go
module (`src/backend/src`, `src/mockserver`, `src/dts`, `src/marathon-live-results-forwarder`): `gofmt`, `golangci-lint`,
`go vet`, `go build`, `go test -race`; then the forwarder's `build.sh`; then in `src/frontend` lint, typecheck, unit tests,
`npm run build`, `npm audit --audit-level=high` and `npm run nginx-check`; then `bash -n` on the shell scripts.

- It takes a few minutes. Read the log of every `FAIL` before reporting it.
- `golangci-lint` is looked up on the path, or in `GOLANGCI_LINT`; the dev image has it, otherwise
  `/app/.agents/bin/golangci-lint` may. The version is the one in `.githooks/pre-commit`.
- The script runs the Go tests without the `MOCKSERVER_*` variables that the dev container sets (they change what the
  mockserver generates and fail `TestGeneratedMatchCountIsConfigurable`); CI has none.
- `npm run build` prints bundle budget warnings; they are warnings, an error is a failure.
- CI also runs `shellcheck`, `zizmor` and `actionlint` (the `lint` job), `hadolint` (the `images` job) and `govulncheck`.
  The script does not run them; it says which of the first three are not installed. Say that they were not run.

## 2. End-to-end specs

From `src/frontend`, in batches of a few files per run (a run over everything exceeds the time limit of a command), with
the `MOCKSERVER_*` variables removed as above:

```bash
env $(env | grep -o '^MOCKSERVER[A-Z_]*' | sed 's/^/-u /') timeout 590 npx playwright test <spec files>
```

Groups that fit: `accessibility dashboard feed-status heat-slider lanes` (about 6 minutes); then
`languages layout logs marathon mobile pairs profile ranking reconnect slider-zoom start-list topbar`; then `dts-`.
`profile.e2e.ts` skips itself unless `PROFILE=1` is set; skipped tests are not failures.

## When something fails

- Rerun the failing test alone and read its error before calling it flaky. A test that fails with its file but passes
  alone depends on order or on timing, and is not intermittent. Compare with a baseline worktree (`git worktree add`),
  never with `git stash`, before saying that a failure was there before the change.
- Tests of the dashboard that list competitions depend on the clock of the mockserver, which dates its entries from now.
- Never fix a failure by loosening a check, and never skip a test to get a green run.

## Report

Say what ran and what did not, per part, with the counts (tests passed, skipped), then each failure with its cause or
that its cause is not known. Do not commit or push unless asked.
