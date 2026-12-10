# 0004: One maintainer at a time

**Status:** accepted, 10 December 2026, for as long as the condition below holds. **Decided by:** Ege, with Kadirhan and Arda informed (requested on this PR). **Amends:** the review rules in [0003](0003-three-people.md).

## Context

0003 asks for an approval from someone other than the author, and for both maintainers on `docs/architecture.md` and `docs/decisions/`, and for Kadirhan on `.github/` and `action.yml`. Since 1 December nobody but Ege has reviewed. Five pull requests were ready and waited more than a week, and 0003's exception for merging without review never applies to the documents above, so work on `network-isolation` and `secret-rotation` stopped.

## Decision

While Ege is the only one reviewing:

- The ruleset on `main` (24940714) requires **no approval**. A pull request, green required checks, resolved threads, stale approvals dismissed and squash merges stay as they are. Nobody pushes to `main` directly.
- **Every pull request still gets a written review before merge.** Ege runs it with automated review tools against the head commit: the diff read against the docs and decisions, `go vet ./...` and `go test ./...`, and the lines of the fix broken on purpose to see a test fail. Each finding is fixed in the PR or answered there. A comment on the PR names the reviewed commit, what was found and the commits that address it.
- Ege merges, including changes to `docs/architecture.md`, `docs/decisions/`, `.github/` and `action.yml`. The merge comment says it was merged under 0004.
- Everything else in 0003 holds: roles, upstream posts by Ege or Kadirhan only, security results in private, and write access per person.

## When it ends

When Kadirhan or Arda reviews again, the ruleset goes back to one approval and 0003 applies as written. Either of them can reopen anything merged under this decision with an issue, and Ege answers it before the next release.
