---
phase: 07-git-like-shared-working-environment
plan: 19
subsystem: retained-shell-mutation-recovery
requirements-completed: [WORK-03, SYNC-01, SYNC-02]
completed: 2026-12-11
---

# Phase 07 Plan 19 bounded shell mutation recovery

Sourced checkout, checkout with branch creation, and hard reset use the existing private `RuntimeWorktree.Attach` operation. Its `mutate` and `mutation-result` modes accept only the authenticated shell identity and exact mutation request. The five-operation boundary and bounded one-shot stdin frame remain in place. The private result carries only version, committed, recovery-required, and revision fields. Standalone commands forward their caller context and render the same durable outcome through fixed messages.

The runtime adapter binds state and Git to the same authenticated directory. The direct-ref check and reflog sync needed the Store's descriptor-aware root opener because the earlier implementation either rejected runtime descriptors or resolved the runtime working directory as `.`. Tests replace the original pathname and verify that branch creation and result recovery still use the retained repository.

The parent shell retains only non-exported request identity and status after losing a response. Explicit sync requests the result before publishing. Committed truth survives a failed shell reconciliation. The receipt revision sets the minimum acceptable reconciliation target, and the shell acknowledges the exact prepared revision. A second terminal can publish after the mutation without blocking recovery or causing the shell to reapply an older revision. Shell hooks skip automatic publish and pull while mutation authority is pending.

## Test and implementation commits

- RED `780e06c`. Seven independently invoked tests emitted their exact named failure before the implementation.
  - `TestWorktreeMutationCLIOutcomeRenderingAndContext`
  - `TestRuntimeMutationFactoryBindsDescriptorRepository`
  - `TestRuntimeMutationFrameRejectsMalformedReplayedAndForeignAuthority`
  - `TestWorktreeMutationPendingLifecycle`
  - `TestWorktreeCheckoutLostResponseRecoversExactOutcome`
  - `TestWorktreeCheckoutCreateLostResponseRecoversExactOutcome`
  - `TestWorktreeResetHardLostResponseRecoversExactOutcome`
- GREEN `b72ef88` wired the context, protocol, descriptor-bound repository, and outcome rendering.
- GREEN `6a1309c` wired retained-shell deadlines, result-only sync, exact reconciliation, and the loader symbol allowlist.
- `aa68723` added concurrent-head recovery coverage and counted Git ref creation across the retained-shell oracle.
- `2676fdc` resolved Apple Git's launcher once per runtime mutation.
- `8dcc0ea` reserved cleanup time inside the original deadline and exercised explicit result-only recovery in the two-terminal flow when a mutation reply was delayed.
- `bad84fa` recovered a lost acknowledgement using the durable acknowledgement and original transition receipts. The Service verifies the shell capability and replay fingerprint before returning the result.

## Retained response-loss verification

Each test runs a retained `zsh -f` and the production binary. A test helper records the complete response after the real service returns, then waits on a FIFO. The shell discards the blocked transport within its original 250 ms budget. Linux checks the shell's open pipe count and child list, and each test sends a sentinel through the retained shell before explicit sync.

After release, a repeat macOS run exposed timing variation in the test wrapper. The regression tests now inspect the real Git reflog outside the timed call. Once the service response and matching durable receipt exist, the test signals the helper to exit with the response withheld. The same 250 ms bound applies. Separate stalled-helper tests verify cancellation, owned child cleanup and descriptor cleanup.

| Request | Durable result before sync | Reconciliation |
| --- | --- | --- |
| `checkout feature` | One receipt, branch `feature`, revision 3 | The first result-only sync deliberately fails prepare and reports committed with reconciliation pending. The next sync applies and acknowledges revision 3 once. |
| `checkout -b feature` | One receipt, branch `feature`, unchanged revision 2 and projection | One result-only sync verifies the exact existing revision. Prepare returns an empty transition and no acknowledgement is needed. |
| `reset --hard` | One receipt, original branch, revision 3 | One result-only sync restores the committed alias value and acknowledges revision 3 once. |

In a separate reset test, an attached peer publishes revision 4 after the reset's revision 3 is durable and before the original shell recovers. Recovery keeps the revision 3 mutation receipt, acknowledges revision 4 once, and applies the peer's alias value without replaying reset.

The lost-acknowledgement test withholds the real acknowledgement reply after a nonempty reset transition applies. The next explicit sync replays the exact acknowledged result. The test counts one apply and one durable acknowledgement, and tests reject replay with a different capability, operation ID, transport token, or captured state.

The focused shell and CLI gates passed in WSL, including the CLI race filter, adversarial and portable owned transport, two-shell integration, first explicit sync, partial patch recovery, exact frame bounds, exact five-method runtime interface, and exact built-loader symbol allowlists. The exact shell commit also passed the two-terminal WSL pseudoterminal workflow.

The first three-operation diagnostic stress rerun passed 20 repetitions. A later 80-case run had one reconciliation timeout at the acknowledgement step after result and prepare consumed 146 ms. The shell retained the original committed revision and reported reconciliation pending. The deliberate acknowledgement-loss coverage passes three focused repetitions.

On `bad84fa`, a WSL-native stress run passed 97 of 100 cases with bounded Go build parallelism. One checkout with branch creation and one reset reached the transport cutoff at about 220 ms before the real service reported completion, and one lost-acknowledgement case reached the cutoff before its acknowledgement barrier. These three runs met the parent deadline but could not verify post-completion reply loss.

## Released build

Commit `a9607e0` bounds reads of partial replies and avoids redundant Git work while creating a branch. On that commit, each of the five retained-shell tests ran 20 times in WSL2. All 100 cases passed, including loss of the acknowledgement after a completed reset. The full WSL race suite and golangci-lint passed. The native Ubuntu and macOS jobs passed the full suite, vet, build and the separate two-shell checks. [Release verification](https://github.com/metanmai/zsh-pro/actions/runs/48739824138)

In a 50-cycle WSL2 benchmark, prompt work took 14.7 ms at the median and 15.9 ms at the 95th percentile, with zero Git or child-zsh calls. The startup benchmark measured 3.9 ms of added mean time with a Linux-native PATH.

## Consolidated closure evidence

| Review blocker | Evidence |
| --- | --- |
| CR-01 | Portable owned transport and adverse-deadline checks passed in WSL. Native macOS evidence is tracked in the Plan 07-16 closeout. |
| CR-02 | Plan 07-16 uses identity-keyed semantic equality for live state while preserving ordered PATH and FPATH values. |
| CR-03 | Plan 07-16 validates the exact trusted footer and covers literal marker text in managed payloads. |
| CR-04 | Plan 07-17 covers authenticated settled-shell retirement, bounded and reclaimable historical credentials, and retained-shell churn. |
| CR-05 | Plan 07-18 provides durable exact receipts. Plan 07-19 carries those receipts through bounded runtime modes and passes the three retained post-completion response-loss tests. |
