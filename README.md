# devsandbox

Your real dev environment, sandboxed per project. Run Claude Code, Codex, Copilot, and other AI coding agents safely - without giving up your shell, your `mise`-managed tools, or your editor configs.

## The DX gap

Docker and VMs isolate by *replacing* your dev environment. Fresh shell with no aliases. No `mise`, no editor, no prompt. Reinstall every tool inside the container, fight file watchers across the VM boundary, and wait 10-30 seconds for cold starts. So most people skip isolation entirely and let agents run on the host - with full access to `~/.ssh`, cloud credentials, `.env` secrets, and every other project on disk.

devsandbox closes that gap. It wraps any command in a sandbox scoped to your current working directory and brings the rest of your real environment with it:

- **Your shell, aliases, history.** Detected from `$SHELL` and bound read-only.
- **`mise`-managed tools.** Go, Node, Python, kubectl, whatever - already there, no `mise install` twice.
- **Editor + LSP, prompt, multiplexer.** nvim, helix, starship, tmux, fish, zsh - all preserved.
- **Sub-second startup.** bubblewrap on Linux shares the host kernel; native file watching works.

The isolation boundary is still real. Inside the sandbox, the agent sees the project directory, your tools, and the system paths and configs they need to run ([mount layout](docs/sandboxing.md#filesystem-isolation)) - not the rest of your home directory. SSH keys, cloud credentials (`~/.aws`, `~/.azure`, `~/.gcloud`), `.env` files in the project tree ([scan limits](docs/sandboxing.md#security-model)), sibling projects, and parent directories are invisible. `.git` is read-only by default. An optional MITM proxy logs and filters the sandbox's HTTP/HTTPS traffic, with enforcement strength that varies by backend ([per-backend behavior](docs/proxy.md#backend-specific-behavior)).

## Prerequisites

**Linux:** your kernel must support unprivileged user namespaces. Verify with:

```bash
unshare --user true
# Should succeed silently. If it fails, see Limitations.
```

**macOS:** the default backend requires a running Docker runtime. The experimental [Seatbelt backend](docs/getting-started/seatbelt.md) runs native host binaries without Docker when explicitly selected with `--isolation=seatbelt`.

For the default Docker backend:

- [OrbStack](https://orbstack.dev/) - recommended for Apple Silicon (fastest startup, lowest resource usage)
- [Docker Desktop](https://docs.docker.com/desktop/install/mac-install/) - most widely tested
- [Colima](https://github.com/abiosoft/colima) - free and open-source

**Recommended: [mise](https://mise.jdx.dev/).** It is optional, and devsandbox runs without it. With it, installing and upgrading devsandbox is one command, and your mise-managed tools (Go, Node, Python, kubectl) work inside the sandbox without a reinstall. To set it up ([getting started](https://mise.jdx.dev/getting-started.html)):

```bash
# Linux
curl https://mise.jdx.dev/install.sh | sh

# macOS
brew install mise

# Activate it in your shell
echo 'eval "$(~/.local/bin/mise activate bash)"' >> ~/.bashrc                 # bash
echo 'eval "$(~/.local/bin/mise activate zsh)"' >> ~/.zshrc                   # zsh
echo '~/.local/bin/mise activate fish | source' >> ~/.config/fish/config.fish # fish
```

## Quickstart

**Install with mise (recommended):**

```bash
mise use -g github:zekker6/devsandbox
```

> Without mise, download a release binary instead - see [Installation Details](#installation-details). Homebrew is not currently available.

**Sandbox your AI agent:**

```bash
# 1. cd into your project
cd ~/projects/my-app

# 2. Run Claude Code in the sandbox (scoped to ~/projects/my-app)
devsandbox claude --dangerously-skip-permissions

# 3. Verify what's protected
devsandbox --info
```

devsandbox sandboxes the current working directory - `cd` into your project first, then run `devsandbox`. Everything after `devsandbox` is passed to the sandboxed command. `--dangerously-skip-permissions` is a Claude Code flag that skips permission prompts - safe inside the sandbox because devsandbox provides the security boundary.

**Works with:** Claude Code, Codex CLI, GitHub Copilot, Pi, OpenCode, Antigravity CLI, aider, and any other CLI-based development tool. The first six also get [shell wrappers](docs/tools.md#shell-wrappers-run-agents-sandboxed-by-default) and session persistence across sandbox restarts. [Pi](docs/tools.md#pi-coding-agent) is preinstalled in the default Docker image.

**Sandbox agents by default (optional):** typing `devsandbox` first is easy to forget. Shell wrappers make `claude`, `codex` and the other supported agents run through devsandbox in every new shell. Add the line for your shell to its startup file:

```bash
# fish: ~/.config/fish/config.fish
if test -z "$DEVSANDBOX"; devsandbox shell-wrappers activate fish | source; end

# bash: ~/.bashrc
if [ -z "${DEVSANDBOX:-}" ]; then eval "$(devsandbox shell-wrappers activate bash)"; fi

# zsh: ~/.zshrc
if [ -z "${DEVSANDBOX:-}" ]; then eval "$(devsandbox shell-wrappers activate zsh)"; fi
```

`claude-no-ds` or `command claude` runs the real binary unsandboxed. See [Usage Examples](#usage-examples) for wrapping only some agents or commands like `npm`.

That's it. No config files needed. On Linux the default sandbox needs no system packages - bwrap and pasta are embedded. Proxy mode (`--proxy`) is the one exception: it needs `iproute2` and `nft` or `iptables` on the host for its egress lockdown, and aborts rather than starting with open egress. On macOS, the default backend requires Docker; [Seatbelt](docs/getting-started/seatbelt.md) is an explicit, experimental native alternative.

Run `devsandbox doctor` to verify your setup.

> **macOS default:** devsandbox runs your code inside a lightweight Linux container (Debian slim) via Docker. Your project files are mounted into the container, so edits sync bidirectionally. Ensure your Docker runtime is running before using devsandbox. The first start downloads the base Docker image, including Node.js and the bundled coding agents but no npm or mise installation caches; subsequent starts reuse Docker layer caching and complete in 1-2 seconds.

## Scratchpads

Sometimes you want to run a sandboxed tool in an empty working directory - try a library, give an AI agent a clean slate, or quickly build something unrelated to your current project. `devsandbox scratchpad` gives you a managed, persistent scratch workspace without having to mkdir under `/tmp` by hand.

```bash
# Interactive shell in the default scratchpad
devsandbox scratchpad

# Named scratchpad "experiments", interactive shell
devsandbox scratchpad experiments

# Named scratchpad with a command
devsandbox scratchpad experiments claude --dangerously-skip-permissions

# Command in the default scratchpad (name it explicitly)
devsandbox scratchpad default bun init

# Ephemeral run - wipe state on exit
devsandbox scratchpad --rm experiments bun init
```

Scratchpad working directories live at `~/.local/share/devsandbox-scratchpads/scratchpad-<name>/` and persist between runs. The sandbox state (home overlay, tool caches) lives in the usual `~/.local/share/devsandbox/` tree alongside your project sandboxes.

Local `.devsandbox.toml` files are never loaded inside a scratchpad - the baseline is always global config only, so scratchpads stay uncontaminated by project-specific overrides.

### Managing scratchpads

```bash
# List all scratchpads
devsandbox scratchpad list
devsandbox scratchpad list --json

# Remove one (cleans working dir + sandbox state)
devsandbox scratchpad rm experiments

# Wipe the working dir but keep the sandbox home overlay
devsandbox scratchpad rm experiments --keep-state

# Remove everything
devsandbox scratchpad rm --all --force
```

## Security baseline

DX is the headline; isolation is the floor. The defaults are tuned so an agent inside a fresh sandbox can do its job and nothing more - no flags required.

**CAN:** Read/write your project files, use your `mise`-managed tools, inherit your shell and editor configs, run build commands, install dependencies, make API calls (logged in proxy mode).

**CANNOT:** Read SSH keys, access cloud credentials (AWS/Azure/GCloud), read `.env` secrets (masked up to 3 directory levels below the project root, skipping `node_modules`, `.git`, `vendor`, `.venv`), see other projects, push to git (by default), or modify your system.

### Resource access defaults

The table describes bwrap and container backends. [Seatbelt](docs/getting-started/seatbelt.md) uses policy denials instead of file masks, a private home, and per-repository read-only Git snapshots. It permits private Unix sockets but by default denies IP listeners, host sockets and Mach services other than user lookup, and rejects resource caps and host credential sharing.

| Resource | Default Access |
| --- | --- |
| Project directory | Read/Write |
| `.env` / `.env.*` files | Hidden (masked with `/dev/null`); scanned up to 3 directory levels below the project root, skipping `node_modules`, `.git`, `vendor`, `.venv`. Configurable - [`hide_env_files`](docs/configuration.md#sandbox-settings) / `--no-hide-env` expose them |
| `~/.ssh` | Not mounted |
| `~/.aws`, `~/.azure`, `~/.gcloud` | Not mounted |
| `~/.gitconfig` | Sanitized: identity plus your global ignore/attributes rules, no credentials ([what the safe copy carries](docs/configuration.md#what-the-safe-copy-carries)) |
| `.git` directory | Read-only (no commits, no credentials) |
| mise-managed tools | Read-only |
| Network (default) | Full access |
| Network (proxy mode) | Isolated and logged; enforcement strength varies by backend (see [per-backend behavior](docs/proxy.md#backend-specific-behavior)) |
| Outgoing secrets (proxy + redaction) | Blocked or redacted in requests the proxy sees (see [redaction coverage](docs/proxy.md#redaction-coverage)) |
| Host memory, CPU, process count | Unlimited by default on bwrap and docker; krun defaults to 4g memory and 2 CPUs. Cap them with [`[sandbox.resources]`](docs/configuration.md#resource-limits), or lower the sandbox's CPU priority with `cpu_weight` (bwrap) |

Everything is configurable. See [Configuration](docs/configuration.md) for details.

## Features

- **Your real dev env, inside the sandbox** - mise-managed tools, shell configs, editor setups (nvim, starship, tmux) auto-detected and bound, no Dockerfile required. On Linux, the `docker` and `krun` backends share the host's mise installs too, so your toolchain resolves in-guest without reinstalling ([details](docs/tools.md#tool-management-with-mise))
- **Sub-second startup** - [bubblewrap](https://github.com/containers/bubblewrap) namespaces on Linux share the host kernel; native file watching works. Docker layer caching keeps macOS restarts at 1-2s
- **Per-project isolation** - each project gets its own sandbox home, caches, and logs
- **Zero-config security baseline** - SSH keys, cloud credentials, `.env` files ([scan limits](docs/sandboxing.md#security-model)), and git credentials blocked by default
- **MITM proxy** - optional traffic inspection with log viewing, filtering, and export
- **Opt-in port auto-forwarding** - reach sandbox IPv4 and IPv6 TCP listeners through host loopback, with retries and restart cleanup ([details](docs/sandboxing.md#runtime-port-forwarding))
- **HTTP filtering** - whitelist/blacklist domains, or interactively approve requests one at a time
- **Content redaction** - scan outgoing requests for secrets, block or replace them before they leave your machine ([coverage](docs/proxy.md#redaction-coverage))
- **Resource limits** - optional memory, CPU and process caps for bwrap and container backends ([`[sandbox.resources]`](docs/configuration.md#resource-limits)); a limit that cannot be enforced aborts the launch instead of running unlimited
- **Shell wrappers** - opt-in shell functions so `claude` means `devsandbox claude`, and commands you list in [`[shell_wrappers]`](docs/configuration.md#shell-wrappers), such as `npm`, run sandboxed too; `<name>-no-ds` and `command <name>` are the escape hatches, and `--agents` wraps only the agents you name ([details](docs/tools.md#shell-wrappers-run-agents-sandboxed-by-default))
- **herdr agent session restore** - a sandboxed agent reports its native session through the filtered herdr proxy, and a restored pane resumes it back inside the sandbox ([details](docs/tools.md#agent-session-capture-and-restore))
- **Agent sessions survive the sandbox** - `claude`, `codex`, `copilot`, `pi`, `opencode` and `agy` keep their native session stores on the host, so `--resume` / `--continue` finds conversations started in an earlier run ([details](docs/tools.md#ai-coding-assistants))
- **Dev tool integrations** - `rtk` keeps its filters and tracking database ([details](docs/tools.md#rtk-cli-proxy)), `revdiff` opens review overlays in kitty or herdr, and the Docker socket is proxied read-only
- **Git modes** - readonly (default), readwrite (with SSH/GPG), or disabled
- **Desktop notifications** - sandboxed apps can send notifications to the host via XDG Desktop Portal (Linux)

## How It Works

**Linux:** Uses [bubblewrap](https://github.com/containers/bubblewrap) to create namespace-based isolation. No root privileges, no Docker, no system packages required for the default sandbox - bwrap and pasta binaries are embedded. Startup is sub-second. Proxy mode (`--proxy`) additionally needs `iproute2` and `nft` or `iptables` on the host for its egress lockdown; see [proxy mode](docs/proxy.md#requirements-bwrap-backend).

**macOS default:** Uses Docker containers with volume mounts that mirror the bwrap behavior. Named volumes provide near-native filesystem performance. Containers are cached for 1-2 second restarts.

**macOS native, experimental:** `devsandbox --isolation=seatbelt --proxy pi` runs your host's macOS binaries under Seatbelt, with no Docker, VM or images. It uses deprecated `sandbox-exec` and unsupported SBPL policies, and has fewer integrations. See [Seatbelt setup and limitations](docs/getting-started/seatbelt.md). Automatic selection remains Docker on macOS and bwrap on Linux.

The bwrap and container backends automatically detect your shell, tools, and editor configs and make them available inside the sandbox. On a Linux host, the container backends additionally share the host's mise installs, so your toolchain resolves in-guest without a reinstall; macOS container backends install tools inside the sandbox instead ([details](docs/tools.md#tool-management-with-mise)).

**Untrusted code (experimental):** bwrap and Docker share the host kernel, so a kernel-level exploit escapes both. The opt-in `krun` backend (`--isolation krun`) runs the same sandbox image inside a [libkrun](https://github.com/containers/libkrun) microVM via `podman --runtime krun`, giving the workload its own guest kernel behind a hardware virtualization boundary (KVM on Linux, HVF on macOS). Requires `podman`, a libkrun-enabled `crun`, and `/dev/kvm` on Linux or Apple Silicon on macOS (plus `nft` or `iptables` for proxy mode on Linux, usually already present). See [Isolation Backend](docs/configuration.md#krun-microvm-backend-experimental).

## Usage Examples

```bash
# Interactive sandbox shell
devsandbox

# Run any command in the sandbox
devsandbox npm install
devsandbox go test ./...
devsandbox cargo build

# AI assistant with traffic monitoring
devsandbox --proxy claude --dangerously-skip-permissions

# View what the AI accessed
devsandbox logs proxy --last 50

# Follow traffic in real-time (in a second terminal)
devsandbox logs proxy -f

# Whitelist-only network access
devsandbox --proxy --filter-default=block \
  --allow-domain="*.github.com" \
  --allow-domain="api.anthropic.com"

# Choose isolation backend explicitly
devsandbox --isolation=docker npm install

# Ephemeral sandbox (state removed after exit, unless another session for the
# same project is still using it - see docs/sandboxing.md#container-persistence)
devsandbox --rm

# Shell wrappers (see Quickstart) for only the agents you name, leaving the rest unsandboxed.
# Add to ~/.bashrc (fish and zsh forms: devsandbox shell-wrappers --help)
if [ -z "${DEVSANDBOX:-}" ]; then eval "$(devsandbox shell-wrappers activate bash --agents claude,codex)"; fi
```

The same activation line wraps package tooling you list, so `npm install` runs its dependencies' install scripts inside the sandbox instead of on your host:

```toml
# ~/.config/devsandbox/config.toml
[shell_wrappers]
commands = ["bun", "node", "npm"]
```

## Git Integration

By default, `.git` is mounted read-only - you can view history, diff, and status, but commits are blocked and no credentials are exposed. Seatbelt instead routes Git commands to sanitized read-only snapshots, including for nested repositories and existing linked worktrees. It rejects `readwrite` and permits regular local repository writes with `disabled`. See [Seatbelt Git behavior](docs/getting-started/seatbelt.md#git). The mount and worktree behavior below applies to bwrap and container backends.

| Mode | `.git` | Commits | Credentials | gitconfig |
| --- | --- | --- | --- | --- |
| `readonly` | read-only | blocked | none **(default)** | safe copy: identity + ignore rules |
| `readwrite` | read-write | allowed | SSH, GPG, credentials | yours, plus the files it references |
| `disabled` | read-write | allowed | none | none |

In `readonly` mode devsandbox generates the sandbox's `~/.gitconfig` from your fully resolved global config, so an
identity defined in an `[include]` or `[includeIf "gitdir:..."]` block is carried in, along with your global ignore and
attributes files. Credential helpers, signing keys and everything else are dropped - see
[what the safe copy carries](docs/configuration.md#what-the-safe-copy-carries).

In `readwrite` mode your `~/.gitconfig` is mounted as it is, and so are the files it references: the global ignore and
attributes files, and every `[include]` / `[includeIf]` target that contributes a setting. Without them git would
silently ignore those settings inside the sandbox. The mounted config files are read-only, so `git config --global`
inside the sandbox fails rather than writing a copy the host never sees - see
[what readwrite carries](docs/configuration.md#what-readwrite-carries).

```toml
# ~/.config/devsandbox/config.toml
[tools.git]
mode = "readwrite"  # for trusted projects that need push/sign
```

### Worktree-aware mode

`devsandbox --worktree` creates (or reuses) a git worktree and enters the sandbox rooted there. Agent edits land on a dedicated branch without touching your main checkout.

| Flag | Behavior |
| --- | --- |
| `--worktree` | Auto-generate `devsandbox/<session-or-timestamp>` off `HEAD`. |
| `--worktree=<branch>` | Reuse the branch if it exists; otherwise create it off `--worktree-base`. |
| `--worktree-base=<ref>` | Base ref when creating a new branch. Defaults to `HEAD`. Ignored if the branch already exists. |

Interaction with `--git-mode`:

| Combination | Effect |
| --- | --- |
| `--worktree` + `--git-mode=readonly` (default) | `git status`/`log`/`diff` work; commits fail. |
| `--worktree` + `--git-mode=readwrite` | Commits land on the worktree's branch only. Main checkout untouched. |
| `--worktree` + `--git-mode=disabled` | Rejected at flag parse time. |
| `--worktree` + `--rm` | Worktree removed on exit (`git worktree remove --force` + `prune`). |
| `--worktree` outside a git repo | Rejected before sandbox spin-up. |

Worktrees live under the per-project sandbox state dir:

```
~/.local/share/devsandbox/<project-slug>/worktrees/<sanitized-branch>/
```

The slug is derived from the main repo root so worktrees of the same repo share sandbox state (overlays, logs). Branch names with slashes are stored as dashes in the filesystem leaf; the git branch name is preserved verbatim.

#### Launching inside an existing worktree

You do not need `--worktree` for a worktree you already have. When the launch directory is a linked worktree - one you created with `git worktree add`, or one a terminal multiplexer set up for you - devsandbox detects it and mounts the repository's shared git directory alongside the project, so git works normally inside the sandbox.

This matters because a worktree's `.git` is not a directory but a one-line file pointing at `<main-repo>/.git/worktrees/<name>`. That target sits outside the project mount, so without the extra mount every git command fails with `fatal: not a git repository`.

The shared git directory follows `--git-mode`: read-only under `readonly` (the default), writable under `readwrite` and `disabled`. Note that it holds the whole repository - every branch, every object, and the metadata of your other worktrees - so a `readwrite` sandbox in a worktree can write all of it, not only the branch checked out.

Sandbox state stays keyed on the worktree path, so each worktree gets its own overlay and logs. This differs from `--worktree`, which keys on the main repo root; the tradeoff is that a worktree you created keeps whatever sandbox state it already had.

Known limitations:

- A worktree of a **submodule** is detected but cannot be mounted - its shared git directory lives under `<super>/.git/modules/<name>`, which is not a repository root. devsandbox warns at launch instead of leaving you to discover a broken git.
- Launching from a **subdirectory** of a repository or worktree does not mount git metadata at all, because the project mount is the launch directory. Launch from the worktree root.
- Submodule init inside a readonly sandbox fails - not worked around.
- If git already has the canonical path registered to a different branch, invocation fails with git's own error plus a hint; run `git worktree list` to investigate.
- A stale directory at the canonical path (git has no record) causes `devsandbox` to refuse to clobber - remove it manually.

## Proxy Mode - Monitor Your AI Agent's Network Activity

Route HTTP/HTTPS traffic through a local MITM proxy. See every API call your AI agent makes in real-time, block suspicious domains, or interactively approve each request. How strongly the routing is enforced depends on the backend - bwrap and krun both fail closed behind a deny-by-default egress firewall (requires `nft` or `iptables`), Seatbelt restricts direct outbound connections to the localhost proxy port, and Docker is env-var routing only; see [per-backend behavior](docs/proxy.md#backend-specific-behavior).

```bash
# Enable proxy
devsandbox --proxy

# View logs
devsandbox logs proxy --stats        # Summary statistics
devsandbox logs proxy --errors       # Failed requests only
devsandbox logs proxy --json         # JSON export for scripting

# Interactive request approval
devsandbox --proxy --filter-default=ask
# In another terminal, before or after:
devsandbox proxy monitor
# Or show the requests in your own tool, as JSON lines
devsandbox proxy monitor --json --observe
```

On bwrap, proxy mode uses [pasta](https://passt.top/) for network namespace isolation, with an embedded binary. Docker uses per-project networks. Seatbelt uses native policy rules and has no network namespace.

The proxy URL handed to the sandbox carries a per-session credential, so no other local process can use the proxy or the credentials it injects. Debug output omits that credential from wrapper logs and audit receivers; see [Proxy authentication](docs/proxy.md#proxy-authentication).

See [Proxy Mode docs](docs/proxy.md) for filtering rules, log formats, and remote logging setup, and [Integrations](docs/proxy.md#integrations) for watching or answering requests from your own tool. Audit-grade structured logging - per-session metadata, lifecycle events, and security events forwarded to syslog/OTLP - is documented under [Audit Logging](docs/configuration.md#audit-logging).

## Installation Details

**Linux:**

Requirements:

- Linux kernel with unprivileged user namespaces enabled (verify: `unshare --user true` should succeed silently)
- No system packages required (bwrap and pasta binaries are embedded)
- Proxy mode only: `iproute2` and `nft` (or `iptables`), with the `nf_tables`/`nf_conntrack` kernel modules loadable - a `--proxy` launch aborts without them

With bwrap, Node.js can read the [host time zone name](docs/sandboxing.md#local-time) when `/etc/localtime` links to a system zone file.

On NixOS, bwrap uses the [read-only Nix store](docs/sandboxing.md#nixos) for system packages, user profile commands, and named time zones. It uses the system profile for fallback Bash and can use its `rm` in proxy mode.

```bash
# Option 1 (recommended): mise
mise use -g github:zekker6/devsandbox

# Option 2: download a release binary (Linux/Darwin, x86_64/arm64 archives on every release)
curl -L https://github.com/zekker6/devsandbox/releases/latest/download/devsandbox_Linux_x86_64.tar.gz | tar xz
sudo mv devsandbox /usr/local/bin/
```

To use system-installed binaries instead of embedded ones, set `use_embedded = false` in [configuration](docs/configuration.md).

Optional system packages (fallback if embedded extraction fails). Note: the `passt` package provides the `pasta` binary used for network namespace isolation.

```bash
# Arch Linux
sudo pacman -S bubblewrap passt

# Debian/Ubuntu
sudo apt install bubblewrap passt

# Fedora
sudo dnf install bubblewrap passt
```

**macOS:** The default backend requires a Docker runtime. See [Prerequisites](#prerequisites) for options or [Seatbelt](docs/getting-started/seatbelt.md) for the experimental native backend.

**Build from source:**

```bash
# Requires: Go 1.26+ and Task (https://taskfile.dev/)
# Or use mise to install dependencies: mise install
task build
```

### Documentation site (development)

The project ships a small documentation site (Zensical + a hand-written landing page) that deploys to GitHub Pages from `main`. To work on it locally:

```bash
# Live-reload dev servers - landing on :8001, docs on :8000 (loopback only)
task site:dev

# Production-style assembly into ./public/
task site:build

# Verify every internal link and anchor in the build above
task site:check

# Clean build artifacts
task site:clean
```

`zensical.toml` at the repo root configures the docs site; landing source lives under `site/landing/`. The CI workflow `.github/workflows/pages.yml` runs `task site:build site:check` and uploads `./public/` to GitHub Pages; the same pair runs on every pull request via `.github/workflows/lint.yml`.

`README.md` and `CHANGELOG.md` are rendered into the site as the docs home and changelog pages. Their links are written relative to the repo root (`docs/proxy.md`) so they resolve when browsing on GitHub; `task site:snippets` rebases them onto the including page and writes the result to the generated, git-ignored `docs/.include/`. Edit the two root files, never `docs/.include/`. Because that output is static, `task site:dev` does not pick up a README or CHANGELOG edit until the task is run again.

One-time setup (must be done in the GitHub UI, cannot be done from the workflow): **Repository → Settings → Pages → Source = "GitHub Actions"**. After the first successful workflow run, the site is reachable at `https://zekker6.github.io/devsandbox/`.

`devsandbox sandboxes prune` preserves shared temp directories across sandbox base-path changes and keeps worktree-cleanup records for retained sandboxes. See [Pruning Sandboxes](docs/sandboxing.md#pruning-sandboxes).

## Quick Reference

```bash
devsandbox                          # Interactive sandbox shell
devsandbox <command>                # Run command in sandbox
devsandbox --proxy                  # Enable proxy mode
devsandbox --rm                     # Ephemeral sandbox
devsandbox --info                   # Show sandbox configuration
devsandbox doctor                   # Check installation
devsandbox scratchpad [name]        # Sandbox in a clean scratch workspace (alias: sp)
devsandbox scratchpad list          # List scratchpads
devsandbox config init              # Generate config file
devsandbox config show              # Print the resolved configuration
devsandbox config path              # Print the config file location
devsandbox sandboxes list           # List all sandboxes
devsandbox sandboxes prune          # Remove stale sandboxes, reclaim host state
devsandbox sessions                 # List running sandbox sessions
devsandbox forward 3000             # Forward a host port into a running sandbox
devsandbox logs proxy               # View proxy logs
devsandbox logs proxy -f            # Follow logs in real-time
devsandbox proxy monitor            # Approve or block requests in ask mode
devsandbox tools list               # List available tools
devsandbox tools check              # Verify tool setup
devsandbox trust add <path>         # Trust a local .devsandbox.toml
devsandbox overlay migrate          # Promote overlay contents to the host path
devsandbox shell-wrappers activate  # Print wrappers to eval from your startup file
devsandbox run-agent claude ...     # Agent wrapper entrypoint: re-enter the sandbox
devsandbox run-command npm ...      # Command wrapper entrypoint: re-enter the sandbox
devsandbox image build              # Build Docker image (macOS)
```

## Claude Code plugin

The repository doubles as a [Claude Code](https://code.claude.com/docs/) plugin marketplace with two plugins, installed independently:

```
/plugin marketplace add zekker6/devsandbox
/plugin install devsandbox-config@devsandbox
/plugin install devsandbox-triage@devsandbox
```

| Plugin | What it adds |
| --- | --- |
| `devsandbox-config` | A skill that answers configuration questions by fetching this site's documentation, rather than recalling an older release |
| `devsandbox-triage` | A Bash tool hook that recognizes a failing command as one of devsandbox's restrictions and names the setting or document that explains it |

Ask the first in plain language - "which key lets the agent commit?", "how do I allow only github.com?", "why is my `keep_containers` setting ignored?". Answers cite the page and section they came from, and a setting that does not exist is reported as missing instead of invented. It reads the pages under `https://zekker6.github.io/devsandbox/docs/` at the time it answers, so it needs network; without one it says so rather than guessing. Inside a devsandbox checkout it reads the local `docs/` instead, which match the code in front of you.

The second stays quiet until a command fails on something the sandbox blocks - a read-only `.git`, an unmounted `~/.ssh`, a request the proxy filter refused - and then explains the cause once instead of letting the agent retry against the boundary. It matches a fixed table of signatures taken from devsandbox's own sources and emits nothing on anything it does not recognize. Needs `jq`; see [its README](https://github.com/zekker6/devsandbox/blob/main/.claude-plugin/devsandbox-triage/README.md).

## Documentation

| Page | Contents |
| --- | --- |
| [Seatbelt](docs/getting-started/seatbelt.md) | Experimental native macOS setup, copied-home behavior, network policy and limitations |
| [Sandboxing](docs/sandboxing.md) | Isolation backends, security model, filesystem layout, overlay mounts, custom mounts, Docker backend details |
| [Proxy Mode](docs/proxy.md) | Traffic inspection, log viewing/filtering/export, HTTP filtering, ask mode, content redaction, credential injection, remote logging |
| [Tools](docs/tools.md) | mise integration, shell/editor/prompt setup, AI assistant configs and shell wrappers, rtk, Git modes, Docker socket proxy, kitty/herdr/herdr-core/zellij terminal integration, XDG desktop portal |
| [Configuration](docs/configuration.md) | Config file reference, per-project configs, conditional includes, port forwarding, overlay settings, resource limits |
| [Use Cases](docs/use-cases.md) | Shell aliases, autocompletion, development workflows, security monitoring scripts |

## Limitations

**Linux (bwrap):**

- Requires unprivileged user namespaces (see [Troubleshooting](docs/sandboxing.md#troubleshooting) for distro-specific guidance)
- SELinux or AppArmor may restrict namespace operations (see [Security Modules](docs/sandboxing.md#security-modules))
- MITM proxy may break tools with certificate pinning
- Proxy mode needs `nft` or `iptables` with `nf_tables`/`nf_conntrack` loaded for its egress lockdown; a launch aborts rather than run with open egress. Proxy-mode sandboxes are IPv4-only (pasta runs with `-4`)
- GUI applications are not supported (no display server forwarding), but desktop notifications work via XDG Portal
- `[sandbox.resources]` limits need cgroup v2 and a systemd user manager with the `memory`/`cpu`/`pids` controllers delegated to `user@<uid>.service`; a limit that cannot be enforced aborts the launch. Nothing about systemd is required when no limits are configured

**macOS (Docker):**

- Requires a running Docker daemon
- Project directory access goes through macOS virtualization (VirtioFS/gRPC-FUSE), which may be slower for I/O-heavy operations. Sandbox-internal operations (npm install, Go builds) use named Docker volumes with near-native speed.
- File watching (hot reload) may require polling mode. See [File Watching Limitations](docs/sandboxing.md#file-watching-limitations) for workarounds.
- Network isolation uses HTTP_PROXY instead of pasta

**macOS (Seatbelt, experimental):**

- Explicit-only native backend using deprecated `sandbox-exec` and unsupported SBPL policies; actual enforcement needs macOS validation
- Native startup permits root-directory reads, read-only system-selector checks and named sysctl queries such as the page size and the host name, not recursive host-file access or unrestricted sysctl reads. Ancestors of permitted project and tool paths allow metadata queries, not directory listings. Hidden paths have explicit metadata denials.
- No host sockets, host Keychain, GUI integrations or SSH-agent attachment; Unix sockets work in the private temporary and runtime directories. IP listeners and the certificate trust service are opt-in
- Mount rules apply in `readonly` and `hidden` mode only. No resource caps, port forwarding, `--worktree` creation or concurrent native sessions per project; existing linked worktrees support read-only Git
- Read-only installations are shared where possible; copied writable state can still use substantial disk space and does not merge later host changes
- Apple developer-directory selection is resolved on the host and passed into the sandbox automatically, without granting access to additional toolchain paths
- Native launches appear in `devsandbox sessions`, with forwarding marked unavailable
- See [Seatbelt limitations](docs/getting-started/seatbelt.md) before use

**krun (microVM, experimental):**

- Proxy-mode egress lockdown is applied host-side in the VMM's pasta network namespace and needs `nft` or `iptables` on the host
- `devsandbox forward` is best-effort - the session is registered, but reaching a guest listener is not yet validated
- macOS is not yet validated and requires Apple Silicon; **proxy mode is refused on macOS** because the egress lockdown is Linux-only (fails closed rather than running with open egress)
- IPv6 is disabled in the guest under proxy mode (pasta runs with `-4`)
- `pids` from `[sandbox.resources]` is not enforceable - the container is the libkrun VMM process and the guest kernel owns its own PID space, so krun skips the flag and warns; `memory` and `cpus` apply normally (defaulting to `4g`/`2`)
- Every launch boots a fresh microVM - no `keep_container` reuse, and no online boot-time install of the project's mise tools (see [krun backend](docs/getting-started/krun.md))

**bwrap and container backends:**

- Docker socket access is read-only (no container creation/deletion) - see [Tools docs](docs/tools.md#docker)
- No nested Docker (cannot run Docker inside the sandbox)

## License

MIT
