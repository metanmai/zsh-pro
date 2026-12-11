---
phase: 07-git-like-shared-working-environment
plan: 18
subsystem: worktree-persistence
requirements-completed: [WORK-03, SYNC-01, SYNC-02]
completed: 2026-12-11
status: complete
---

# Phase 07 Plan 18 durable workflow mutations

Checkout, checkout with branch creation, and hard reset durably install one authenticated journal before creating a Git ref or replacing canonical worktree state. The journal binds the operation to the retained root, lock, and journal inode. Shell commands also authenticate with their existing capability. The canonical receipt contains the semantic operation kind, request fingerprint, and resulting revision.

Matching reopen recovery checks the canonical generation and direct Git ref. A journal-bound reflog entry attributes an exact checkout-created ref to the operation, including when Git loses its response. A same-OID foreign ref or a moved ref keeps the operation in recovery. Recovery skips ref creation and canonical replacement when it has evidence those effects were already applied. Canonical receipt replay preserves the original revision, including a branch switch with no live changes. If unlink was visible before its directory sync, receipt replay completes the directory sync without creating another journal.

The plan's file list expanded by one production file, `core/store/git.go`, to extend the existing Git argv validator with the exact all-zero CAS and reflog read. There are no new dependencies.

## Commits

- RED `3264642` added the five contract tests. Each ran separately in WSL and emitted its own named `--- FAIL:` before production edits.
- GREEN `6faec70` implemented descriptor-bound journaling, exact ref evidence, bounded cancellation, and receipt-based replay. It expanded the five tests into fault, schema, and recovery matrices.

## Verification

- The worktree and Store matrices passed 20 runs each. The checkout, reset, and journal fault matrices passed 50 runs. Both the focused race filter and the full worktree/Store race suite passed.
- The fault matrix includes partial journal write, file and directory sync failures, canonical rename and a lost rename response, canonical directory sync, journal unlink and directory sync, and final response loss. It verifies exact receipt and revision evidence through fresh-Service reopen.
- Real Git tests cover successful CAS, pre-existing ref rejection, uncertain CAS with an exact, foreign, or absent ref, and reopen after creating a nested branch. Other cases cover malformed and rebound journals, unauthorized and competing requests, and cancellation with an existing lock owner or an already-created ref.
- Persistence and value-free/security test filters, the no-stub check, `go vet ./...`, `go build ./...`, and the Darwin arm64 worktree/Store cross-build passed. The full `go test -count=1 ./... -timeout=300s` passed on an isolated rerun after release-churn shell EOFs in the concurrent verification run.
- WSL patch-scoped lint passed. Full golangci-lint 2.12.2 still reports the same eight SA5011 diagnostics reproduced on the baseline in `core/cli/atomic_rename_test.go`, `core/shell/zsh/regen_test.go`, and `core/store/secret_test.go`. The normal Windows Git hook ran and skipped its lint step because Windows lacked the lint binary.
