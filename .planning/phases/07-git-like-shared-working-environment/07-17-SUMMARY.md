# Phase 7.17 — Shell session retirement

Commit `6834ab3` added authenticated retirement to the existing private attach operation. Closing or deactivating a settled shell releases its slot. A lost release response retains the credentials for a retry. Reclamation runs under the state lock and can reclaim only retired records.

WSL verification passed the service cap and replay tests, the concurrent publish test, strict frame decoding, the installed loader symbol check, and retained-shell tests covering deactivation, normal exit and a lost response. `TestWorktreeAuthenticatedReleaseChurn` attached the 129th production shell while the durable record count stayed at 128. Commit `7fd977a` updated the existing hook fixtures for retirement.
