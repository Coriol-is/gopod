# Claude Code / Codex CLI update rollout — 2026-12-27

[PR 201](https://github.com/Coriol-is/gopod/pull/201) merged by the owner as
`f6bd84c1a2f76cfc88e3c4635c96415022b27b24`; its tree equals PR head `5bcaa77`.
Claude Code 2.1.310 to 2.1.358, Codex 0.164.0 to 0.180.0.

## Gate exception

Mandatory CI **never ran**: PR run 52108337802 and main run 52116951244 both ended
with "The job was not started because your account is locked due to a billing issue."
The owner merged the PR and then explicitly authorized updating Pi live without CI.
No independent review was performed. Sonar PR gate failed (maintainability D, advisory).

Local evidence: build, vet and full Go tests; native group inventory 89/89; image
integration 3/3; isolation suite in Linux containers 55/56. The remaining failure,
`test_working_files_allowed_but_personal_authority_absent`, is consistent with the
Mac Docker VM exposing `bonding_masters` in `/sys/class/net`; the test was not run on
Pi, where a networkless container shows only `lo`. **Rerun CI on main once unlocked.**

## Rollout 1 — CLI images and controller `f6bd84c`

Controller SHA256 `aa90a7d451c807d234ea60d91f219cc505ccdd9126ba810803342b0872eb8200`.
The four personal/elevated agent images were switched as well. Two attempts stopped in
the session-copy step before any image switch and restored the old version; the third
succeeded at 16:59 UTC. State row hashes were equal before and after.

- Backups: `20261227T165756Z-ms-e877930d` (matched-stopped, verified) and
  `20261227T170005Z-db-1d651f79` (database only, not verified).
- Codex/Claude session homes: `~/gopod-release-f6bd84c/sessions*.tar` on Pi, mode 0600.
  They contain credentials. The elevated copy omits 29 root-owned files, no databases.
- Rollback: `gopod-rollback:pre-f6bd84c`, `gopod-agent*:rollback-pre-cli-20261227`.

Three control repairs from 2026-11-30, 12-04 and 12-10 remain `pending` (turns 572, 665,
758). They were preserved, not cleared; `backup idle` reports BUSY because of them.

## Rollout 2 — Codex model picker, controller `f2db07f`

Built from **unmerged** [PR 202](https://github.com/Coriol-is/gopod/pull/202) at the
owner's request. Controller only, SHA256
`56edad5583e3b55672a2ea78ae77a401926ab06507c5ed01844af4c4b2166a77`; backup
`20261227T170709Z-db-09a414f3` verified; rollback `gopod-rollback:pre-f2db07f`.
The first start quarantined the still-running agent container of the previous version and
blocked execution for about a minute. Stopping that idle container and restarting cleared
it. Controller-only rollouts must stop the agent container too.

## Acceptance

- New Codex sessions answer on 0.180.0 with the default model and `gpt-6-luna`.
- A session created on 0.164.0 resumed on 0.180.0 with its context, using `gpt-6-luna`.
- **Failing:** sessions recorded with `gpt-6.1-sol` or `gpt-6.1-terra` when resumed without
  a model override. The ChatGPT plan is `free` (owner-confirmed for now) and rejects
  `gpt-6.1-sol`. Codex 0.164.0 gets the same rejection, so the update is not the cause.
  Scheduled turn 985 (FreeFeed digest) failed this way.
- Not tested: the picker in a real Telegram client (the Telegram CLI is logged out), a
  Claude turn, the elevated runtime.

## Finding — `/login` blocks itself

Around 17:06 UTC the owner's Claude login wrote valid credentials, but three later
`/login` attempts failed with "ensure container failed". Probable cause: `finishLogin`
closes its attachment and verifies at once; `claude auth login` survives a detach
(reproduced on both CLI versions), so `verifyQuiescent` sees a second process and calls
`markExecutionUnknown`. Until reconciliation or restart, every `/login` and turn in the
chat is refused. The log records only `error_class=login_failed`, so the exact error was
not observed. The new CLI's changed URL output is parsed correctly.

Groups stay disabled (`EnabledGroups` empty). Their runtime config still pins old image
digests and the 0.164.0 catalog, so groups must be requalified before being enabled.

## Rollout 3 — login process fix, controller `0c998fb`

`0c998fb` is a local merge of `8901be3` (PR #202) and `adb61ec` (PR #203). The owner authorized
the rollout without CI or independent review; CI is still blocked by the billing lock.

- Checks on the merged tree: `go vet`, full `go test ./...`, and the CI Docker
  `Stream`/`Lifecycle` tests with `-race` passed. `FreshPreemption` was skipped locally (no
  agent image).
- Backup `20261227T204514Z-db-58bf7633` verified; rollback `gopod-rollback:pre-0c998fb`.
- Turns, outbox, tasks and deliveries were idle; the three known control repairs stayed pending.
- Controller healthy at 20:46 UTC, binary SHA-256 `5d356cea…37ff03` matches the build. Chats,
  sessions, tasks and preferences kept identical row hashes. Claude reports logged in.
- Not checked live: `/login` through Telegram, including a valid code.

## Incident 2026-12-28 — idle owner chat refused all work

From 09:01 UTC every turn and scheduled task in the owner chat failed with
`ErrExecutionUnproven`; the user saw "Execution status is unknown; reconciliation is
required". The container ran only `sleep`. A new task had cancelled background memory
extraction while it was checking the container's processes; the aborted check was stored as
an unproven exit, which only the container's death clears. The code dates to `5c36b81`
(2026-11-01), so rollouts 1–3 did not introduce it.

The log text matches that path and a local test reproduced the permanent block (5 of 400
cancellations). The cancellation itself was not logged, so the cause is inferred.

- Unblocked at 23:42 UTC by stopping the idle `gopod-owner` container.
- Missed work was not replayed. Affected tasks are recorded as `done`.

## Rollout 4 — aborted process check fix, controller `f2c2b93`

`f2c2b93` is `0c998fb` plus a local merge of `42c2615`
([PR #204](https://github.com/Coriol-is/gopod/pull/204), stacked on #203). The owner approved
the rollout without CI.

- Checks on the merged tree: `go vet`, full `go test ./...`, race tests for runner, telegram and
  `cmd/gopod`, Docker `Lifecycle`/`Stream` tests passed. `FreshPreemption` was skipped (no
  agent image). 400 cancellations against a real container: none refused or blocked.
- Backup `20261228T234620Z-db-60e54820` verified; rollback `gopod-rollback:pre-f2c2b93`.
- Controller healthy at 23:48 UTC, binary SHA-256 `9302b177…23f182` matches the build; chats,
  sessions, tasks and preferences kept identical row hashes; no warnings or errors after start.
- The 09:00 UTC batch on 2026-12-29 ran on this version: turns 1014 and 1016 finished in the
  log. At 09:01:17 a new task again cancelled background memory extraction (`extraction failed
  … context canceled`), the trigger of the incident, and the chat kept working.
  Both tasks marked their result `empty`, so no message was due. Turn 1015 (`preset-gmail.urgent`)
  was dropped by batching, an older defect recorded in HANDOFF.

## Rollout 5 — merged `main`, controller `fe6c012`, 2026-12-29

The billing lock was lifted, so CI ran on all three PRs. An independent review found no blockers;
its findings on #203 were fixed in `1efdf7c` and `9c51420` (a login whose exit is unproven now
stops the container, and the hold clears once the runtime is gone or idle). The reviewer did not
re-review those final commits; tests that failed before them pass.

- Merged by admin squash with the owner's explicit permission: #202 `d6fee5c`, #203 `b71f737`,
  #204 `fe6c012`. `test` and `isolation-spike` were green on each merged head. Sonar failed on
  #202 (advisory).
- Code on `fe6c012` is identical to the tree that passed vet, full tests, race tests and Docker
  `Lifecycle`/`Stream` tests locally.
- Backup `20261229T090847Z-db-8ba77acb` verified; rollback `gopod-rollback:pre-fe6c012`.
- `main` CI for `fe6c012` is green (run 52487987175).
- Controller healthy at 09:10 UTC, binary SHA-256 `27675586…6a53de` matches the build; chats,
  sessions, tasks and preferences kept identical row hashes; no warnings or errors after start.
- Not yet observed: a real turn or `/login` on this version.

## Rollout 6 — scheduled-task fix, controller `951208e`, 2026-12-29

[PR #205](https://github.com/Coriol-is/gopod/pull/205) runs every task due in the same minute and
records failed or refused runs as `error` (D076).

- Admin squash with the owner's explicit permission. `test` and `isolation-spike` were green on
  the merged head `be16934`; the independent reviewer approved it. Sonar failed (advisory); its
  findings were not read. The merged tree is identical to `be16934`.
- Backup `20261229T161359Z-db-5ac56d8b` verified; rollback `gopod-rollback:pre-951208e`.
- Controller started at 16:15 UTC, healthy, 0 restarts, binary SHA-256 `e20065ce…60caa0` matches
  the build; chats, sessions, tasks and preferences kept identical row hashes; no warnings or
  errors after start.
- `main` CI for `951208e` is green (run 52561070569); the Sonar analysis was cancelled.
- First coinciding run, 17:00 UTC: `freefeed-daily-digest` (turn 1028, 42 s) and
  `preset-gmail.urgent` (turn 1029, 23 s) ran one after the other, each in its own batch, and both
  ended `done`/`success`. Memory extraction after the first was cancelled by the second (one
  WARN) and the queue kept working.
- Not yet observed live: a failed task recorded as `error`, a `skipped` slot.

## Rollout 7 — task outcome gaps, controller `25ca735`, 2027-01-01

[PR #206](https://github.com/Coriol-is/gopod/pull/206) closes the two gaps left by #205: a run
stopped for a superseded epoch logged as `success`, and a task skipped until restart after a
failed write of its turn outcome.

- Admin squash with the owner's explicit permission. `test`, `isolation-spike` and Sonar were
  green on the merged head `bcfd56d`; the independent reviewer approved it. The merged tree is
  identical. `main` CI is green (run 53178815877); its Sonar analysis was cancelled.
- The first deployment attempt stopped before touching the service because the local copy of
  `hashes.py` was gone; the identical copy from the previous release directory was used.
- Backup `20270101T181428Z-db-a99266d2` verified; rollback `gopod-rollback:pre-25ca735`.
- Controller started at 18:16 UTC, healthy, 0 restarts, binary SHA-256 `d4001e34…003a65` matches
  the build; chats, sessions, tasks and preferences kept identical row hashes.
- Coinciding run, 19:00 UTC: `freefeed-ai-digest` (turn 1080, 35 s) and `preset-gmail.evening`
  (turn 1081, 41 s) both ended `done`/`success`. One WARN: memory extraction was cancelled.
- Between rollouts 6 and 7 all recorded task runs ended `success`.
- Not observed live: either fixed failure, a failed task, a `skipped` slot.
