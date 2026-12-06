# Committing

## Git Workflow

- Work on `main` unless the owner asks for a branch. There is no stacking tool.
- **Commits stay local until the owner reviews them.** Never `git push` without explicit permission in the conversation.
- **Never commit without explicit permission.** Stage only the files you changed; never `git add -A` past files you have not read.
- Small, focused commits: one feature or fix per commit, with its tests in the same commit.
- **Never auto-resolve merge or rebase conflicts.** Stop, show the conflicting files and hunks, and ask how to proceed.
- Never commit `SPEC.md` (excluded in `.git/info/exclude`), `.env`, or real provider keys. Keys in config are `sha256:` hashes only.

## Before Committing

1. `gofmt -w` the changed Go files, then `make vet` and `make test`.
2. Audit the comments the diff adds:

   ```bash
   git diff <base>...HEAD | grep -E '^\+\s*(//|--|#)'
   ```

   Compare each against comments on neighbouring code of the same kind (functions, struct fields, Lua scripts, YAML keys). Cut any a neighbour would not have: package docs on packages that already have one, comments that restate the code, multi-line rationale. Rationale goes in the commit body.
3. `git status --short` shows only the files you meant to change.

## Commit Format

Commits follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/):

```
feat(router): add fallback routing with retries and circuit breakers
fix(gateway): bound each client write so a stalled reader cannot outlive its hold
docs(bench): publish load-test results and benchmark write-up
```

- **Subject:** `type(scope): description`. The description is imperative and lowercase, with no trailing period; the whole subject is about 72 characters at most.
- **Types:** `feat` (new behaviour), `fix` (a bug), `perf`, `refactor`, `test` (tests only), `docs`, `build` (dependencies, Dockerfile), `ci`, `chore` (config, tooling and housekeeping).
- **Scope:** optional; the package or area changed, such as `router`, `budget`, `ratelimit`, `gateway`, `store`, `admin`, `deploy`, `grafana`, `loadtest`, `deps`. Leave it out when a change spans several.
- **Breaking changes:** `!` after the type or scope, plus a `BREAKING CHANGE:` footer saying what to change, for example in config or the API.
- **Body:** after a blank line, wrapped at about 72 columns. Say what changed and why, in prose. Name the mechanism (for example "reserve-then-settle", "all or none") rather than listing files.
- **Trailer:** commits written with an AI agent end with a `Co-Authored-By:` line, as every commit in the history does.
- **Pull requests:** the title follows the same format as the subject.

Example:

```
feat(ratelimit): add distributed RPM/TPM limits with Redis token buckets

A Lua script atomically checks and charges every bucket a request
draws from (team and key, requests and tokens): all or none, using
Redis server time. TPM is charged with an estimate (prompt + max
tokens) up front and reconciled with reported usage afterwards.

Co-Authored-By: <agent name> <noreply@anthropic.com>
```
