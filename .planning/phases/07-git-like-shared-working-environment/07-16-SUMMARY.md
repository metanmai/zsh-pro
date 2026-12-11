# Phase 7.16 — Portable transport and semantic validation

The retained zsh tracks the descriptors and child processes it opens on Linux and Darwin (`7af63fa`). State equality compares values by identity and preserves PATH/FPATH element order (`90af337`). The CLI validates the final structural footer and accepts marker text inside a managed value (`cac3e61`).

Native macOS evidence was missing from the original checkpoint. The release workflow exercised the integrated implementation at `a9607e084d6521f88a8a4f2b6279918714e638ed`. Both Ubuntu and macOS passed `TestWorktreePortableOwnedTransport`, `TestWorktreeTwoShellEndToEnd` and the full Go suite. [Release verification](https://github.com/metanmai/zsh-pro/actions/runs/48739824138)
