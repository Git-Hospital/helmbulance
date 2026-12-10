# 0004: One maintainer at a time

**Status:** accepted, 10 December 2026, for as long as the condition below holds. **Decided by:** Ege, with Kadirhan and Arda informed (requested on this PR). **Amends:** the approval rules in [0003](0003-three-people.md).

## Context

0003 asks for an approval from someone other than the author on every pull request, and from both maintainers on `docs/architecture.md` and `docs/decisions/`. The last review by anyone but Ege was on 27 November. #177 and #186, ready since 1 December, touch `docs/architecture.md`, which 0003's exception for merging without review never covers. The other open pull requests could have used that exception one by one, but it is meant for a blocked change now and then, not for every change while nobody else reviews.

## Decision

While Ege is the only one reviewing:

- The ruleset on `main` (24940714) requires **no approval**. A pull request, green required checks, resolved threads, stale approvals dismissed and squash merges stay as they are, and nobody can push to `main` directly.
- **Every pull request still gets a written review before merge**, against its head commit: the diff read against the docs and decisions, `go vet ./...` and `go test ./...`, and the lines of the fix broken on purpose to see a test fail. Each finding is fixed in the PR or answered there. A comment on the PR names the reviewed commit, what was found and the commits that address it.
- Ege merges, including changes to `docs/architecture.md`, `docs/decisions/`, `.github/` and `action.yml`. A comment on the PR before the merge says it is merged under 0004.
- Everything else in 0003 holds: roles, requesting both other people as reviewers, upstream posts by Ege or Kadirhan only, security results in private, and write access per person.

## When it ends

When Kadirhan or Arda says on a pull request or an issue that they are reviewing again, Ege sets the ruleset back to one approval, and 0003 applies as written. Either of them can reopen anything merged under this decision with an issue, and Ege answers it before the next release.
