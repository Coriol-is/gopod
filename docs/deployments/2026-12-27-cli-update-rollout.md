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
