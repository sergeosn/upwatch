# upwatch — agent instructions

## Source of truth
- `SPEC.md` — requirements. Do not implement behavior that contradicts it.
- `PLAN.md` — tasks. Implement exactly one task per session.
- `PLAN.md` §1.4 lists agreed resolutions of spec gaps (S-1…S-11); they take precedence over the SPEC wording they name.

## Rules
- Work only on the task you are given. Do not start the next one.
- Before starting, check that every task in its **Depends on** list is done.
- Keep the build green: the task's **Verification** commands and the standard definition of done
  (`PLAN.md` §1.2) must pass before you finish. At minimum `make lint` and `make test`; also
  `make test-integration`, `make test-e2e` and `make cover-check` when §1.2 says so.
- Write tests in the same task as the code.
- Idiomatic Go: small interfaces, errors wrapped with %w, context everywhere,
  no global state, no panics in library code.
- Follow the conventions in `PLAN.md` §1.3 (injected clock, consumer-side interfaces, build tags, no fixed sleeps in tests).
- Do not add direct dependencies outside the NFR-15 table in `SPEC.md` without asking.
- If the task is ambiguous or conflicts with SPEC.md, stop and ask.

## When done
- Mark the task as done in `PLAN.md`: change every `- [ ]` in its **Definition of done** to `- [x]`.
- Report: files changed, how you verified it, anything left open.
- Propose the commit message from the plan; do not commit or push.
