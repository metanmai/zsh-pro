# ZSH Pro

ZSH Pro gives your zsh environment a local Git history. Ingest your startup file once, change a managed alias or variable at the prompt, and use `diff`, `commit`, and `checkout` to manage those changes across terminals. Each branch represents a shell profile.

## Install

ZSH Pro runs on Linux and macOS and requires zsh and Git. On Windows, run it inside a WSL distribution with zsh and Git installed. Keep your configuration and profile store in the distribution's Linux home directory.

Download the archive for your operating system and CPU from [GitHub Releases](https://github.com/metanmai/zsh-pro/releases). Choose `darwin-arm64` for Apple silicon, `darwin-amd64` for Intel Macs, `linux-amd64` for x86-64 Linux or WSL, or `linux-arm64` for ARM64 Linux or WSL. Extract the archive and place the included `zsh-pro` executable in a directory on your `PATH`. Each release includes SHA-256 checksums.

To build from this checkout with Go 1.25 or later, run:

```sh
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/zsh-pro" ./core/cmd/zsh-pro
export PATH="$HOME/.local/bin:$PATH"
zsh-pro --version
```

Keep the binary on your zsh startup `PATH`. To create the baseline from your existing configuration, run `zsh-pro ingest` in your home environment. It reads `~/.zshrc`, stores the baseline profile, and installs a loader block in the zsh startup file. Open a new interactive zsh to load it. For a report before ingest, run `zsh-pro analyze ~/.zshrc` on a configuration you trust.

## Try a branch

If your ingested configuration defines an alias named `ll`, try the following commands one at a time at the prompt. Otherwise substitute an alias from your configuration.

```zsh
zsh-pro checkout -b work
alias ll='ls -lh'
zsh-pro status
zsh-pro diff
zsh-pro commit -m 'Use human-readable sizes for ll'
zsh-pro checkout main
alias ll
```

In a second interactive zsh, `zsh-pro status` and `zsh-pro diff` show the same shared worktree. Managed changes apply between commands. Each terminal keeps its own current directory, jobs, and history.

If checkout or reset reports a pending outcome, run `zsh-pro sync` in the same terminal. It checks the recorded outcome and reconciles the shell. You can then use `zsh-pro status` to see the shared branch and the revision applied in that terminal.

| Command | Effect |
| --- | --- |
| `zsh-pro branch` | List profile branches. |
| `zsh-pro branch NAME` | Create a branch at the current commit. |
| `zsh-pro checkout NAME` | Switch the shared worktree to a branch. Commit or discard pending changes first. |
| `zsh-pro reset --hard` | Discard all uncommitted managed changes in the shared worktree. |
| `zsh-pro config set auto-apply false` | Turn off automatic application by default. Use `true` to enable it again. |
| `zsh-pro sync` | Reconcile the current shell explicitly. |

ZSH Pro tracks supported declarative settings, including managed exported variables, aliases, functions, options, and ordered PATH and FPATH entries. Imperative startup code stays in your startup file. Detected literal secrets use a keychain or local vault. To start a recovery shell with the loader disabled, run `ZSHPRO_DISABLE=1 zsh`.
