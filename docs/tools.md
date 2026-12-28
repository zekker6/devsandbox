# Tools

How development tools are made available inside the sandbox.

devsandbox makes development tools available inside the sandbox while maintaining security boundaries.

## Inspecting Tools

Use the `tools` command to see which tools are available and how they're configured.

### List Available Tools

```bash
# List tools detected on your system
devsandbox tools list

# Include unavailable tools
devsandbox tools list --all

# JSON output for scripting
devsandbox tools list --json
```

Example output:

```
┌───────────────┬───────────┬───────────────────────────────────────────────┐
│     NAME      │  STATUS   │                  DESCRIPTION                  │
├───────────────┼───────────┼───────────────────────────────────────────────┤
│ agy           │ available │ Google Antigravity CLI assistant              │
│ claude        │ available │ Claude Code AI assistant                      │
│ copilot       │ available │ GitHub Copilot integration                    │
│ git           │ available │ Git configuration (safe mode, no credentials) │
│ go            │ available │ Go language environment isolation             │
│ mise          │ available │ Tool version manager (node, python, go, etc.) │
│ nvim          │ available │ Neovim editor configuration                   │
│ oh-my-posh    │ missing   │ Oh My Posh prompt with sandbox indicator      │
│ oh-my-zsh     │ missing   │ Oh My Zsh framework with sandbox indicator    │
│ opencode      │ available │ OpenCode AI assistant                         │
│ pi            │ available │ Pi coding agent AI assistant                  │
│ portal        │ available │ XDG Desktop Portal (notifications)            │
│ powerlevel10k │ missing   │ Powerlevel10k zsh theme                       │
│ rtk           │ available │ rtk CLI proxy (token-optimized output)         │
│ starship      │ available │ Starship prompt with sandbox indicator        │
│ tmux          │ missing   │ Tmux terminal multiplexer with sandbox indicator │
└───────────────┴───────────┴───────────────────────────────────────────────┘
```

Note: Tools show as "available" if their binary is found or config exists, "missing" otherwise.

### Tool Details

View bindings, environment variables, and shell init for a specific tool:

```bash
# Show details for a tool
devsandbox tools info mise

# Show details for all tools
devsandbox tools info --all

# Print absolute paths instead of ~ notation
devsandbox tools info mise --resolve

# JSON output
devsandbox tools info mise --json
```

Example output:

```
Tool: mise
Status: available
Description: Tool version manager (node, python, go, etc.)
Binary: /home/user/.local/bin/mise

Bindings:
  ~/.local/bin                        (read-only, optional)
  ~/.config/mise                      (read-only, optional)
  ~/.local/share/mise                 (read-only, optional)

Environment Variables: (none)

Shell Init:
  if command -v mise &>/dev/null; then eval "$(mise activate bash)"; fi
```

### Verify Tool Setup

Check tool availability and verify binding paths exist:

```bash
# Check all tools
devsandbox tools check

# Check specific tools
devsandbox tools check mise git claude

# JSON output
devsandbox tools check --json
```

Example output:

```
Checking tools...

✓ mise (/home/user/.local/bin/mise)
    ✓ ~/.local/bin
    ✓ ~/.config/mise
    ✓ ~/.local/share/mise
✓ git (/usr/bin/git)
    ○ ~/.local/share/devsandbox/<project>/generated/.gitconfig.safe (optional, missing)
    ○ ~/.local/share/devsandbox/<project>/generated/.gitignore.safe (optional, missing)
    ○ ~/.local/share/devsandbox/<project>/generated/.gitattributes.safe (optional, missing)
    • config: ~/.gitconfig
    • config: ~/.config/git/ignore
✓ claude (/home/user/.local/bin/claude)
    ✓ ~/.claude
✗ starship (not available)
    ! starship binary not found in PATH

Summary: 3/4 tools available
```

The `config:` lines are the host files the tool reads its configuration from, resolved the same way a
launch resolves them - so a `core.excludesFile` set from an `[include]` is reported at the path it
actually names. They are not bindings; the lines above them are.

## Tool Management with mise

[mise](https://mise.jdx.dev/) is the recommended (but optional) tool manager. If installed, all mise-managed tools are
automatically available inside the sandbox.

### How It Works

By default, mise directories are bind-mounted read-only:

```
~/.config/mise      → Sandbox (read-only)
~/.local/share/mise → Sandbox (read-only)
~/.local/state/mise → Sandbox (read-only)
```

This means:

- All installed tool versions are available
- Tool configurations (`.mise.toml`) are respected
- New tools cannot be installed from inside the sandbox (by default)

Project mise configs are trusted inside the sandbox automatically: devsandbox exports `MISE_TRUSTED_CONFIG_PATHS=<project dir>` into the sandbox on every backend, so every mise config file under the project tree loads without a trust prompt. That trust exists only inside the sandbox. devsandbox never runs `mise trust` on the host, so a cloned repository's `.mise.toml` stays untrusted in your host shell until you trust it there yourself - its hooks, templates and `env` blocks cannot run in your host shell on devsandbox's say-so.

On the container backends (`docker` and `krun`) the guest boots from a fresh image, but `MISE_DATA_DIR` points at the persistent sandbox home, so tools you install inside the sandbox (python, go, etc.) are installed once and reused on later runs rather than re-downloaded every launch. The image's pre-baked node is mirrored into that data dir on startup so it resolves immediately without a reinstall.

On Linux hosts the container backends also share the host's installed tools: `~/.local/share/mise/installs` is mounted read-only into the guest, and on startup each host-installed version is mirrored into the sandbox data dir as a real version directory of symlinks (and the mise shims regenerated), so your host toolchain resolves inside `docker`/`krun` sandboxes without reinstalling or network access. The guest also runs the **host's own `mise` binary** when `~/.local/bin/mise` is mounted and executes in the guest (falling back to the image's otherwise): mise versions can disagree about a tool's backend and on-disk layout, so binary parity is what keeps host-installed tools resolving exactly as they do on the host. A version you install inside the sandbox always takes precedence over the host copy. Three caveats:

- Host tools that were **compiled locally** against a newer glibc than the guest image ships may fail to run in the guest (upstream prebuilt tools - node, go, and most others - are unaffected). Fix: `mise uninstall <tool>@<version>` inside the sandbox (this only removes the seeded symlink, not the host install) and `mise install` to get a guest-local build.
- On macOS hosts nothing is shared: the guest is Linux, so host (darwin) binaries cannot run in it.
- Only the **installs directory itself** is shared, so a tool whose runtime lives outside it does not work in-guest. A `pipx:` tool backed by a uv-managed Python is the common case: the tool is seeded as a version dir, but its interpreter (under the uv data dir) is not mounted, so it fails to start. Reinstall such a tool inside the sandbox.

A host global config (`~/.config/mise/config.toml`) with `@latest` `npm:`/`go:`/`pipx:` tool specs is a hazard on an egress-locked sandbox: even when the tool itself is seeded from the host, mise refreshes the remote version list behind each `@latest` spec over the network, some backends' lookups (npm registry, python-build) never traverse the proxy and hang to their timeout, and mise re-resolves the toolset per listed row with no negative cache - a single `mise ls` can turn into hundreds of doomed lookups. devsandbox defends in three layers:

- The **krun + proxy guest runs mise offline** (`MISE_OFFLINE=1`): everything resolves instantly from installed/cached data - with host installs seeded, that is your full host toolchain. krun runs **no** online boot-time install of your project's tools: it is always ephemeral (`keep_container` does not apply to it), and the online `mise install` pass only runs on the persistent-container `docker` paths. Under krun the guest's startup work is purely local - seeding the baked and host installs into the data dir and regenerating shims, all with `MISE_OFFLINE=1`. A tool your `.mise.toml` pins that is neither seeded nor already in the sandbox home is therefore not fetched for you: install it inside the sandbox with an explicit `MISE_OFFLINE=0 mise install ...`.
- All **proxy-mode sandboxes bound remote lookups to 3s** (`MISE_FETCH_REMOTE_VERSIONS_TIMEOUT=3s`, was mise's 20s default; override via the sandbox env config).
- The **startup shim resolves nothing over the network** (`MISE_OFFLINE=1` for its own mise invocations).

To avoid the residual per-lookup warnings on non-krun proxy sandboxes entirely:

- Pin the versions in your global config, or prefer a per-project `.mise.toml` for the tools a sandboxed project actually needs.
- Set `ignore_global_config` for mise so the sandbox does not read your host global `config.toml` at all (your project `.mise.toml`, the baked node, and `~/.config/mise/settings.toml` still apply):

  ```toml
  [tools.mise]
  ignore_global_config = true
  ```

  This defaults to `false` (the host global config is respected). It applies to every backend (`bwrap`, `docker`, `krun`).

### Writable Mise (Overlay Mode)

Configure the overlay mount mode for mise to allow installing tools inside the sandbox. In `~/.config/devsandbox/config.toml`:

```toml
[tools.mise]
mount_mode = "overlay"    # Persist tool installations across sessions
# mount_mode = "tmpoverlay"  # Discard on exit (safer)
```

With overlay enabled:

- Sandbox can install new tool versions
- Host mise directories remain unchanged
- Changes are isolated to the sandbox

The global `[overlay] default` setting controls all tools. Per-tool `mount_mode` overrides the global default. See [Sandboxing: Overlay Filesystem](sandboxing.md#overlay-filesystem) for details on overlay modes and how layering works.

### Supported Tools

Any tool installable via mise works inside the sandbox:

| Category         | Examples                                |
|------------------|-----------------------------------------|
| Languages        | Node.js, Python, Go, Rust, Ruby, Java   |
| Package Managers | npm, pnpm, yarn, pip, cargo, uv, poetry |
| Build Tools      | make, cmake, ninja                      |
| Utilities        | jq, yq, gh, aws-cli                     |

### Installing Tools

Install tools on your host system (outside the sandbox):

```bash
# Install Node.js
mise install node@20

# Install Python
mise install python@3.12

# Install multiple tools
mise install node@20 python@3.12 go@1.22
```

Tools are then automatically available in all sandboxes.

## Shell Configuration

devsandbox detects your shell from `$SHELL` and loads appropriate configurations:

### Bash

```
~/.bashrc       → Sandbox (read-only)
~/.bash_profile → Sandbox (read-only)
~/.profile      → Sandbox (read-only)
```

### Zsh

```
~/.zshrc        → Sandbox (read-only)
~/.zshenv       → Sandbox (read-only)
~/.zprofile     → Sandbox (read-only)
```

### Fish

```
~/.config/fish/ → Sandbox (read-only)
```

**Note:** Shell configurations are read-only. Changes made inside the sandbox won't persist.

## Prompt Tools

devsandbox can display a sandbox indicator in your shell prompt. Several popular prompt tools are supported.

### Environment Variables

Inside the sandbox, these variables are always set:

- `DEVSANDBOX=1` - Indicates running inside a sandbox
- `DEVSANDBOX_PROJECT=<name>` - The project name

You can use these in custom prompt configurations.

### Starship

[Starship](https://starship.rs/) is automatically configured with a `[sandbox]` indicator:

```
~/.config/starship.toml → Modified with sandbox segment
```

### Powerlevel10k

[Powerlevel10k](https://github.com/romkatv/powerlevel10k) is configured with a custom `devsandbox` segment that shows
when `$DEVSANDBOX` is set.

### Oh My Zsh

[Oh My Zsh](https://ohmyz.sh/) gets a sandbox indicator prepended to the `PROMPT`.

### Oh My Posh

[Oh My Posh](https://ohmyposh.dev/) configurations are mounted. You can add a custom segment using the `$DEVSANDBOX`
environment variable.

### tmux

[tmux](https://github.com/tmux/tmux) is configured to show `[SANDBOX]` in the status bar with a red background when
running inside the sandbox.

## Editor Support

### Neovim

Neovim configuration is available inside the sandbox:

```
~/.config/nvim      → Sandbox (read-only)
~/.local/share/nvim → Sandbox (read-only)
~/.local/state/nvim → Sandbox (read-only)
```

This includes:

- Your init.lua/init.vim
- Installed plugins
- LSP configurations
- Color schemes

### Other Editors

For other editors, mount their config directories manually or use the sandbox home.

## AI Coding Assistants

AI coding assistants execute arbitrary code - installing packages, running builds, making network requests. Running them inside devsandbox ensures they can do their job without accessing your credentials, keys, or secrets.

### Shell wrappers: run agents sandboxed by default

Remembering to type `devsandbox` first is the weak point. `devsandbox shell-wrappers activate` prints shell functions that send supported agents, and any [commands you configure](#wrapping-other-commands), through the sandbox automatically. Nothing is written to disk: you evaluate the output from your own startup file, the way `mise activate` works.

| Shell | Startup file | Line to add |
| ------- | -------------- | ------------- |
| fish | `~/.config/fish/config.fish` | `if test -z "$DEVSANDBOX"; devsandbox shell-wrappers activate fish \| source; end` |
| bash | `~/.bashrc` | `if [ -z "${DEVSANDBOX:-}" ]; then eval "$(devsandbox shell-wrappers activate bash)"; fi` |
| zsh | `~/.zshrc` | `if [ -z "${DEVSANDBOX:-}" ]; then eval "$(devsandbox shell-wrappers activate zsh)"; fi` |

`devsandbox agent-wrappers activate` is the command's previous name and remains an alias. A startup line that uses it keeps working and produces the same output, configured commands included.

The `if ... $DEVSANDBOX ...` guard on each line is load-bearing, not boilerplate: these startup files are bind-mounted into the sandbox, where `devsandbox` need not exist, so an unguarded line would fail with command-not-found on every in-sandbox shell start. See **Two guards** below.

The shell argument defaults to the base name of `$SHELL`, so `devsandbox shell-wrappers activate` alone works for a quick look at what would be defined. Once the line is in place:

```bash
claude                # -> devsandbox claude, in the current directory
claude --resume ID    # arguments pass through untouched
claude-no-ds          # escape hatch: the real binary, unsandboxed
command claude        # escape hatch: the real binary, unsandboxed
```

The wrappable agents are `claude`, `pi`, `codex`, `opencode`, `copilot` (the standalone GitHub Copilot CLI), and `agy` (the Google Antigravity CLI). Only the ones actually installed on your host are wrapped. Because the snippet is regenerated at every shell start, a newly installed agent, or an upgrade that moved devsandbox into a new directory, is picked up by the next shell with nothing to re-run. Configured commands are a snapshot of the directory activation ran in instead; see [Wrapping other commands](#wrapping-other-commands). With none of them on the host the output opens with a comment saying so, followed by the cleanup that removes an earlier activation's wrappers. It is still valid shell, so your startup file keeps working.

**Wrapping only some of them.** `--agents` narrows the set, so the agents you leave out keep running unsandboxed as usual:

| Shell | Line to add |
| ------- | ------------- |
| fish | `if test -z "$DEVSANDBOX"; devsandbox shell-wrappers activate fish --agents claude,codex \| source; end` |
| bash | `if [ -z "${DEVSANDBOX:-}" ]; then eval "$(devsandbox shell-wrappers activate bash --agents claude,codex)"; fi` |
| zsh | `if [ -z "${DEVSANDBOX:-}" ]; then eval "$(devsandbox shell-wrappers activate zsh --agents claude,codex)"; fi` |

Values are comma-separated, given by repeating the flag, or both: `--agents claude,codex` and `--agents claude --agents codex` select the same pair. Omitting the flag wraps every supported agent, which is what the lines further up do.

Names are checked strictly. An unsupported name, or an explicitly empty `--agents ''`, exits non-zero listing the supported agents and writes nothing to stdout - so a startup file never evaluates half a snippet. Duplicates collapse to one wrapper, and the order you type the names in does not matter: definitions are emitted in the fixed order `claude`, `pi`, `codex`, `opencode`, `copilot`, `agy`. Selecting an agent you have not installed is not an error - it is simply not wrapped, and the next shell picks it up once you install it; select only agents you do not have and the output is that same no-wrapper comment, naming just your selection and still valid shell.

If you use [herdr's agent session restore](#agent-session-capture-and-restore), keep `claude`, `pi` and `codex` in the selection. Restore works by herdr typing that agent's own resume command into the pane shell for the wrapper to intercept, so an agent you leave out has its resume run against the host agent instead - it starts fresh rather than reopening the sandboxed session.

#### Wrapping other commands

Agents are not the only programs worth sandboxing by default. `npm install` runs every dependency's lifecycle scripts with your full access to the host, and `bun` and `node` run whatever the project hands them. List such commands under [`[shell_wrappers]`](configuration.md#shell-wrappers) and the same activation line wraps them:

```toml
# ~/.config/devsandbox/config.toml, or a project's .devsandbox.toml
[shell_wrappers]
commands = ["bun", "node", "npm"]
```

```bash
npm install           # -> devsandbox run-command npm install, in the current directory
npm-no-ds install     # escape hatch: the host npm, unsandboxed
command npm install   # escape hatch: the host npm, unsandboxed
```

The list is empty by default, so nothing beyond the agents is wrapped until you name it. A configured command is wrapped whether or not the host has it installed, because it is looked up inside the sandbox when you run it. `--agents` has no effect on this list.

Command wrappers call `devsandbox run-command <command>` rather than `devsandbox <command>`. That keeps a command that shares a name with a devsandbox subcommand, such as `config` or `tools`, running as a sandboxed workload instead of reaching the subcommand.

Names are checked when the config loads. A bad name in the global config or an include stops activation before any shell code is written; one in a project file makes activation skip that file, as described below. A name must be a bare word of `[A-Za-z0-9_-]` that does not start with `-` and does not end in `-no-ds`, the suffix reserved for bypass functions. It cannot be `devsandbox` or a supported agent, compared case-insensitively. Agents go through `--agents`, which keeps herdr's resume guards in front of them. Shell keywords (including zsh's reserved declaration words such as `typeset`, which zsh parses as syntax before any function is looked up), names fish refuses for a function, and the builtins the snippet relies on are refused as well: `_`, `alias`, `and`, `argparse`, `begin`, `break`, `builtin`, `case`, `command`, `continue`, `coproc`, `declare`, `do`, `done`, `elif`, `else`, `end`, `esac`, `eval`, `exec`, `export`, `fi`, `float`, `for`, `foreach`, `function`, `functions`, `if`, `in`, `integer`, `local`, `nocorrect`, `noglob`, `not`, `or`, `printf`, `read`, `readonly`, `repeat`, `return`, `select`, `set`, `source`, `status`, `string`, `switch`, `test`, `then`, `time`, `type`, `typeset`, `unalias`, `unset`, `until` and `while`.

**Project lists need trust.** The command list is read the way a launch in the current directory reads it: the global config, matching `[[include]]` files and the project's `.devsandbox.toml` combine into one list with duplicates removed. A project file's commands reach your host shell only once the file is [trusted](configuration.md#local-config-files). Activation never asks: it runs at shell start, where a question would swallow the next line typed into the terminal, such as the resume command herdr types into a restored pane. An untrusted or changed file is skipped with a note on stderr, and only the global and include commands are wrapped. Review and approve it at the prompt a launch in that directory shows, then run activation again. `devsandbox trust add` approves the file as it is on disk without showing it, so use it only for a file you have already read: a changed file may be one sandboxed code edited. The protection a project list gets also rests on the sandbox being unable to edit that file, which `sandbox.config_visibility` guarantees unless you set it to `readwrite`. With `readwrite`, sandboxed code can change the file, leaving it untrusted so its commands stop being wrapped at the next activation. List a command in the global config when it must stay wrapped.

A project file that cannot be read or parsed, is not a regular file, is larger than 1 MiB, or fails validation, is skipped the same way, with a warning on stderr, and the agents and the global and include commands are still wrapped. The project directory is writable from inside the sandbox, so that file must not be able to leave a host shell without wrappers. For the same reason, activation in a current directory that no longer exists, such as a project subdirectory removed from inside the sandbox, wraps the agents and the global commands with a warning on stderr. A global config or include that fails to load stops activation with no output.

**Activation takes a snapshot, so refresh it after `cd`.** The wrappers reflect the config as it was when activation ran. There is no directory hook: a shell started in a project gets that project's commands, and moving to another project or editing a config changes nothing until you run activation again in the new directory:

| Shell | Refresh the current shell |
| ------- | ------------- |
| fish | `devsandbox shell-wrappers activate fish \| source` |
| bash | `eval "$(devsandbox shell-wrappers activate bash)"` |
| zsh | `eval "$(devsandbox shell-wrappers activate zsh)"` |

Each activation first removes the wrappers and `-no-ds` functions the previous one defined, then defines the current set, so a command that left the list stops being wrapped. The names are tracked in a shell variable that is not exported, so the sandbox never inherits it, and no function activation did not define is touched. The one exception is a function of your own that has a wrapped name: activation replaces it, and it does not come back when the name leaves the list. `command <name>` reaches the binary either way.

**Two guards, and why the line carries one of its own.** The emitted snippet wraps every definition in a `DEVSANDBOX` test, so nothing is wrapped inside a sandbox and a wrapper cannot recurse. The line you paste repeats that test: startup files are mounted into the sandbox while devsandbox itself need not exist in there, so an unguarded line would fail with command-not-found on every in-sandbox shell start.

**Scope, stated exactly.** fish sources `config.fish` for non-interactive `fish -c` invocations too, so a fish script calling `claude`, or a configured `npm`, gets the wrapper. bash and zsh only source their rc file for interactive shells, so scripts there are unaffected. They also expand an alias before looking up any function, so an alias with a wrapped name, such as `alias npm=pnpm`, runs instead of the wrapper and stays unsandboxed; remove the alias to use the wrapper.

Agent wrappers call `devsandbox run-agent <agent>` and command wrappers call `devsandbox run-command <command>`. Both decide the same way: inside a sandbox they run the real program, and outside they re-enter devsandbox in the current directory. A command `run-command` cannot find inside a sandbox exits 127, the status a shell gives a missing command.

**PATH resolution, exactly where it is safe.** The activation line resolves `devsandbox` through `PATH`, because it runs once per shell start and an absolute path there would break on every upgrade that moved the binary. The snippet that command emits bakes in the absolute path it resolved for itself, so no wrapper invocation goes through `PATH`: a project-local bin directory on `PATH` is writable by the sandbox, and resolving devsandbox through it would run that binary on the host. If the baked path disappears mid-session, the wrapper fails closed with `devsandbox: no executable at <path> - reinstall devsandbox, then start a new shell to refresh the wrappers` and exits 127 rather than falling back to a lookup.

The wrappers are a standalone feature, independent of herdr. herdr's native session restore builds on them, which means the line has to be in the startup file of the shell herdr opens panes with (`[terminal] default_shell`, falling back to `$SHELL`) - not only your login shell. See [Agent session capture and restore](#agent-session-capture-and-restore).

To undo everything: remove the line from your startup file.

### Claude Code

Claude Code is fully supported:

```bash
# Run Claude Code in sandbox
devsandbox claude

# With permissions disabled (recommended in sandbox)
devsandbox claude --dangerously-skip-permissions
```

Everything after `devsandbox` is passed to the sandboxed command. `--dangerously-skip-permissions` is a Claude Code flag that skips permission prompts - safe inside the sandbox because devsandbox provides the security boundary.

Configuration directories are mounted read-write to allow Claude to save settings:

```
~/.claude           → Sandbox (read-write)
~/.config/Claude    → Sandbox (read-write)
~/.claude.json      → Sandbox (per-project copy, seeded on first launch)
```

These directories are isolated to the sandbox home - not your real host directories. Claude's conversation state and settings persist across sandbox sessions for the same project but are not shared with your host.

`~/.claude.json` contains MCP servers, per-project trust, onboarding and account state that your host Claude Code reads on every start. The sandbox gets a private copy on the project's first launch, never a writable bind of the host file. Claude can modify its copy without registering an MCP server your host would launch. Later host changes do not replace that copy.

Docker on macOS keeps the sandbox home in a named volume. Container setup seeds that volume from the private copy too, preserving any non-empty configuration already in the volume. The setup manifest containing the copy is host-owned, mode `0600`, and mounted read-only. Upgrading recreates containers that used the old manifest path; their persistent home volumes remain intact. Seed files larger than 8 MiB are skipped with a warning. A directory or other non-file at the destination is left untouched, with a warning on your terminal even when the container starts detached.

To pick up a host-side change, delete `~/.local/share/devsandbox/<project>/home/.claude.json` before the next launch. On macOS Docker, also delete `~/.claude.json` **inside the sandbox**, stop the container, and launch it again through devsandbox, since its named-volume home is separate from the host-side copy. devsandbox refreshes the setup manifest before restarting a kept container; a direct `docker start` does not refresh it.

With `[tools.claude] mount_mode = "disabled"`, setup does not copy host configuration or declare container seeds. This does not erase a private copy left by an earlier enabled launch. With `CLAUDE_CONFIG_DIR` set, Claude Code keeps its state under that directory instead and no copy is made.

Inside a herdr pane, a direct `devsandbox claude` launch lets Claude's herdr
integration report its native session to herdr through the filtered proxy, so
herdr can resume it (`claude --resume <id>`) after a restart. Reports are
confined to `~/.claude/projects` (honoring `CLAUDE_CONFIG_DIR`). See
[herdr Terminal Workspace](#herdr-terminal-workspace).

### aider

[aider](https://aider.chat/) works out of the box:

```bash
devsandbox aider

# With proxy monitoring
devsandbox --proxy aider
```

### OpenCode

[OpenCode](https://github.com/opencode-ai/opencode) is detected and supported:

```bash
devsandbox opencode
```

### Pi Coding Agent

[Pi](https://github.com/earendil-works/pi) is fully supported and preinstalled in the default Docker image used by the Docker and krun backends:

```bash
# Run pi in sandbox
devsandbox pi
```

For bwrap, install Pi on the host via mise:

```bash
mise install npm:@earendil-works/pi-coding-agent
```

Configuration directories are mounted with credential protection:

```
~/.pi/agent           → Sandbox (protected: settings + auth credentials)
~/.pi/agent/sessions  → Sandbox (persistent: session history preserved)
```

The `~/.pi/agent` directory (containing `settings.json` and `auth.json`) is
mounted with tmpoverlay so API keys and settings are shielded from sandbox
code. Session history in `~/.pi/agent/sessions` uses a persistent overlay so
conversations survive across sandbox sessions for the same project.

Inside a herdr pane, a direct `devsandbox pi` launch lets Pi's herdr
integration report its agent state and native session to herdr through the
filtered proxy. Reports are confined to `~/.pi/agent/sessions` (honoring
`PI_CODING_AGENT_DIR`), so a report naming any other path - `auth.json`
included - is denied. See [herdr Terminal Workspace](#herdr-terminal-workspace).

### Codex CLI

[Codex](https://github.com/openai/codex) is fully supported:

```bash
devsandbox codex
```

Configuration directories are mounted with credential protection:

```
~/.codex           → Sandbox (protected: config.toml + auth credentials)
~/.codex/sessions  → Sandbox (persistent: recorded sessions preserved)
```

The Codex home is mounted with tmpoverlay so `auth.json` and `config.toml` are
shielded from sandbox code, while `~/.codex/sessions` uses a persistent overlay
so `codex resume <id>` can find a session recorded in an earlier sandbox run.
Both honor `CODEX_HOME`, whose host value is passed through so codex resolves
the same path inside.

Inside a herdr pane, a direct `devsandbox codex` launch lets Codex's herdr
integration report its native session to herdr through the filtered proxy, so
herdr can resume it (`codex resume <id>`) after a restart. See
[herdr Terminal Workspace](#herdr-terminal-workspace).

### GitHub Copilot

Two products share the name, and devsandbox mounts both:

- The **standalone Copilot CLI** (`npm install -g @github/copilot`, invoked as `copilot`) keeps its config, MCP servers, sessions and auth under `~/.copilot`. That directory is mounted read-write and **persistent**, so a sandboxed `copilot` runs authenticated and `copilot --resume` / `--continue` finds sessions from an earlier run. It is one of the agents the [shell wrappers](#shell-wrappers-run-agents-sandboxed-by-default) wrap.
- The older **`gh copilot` extension** uses `~/.config/github-copilot` and `~/.cache/github-copilot`, mounted as config and cache. It also works inside editors (Neovim, VS Code) running in the sandbox.

### Google Antigravity CLI

The [Antigravity CLI](https://antigravity.google/docs/cli/) (`agy`) is supported:

```bash
devsandbox agy
```

Install it on the host with `curl -fsSL https://antigravity.google/cli/install.sh | bash`. Its directories are mounted like this:

```
~/.gemini/antigravity-cli                → Sandbox (persistent: OAuth token, settings, conversations)
~/.gemini/config                         → Sandbox (protected: MCP servers, hooks, plugins)
~/.gemini/GEMINI.md, AGENTS.md, skills/  → Sandbox (protected)
```

- **Log in once per project.** On a desktop host, agy keeps its OAuth token in the keyring over D-Bus, which the sandbox cannot reach, so the first `devsandbox agy` in a project asks you to log in. Inside the sandbox agy writes the token to `~/.gemini/antigravity-cli/antigravity-oauth-token` instead. That directory is a persistent overlay, so the login survives later sandbox sessions of the same project. Writes stay in the sandbox and never reach the host directory or keyring. The keyring is not forwarded, because the D-Bus proxy cannot limit access to one item.
- **Resume.** Conversations and the map behind `agy -c` persist, so `agy -c` / `--continue` and `agy --resume <id>` find conversations from an earlier run. herdr cannot restore agy sessions.
- **The Antigravity IDE directory `~/.gemini/antigravity` is not mounted.** It holds the IDE's conversations and the MCP OAuth tokens, so MCP servers that use OAuth are not authenticated inside the sandbox. `~/.gemini/config` is shared with the IDE, so it is mounted with tmpoverlay: the sandbox cannot add an MCP server or hook that the host IDE then loads.
- **Self-update is disabled** with `AGY_CLI_DISABLE_AUTO_UPDATE=true`. Update agy on the host with `agy update`.
- agy has its own terminal sandbox, which needs unprivileged user namespaces. Where it cannot start, agy runs commands without it and asks for approval. devsandbox stays the isolation boundary in both cases.

`agy` is one of the agents the [shell wrappers](#shell-wrappers-run-agents-sandboxed-by-default) wrap.

#### Use a separate profile

agy has no environment variable that moves its configuration directory. To give a sandbox a different profile, for example a work account, name a host directory with `gemini_dir`. devsandbox then mounts that directory at `~/.gemini` inside the sandbox, with the same overlay modes as above:

```toml
[tools.agy]
gemini_dir = "~/my-work-profile/.config/gemini"
```

- The value must be an absolute path or start with `~/`, and the directory must exist. If it cannot be used, devsandbox mounts **nothing** at `~/.gemini` and shows a warning at launch. It never falls back to your own `~/.gemini`, so a work sandbox cannot silently run on your personal account.
- Set it in a project's `.devsandbox.toml` to give only that project the profile, or in the global config to use it everywhere.
- The persistent overlay belongs to `~/.gemini/antigravity-cli` in the sandbox, not to the host directory behind it. If you change `gemini_dir` for a project that already ran agy, that project's sandbox keeps the login and settings it saved earlier. To start clean on the new profile, run `devsandbox --rm true` once in the project while no other session of it is running. This removes all of that project's sandbox state, not only agy's.

### Other AI Tools

Any CLI-based AI tool works in the sandbox. This includes Continue, Cline, and similar tools. If the tool runs as a CLI process, wrap it with `devsandbox`.

## rtk CLI Proxy

[rtk](https://github.com/rtk-ai/rtk) filters command output before it reaches an agent's context. It is usually installed as a
Claude Code hook, so it runs on almost every command the agent issues inside the sandbox and needs both its configuration and
its tracking database to be present.

rtk resolves its directories through XDG. devsandbox points `XDG_CONFIG_HOME` and `XDG_DATA_HOME` at `$HOME/.config` and
`$HOME/.local/share`, with `$HOME` being the host home path, so the host directories below are the same paths rtk resolves
inside the sandbox:

```
~/.config/rtk      → Sandbox (tmpoverlay - writes discarded)
~/.local/share/rtk → Sandbox (persistent overlay - writes kept per sandbox)
```

| Path | Contents |
| ------ | ---------- |
| `~/.config/rtk/config.toml` | Tracking, display, tee, telemetry and hook settings |
| `~/.config/rtk/filters.toml`, `~/.config/rtk/filters/*.toml` | Global output filters |
| `~/.local/share/rtk/history.db` | SQLite tracking database behind `rtk gain` |
| `~/.local/share/rtk/trusted_filters.json` | Trust store for project-local filters |
| `~/.local/share/rtk/tee/`, `hook-audit.log` | Tee'd command output and hook rewrite audit log |

Configuration is mounted with the default `tmpoverlay`, so your filters and `config.toml` are visible but `rtk config --create`
inside the sandbox cannot rewrite them. The data directory gets a persistent overlay: savings recorded in the sandbox accumulate
across runs of that sandbox, while the host's `history.db` is never modified.

A project's own `.rtk/filters.toml` lives in the project directory and is writable as usual. `rtk trust` marks it trusted inside
the sandbox only - the host trust store is untouched.

`rtk discover`, `rtk session` and `rtk learn` read Claude Code history from `~/.claude/projects`, which the `claude` tool already
mounts.

## Git

Git access is configurable via `[tools.git]` in `~/.config/devsandbox/config.toml`:

```toml
[tools.git]
mode = "readonly"  # "readonly" (default), "readwrite", or "disabled"
```

### Modes

#### readonly (default)

Maximum isolation - `.git` directory is mounted read-only:

- View history, diff, log, status
- Branch operations (local only)
- Sanitized `~/.gitconfig`: your resolved identity and global ignore/attributes rules
  ([what the safe copy carries](configuration.md#what-the-safe-copy-carries))
- The project's `.git/config` without its credentials
  ([what is removed](configuration.md#credentials-in-the-project-config))
- **No commits** (`.git` is read-only)
- **No SSH access**
- **No GPG signing**
- **No credential helpers**

This is the safest mode for running untrusted code that needs to read repository data.

#### readwrite

Full git access for trusted projects:

- All git operations including commits
- Your `~/.gitconfig` mounted verbatim, plus the files it references (see below)
- SSH keys (read-only access to `~/.ssh`)
- GPG signing (read-only access to `~/.gnupg`)
- Git credentials (read-only access to `~/.git-credentials`)
- SSH agent forwarding (`SSH_AUTH_SOCK`)

```toml
[tools.git]
mode = "readwrite"
```

**Security note:** SSH and GPG directories are mounted read-only to protect private keys.

##### Files the host config references

`readwrite` mounts your `~/.gitconfig` unchanged, so every path in it arrives inside the sandbox spelled
exactly as the host wrote it. Those paths used to name host files nothing mounted, and git ignores a missing
`core.excludesFile`, a missing `core.attributesFile` and a missing `[include]` target with exit 0 and no
warning - so the settings behind them simply did not apply, with nothing on screen to say so. devsandbox now
mounts the files the config names, so they resolve:

- the files `core.excludesFile` and `core.attributesFile` name, or git's own defaults at
  `~/.config/git/ignore` and `~/.config/git/attributes` when those keys are unset (read from
  `$XDG_CONFIG_HOME/git/` when that variable is set on your host)
- every `[include]` and matching `[includeIf "gitdir:..."]` target that contributed a setting, together with
  the config files that declare them - `~/.config/git/config` (spelled `$XDG_CONFIG_HOME/git/config` when that
  variable is set on your host) included, which is the only global config a host that keeps its identity
  solely there has

Nothing is rewritten. The config keeps its own values, and each file is mounted where its value points inside
the sandbox. The mounts follow the same policy `~/.gitconfig` itself gets, which under the default `split`
[overlay mode](configuration.md#overlay-settings) means **read-only** for a single file: `split` asks for an
overlay, and overlays need a directory, so a file falls back to a read-only bind on every backend. Under
`split`, writes never reach the host - but they do not silently vanish either, they fail. `git config --global`
inside the sandbox therefore errors with `Device or resource busy` once any global config file is mounted,
exactly as it already did for a host with a `~/.gitconfig`. Set the identity per command
(`git -c user.email=...`) or per repository (`git config --local`), which writes into the project's own
`.git/config`.

Setting `mount_mode = "readwrite"` on `[tools.git]`, or a global `[overlay] default = "readwrite"`, makes the
**ignore and attributes files** writable binds at their host paths - so a write from inside the sandbox edits
the real file, the same caveat that already applies to `~/.ssh` and `~/.gnupg` in this mode.

The config files themselves are the exception, and stay read-only under every mount mode: `~/.gitconfig`,
`~/.config/git/config`, and every `[include]` target. devsandbox resolves those to decide which host files to
mount, so a config the sandbox could write between launches would be a config the sandbox could use to name
any host file for the next one.

If your global config lives only at `~/.config/git/config` with no `~/.gitconfig`, this is a change: that file
is now mounted, so `git config --global` writes to it and fails, where before it fell through to creating a
throwaway `~/.gitconfig` inside the sandbox. In exchange the identity in it now actually applies.

This is new host surface in `readwrite` mode: files outside `~/.gitconfig` are now mounted into the sandbox.
It is marginal next to the `~/.ssh` and `~/.gnupg` this mode already carries, and it reaches only files your
own global git config names, but it is a widening and worth stating. `readonly` and `disabled` are unchanged.

A named file that does not exist on the host is skipped in silence, exactly as the host's own git skips it. A
file the sandbox itself can write - one inside the project directory, the shared `$TMPDIR`, or the sandbox
home - is refused instead of mounted, since the sandbox would otherwise get to choose which host file the next
launch carries in. Both of those are silent, because the alternative to refusing is mounting nothing, which is
what git already does with the value. A value spelled `~user/...` - the form git resolves from the password
database - cannot be resolved by devsandbox: that one *is* reported, because you set it and are getting less
than the config says. Spell it `~/` or absolutely.

##### Conditional includes on Docker and krun

An `[includeIf "gitdir:~/work/"]` condition is evaluated by git *inside* the sandbox, where `~` expands
against the sandbox `$HOME`. The `docker` and `krun` backends mount the sandbox home at `/home/sandboxuser`
while the project keeps its host path, so a condition written with `~` matches on the host and stops matching
in the guest. The include file is mounted, but git never reads it: the identity **falls back to whatever the
outer config sets**, and commits land with the wrong `user.email` - in the one mode where commits land at all.

Spell such a condition with an absolute path (`gitdir:/home/you/work/`) to keep it matching, or use the
`bwrap` backend, which mounts the sandbox home at the host home path and is unaffected.

Two narrower spellings hit the same `$HOME`-differs-per-backend limit, and `bwrap` is unaffected by both:

- **The same file included twice under two spellings.** `path = ~/inc.gitconfig` and
  `path = /home/you/inc.gitconfig` name one host file but two guest paths, and only the first spelling is
  mounted - the two would collide into one mount on `bwrap`, where they are the same path. The second
  inclusion is skipped in the guest, which matters only if a setting between the two includes overrides
  something the included file sets. Use one spelling for one file.
- **A `~/` value that climbs back out of `$HOME`**, such as `core.excludesFile = ~/../shared/ignore`. It is
  mounted at the path it resolves to on the host, while git inside the sandbox resolves it against
  `/home/sandboxuser`. Those still agree whenever the host home and the guest home share a parent - the usual
  Linux `/home/<user>` case, where both land on `/home/shared/ignore` - and diverge only when they do not, as
  with a macOS `/Users/<user>` home, where git then looks somewhere nothing is mounted. Spelling it absolutely
  makes it backend-independent.

#### disabled

No git configuration, but `.git` remains writable:

```toml
[tools.git]
mode = "disabled"
```

Git commands work but without user.name/email (commits require `--author`). Use this if you want to allow commits without exposing any credentials.

## Go

Go is fully supported with isolated caches:

```
GOPATH       → ~/.local/share/devsandbox/<project>/home/go
GOCACHE      → ~/.local/share/devsandbox/<project>/home/.cache/go-build
GOMODCACHE   → ~/.local/share/devsandbox/<project>/home/.cache/go-mod
GOTOOLCHAIN  → local (prevents auto-downloads)
```

### Module Cache

Each project has its own module cache. To share modules across projects, you can symlink the cache directories (outside
the sandbox).

## Node.js / npm

Works normally with mise-installed Node.js:

```bash
devsandbox npm install
devsandbox npm run build
devsandbox npx create-react-app my-app
```

### Global Packages

Global npm packages are installed to the sandbox home:

```
~/.local/share/devsandbox/<project>/home/.npm-global
```

## Python

Works normally with mise-installed Python:

```bash
devsandbox pip install -r requirements.txt
devsandbox python script.py
```

### Virtual Environments

Create venvs inside your project directory:

```bash
devsandbox python -m venv .venv
devsandbox source .venv/bin/activate
```

## Docker

Docker is supported via a socket proxy that provides **read-only access** to the host Docker daemon.

### Configuration

Enable Docker in your project's `.devsandbox.toml`:

```toml
[tools.docker]
enabled = true
```

Or in the global config `~/.config/devsandbox/config.toml`:

```toml
[tools.docker]
enabled = true
socket = "/run/docker.sock"  # Optional: custom socket path
```

### Allowed Operations

The Docker proxy allows:

| Operation Type | Allowed | Examples |
| ---------------- | --------- | ---------- |
| Read operations | ✓ | `docker ps`, `docker images`, `docker inspect` |
| Container logs | ✓ | `docker logs <container>` |
| Container exec | ✓ | `docker exec -it <container> bash` |
| Container attach | ✓ | `docker attach <container>` |
| Create containers | ✗ | `docker run`, `docker create` |
| Delete containers | ✗ | `docker rm`, `docker kill` |
| Modify containers | ✗ | `docker stop`, `docker restart` |
| Build images | ✗ | `docker build` |
| Push images | ✗ | `docker push` |

This allows debugging and inspecting running containers without the ability to modify the Docker environment.

To start containers from inside the sandbox, for example a database for tests, run rootless podman inside it instead; see [Containers inside the sandbox](containers.md).

### Socket Auto-Detection

On **Linux**, the Docker socket defaults to `/run/docker.sock`.

On **macOS**, the socket location varies by Docker runtime. devsandbox probes these paths in order and uses the first one found:

| Priority | Path | Runtime |
| ---------- | ------ | --------- |
| 1 | `~/.docker/run/docker.sock` | Docker Desktop |
| 2 | `/var/run/docker.sock` | OrbStack (symlink) |
| 3 | `~/.colima/default/docker.sock` | Colima |

To override auto-detection, set the socket path explicitly:

```toml
[tools.docker]
enabled = true
socket = "/path/to/docker.sock"
```

### How It Works

1. A Unix socket proxy is created at `$HOME/.run/<pid>/docker.sock` inside the sandbox, where `<pid>` is the devsandbox process that owns the session. Every session of the project shares `~/.run`, so each one keeps its socket in its own directory, and a second session cannot unlink a live one's socket. The directory lives outside the sandbox home on the host and is mounted read-only.
2. The `DOCKER_HOST` environment variable is set to point to this socket
3. All requests are filtered before being forwarded to the host Docker socket
4. Write operations are blocked with an HTTP 403 error

### Limitations

- **Only Unix socket access is supported** - TCP connections to Docker daemons are not proxied
- Exec/attach sessions allow interactive terminal access to existing containers

### Error Logging

Proxy errors are logged to `~/.local/share/devsandbox/<project>/logs/internal/tools-errors.log`, which is
rotated at 8 MiB with three files kept.

### Checking Docker Status

```bash
devsandbox tools check docker
```

Example output:

```
✓ docker
    ✓ /run/docker.sock
    mode: enabled (read-only + exec)
```

## Shared temp directory

Some tools have to hand files to a helper that runs **on the host**. The `revdiff` overlay launcher is the built-in example: it writes a sentinel and an output file, then asks kitty or herdr to run a viewer on the host that reads them back.

For that, devsandbox mounts one directory read-write at an **identical path on both sides**:

```
~/.cache/devsandbox/tmp/<session>
```

The path has to be the same string in both mount namespaces, because the host-side helper receives it as literal text. It is created only when an installed tool needs it - today that means only when the `revdiff` binary is on PATH.

**Files that a launch makes the host write must be directly in this directory.** A revdiff launch names three such files: the completion file, the error capture and the annotations file (`--output`). devsandbox denies the launch if one of them is outside this directory or in a subdirectory of it. Without this rule, sandboxed code could make the host overwrite a file that you own. The revdiff launcher puts these files in `$TMPDIR`, which is this directory, so there is nothing for you to do unless you change `$TMPDIR` inside the sandbox.

### It is also `$TMPDIR`

The launchers that need this directory are third-party shell scripts that resolve their scratch base as `${TMPDIR:-/tmp}` and offer no other hook, so `$TMPDIR` is pointed at it for every sandboxed process. That has a consequence worth knowing: **every** temporary file in the sandbox lands there, not just the handful of IPC files. Without the directory, `$TMPDIR` is unset and temporary files go to `/tmp`, which the sandbox mounts as a fresh tmpfs - private and discarded at exit.

So while it is active, temporary files are:

- **visible to the host**, at the same path, and writable from both sides;
- **on disk**, not in RAM;
- **persistent** across sandbox restarts unless something removes them.

Nothing else in the sandbox home behaves this way: the rest is an overlay whose writes never reach the host.

### Cleanup

Left alone, the directory grows without bound - build caches, test scratch trees and agent scratchpads accumulate on disk forever. devsandbox reclaims it at launch:

| Situation | What happens |
| --- | --- |
| No other devsandbox session is using this project | The directory is emptied, restoring the lifetime you would expect of `$TMPDIR`. |
| Another session for the same project is live | Its files may be in use, so only entries with nothing modified in the last 7 days are removed. |

A directory belonging to a different project is never touched, and the previous location (`~/.cache/devsandbox/revdiff-ipc/`) is reclaimed the first time the project launches.

Removing the sandbox removes the directory with it: `--rm`, `devsandbox sandboxes prune` and `devsandbox scratchpad rm` all delete it alongside the sandbox state. A directory with a recorded owner whose sandbox is already gone is reclaimed by `devsandbox sandboxes prune` once nothing in it has changed for 7 days, under the previous location as well.

Ownership records live outside the sandbox under `$XDG_STATE_HOME/devsandbox/shared-tmp-owners/`, falling back to `~/.local/state/devsandbox/shared-tmp-owners/`. Launches record the owning sandbox home, and prune backfills records for directories belonging to sandboxes in the current base. These records protect directories under previous `sandbox.base_path` values too. An inaccessible owner base blocks cleanup rather than treating an unmounted volume as deleted. Prune removes an ownership record only after its sandbox and both temporary directories are gone.

Older directories without a known owner are left alone: their hashed names cannot prove which base owns them. A launch or prune against their original base records their ownership. Remove an unattributed directory manually only after confirming that no session uses it.

`prune` also reclaims the directory of a sandbox that still exists, without needing a launch: for each remaining sandbox it removes the entries with nothing modified in the last 7 days. It never empties the directory the way a cold-start launch does, because a prune process does not register as a session and so cannot tell "no other session" from "a session that has not registered yet".

Because the sandbox can write here, nothing the host has to trust may live in this directory - host-owned records go under `$XDG_STATE_HOME/devsandbox/` instead.

## Kitty Terminal

When running inside [kitty](https://sw.kovidgoyal.net/kitty/) with remote control enabled, devsandbox runs a **filtering proxy** for the kitty remote-control socket. The host kitty socket is **not** bind-mounted into the sandbox; only the proxy socket is. Sandboxed code can perform only the kitty operations declared by enabled tools, scoped to windows the sandbox itself opened (ownership tracking).

### Prerequisites

Add to your `~/.config/kitty/kitty.conf`:

```
allow_remote_control socket-only
listen_on unix:/tmp/kitty-{kitty_pid}
```

Restart kitty after changing the config.

### Activation

The proxy starts when all of the following hold:

1. `KITTY_LISTEN_ON` is set on the host.
2. The `kitty` binary is on PATH.
3. At least one enabled tool declares a kitty capability (or `mode = "enforce"` is set).

If no tool declares a capability and `mode = "auto"` (the default), the proxy stays inactive - zero attack surface when nothing needs it. `revdiff` is the built-in consumer: if the `revdiff` binary is on PATH, the proxy activates automatically.

### Configuration

```toml
[tools.kitty]
mode = "auto"                          # "auto" (default), "disabled", "enforce"
extra_capabilities = ["list_owned"]    # additive only; launch_* entries are rejected
```

| Mode | Behavior |
| --- | --- |
| `auto` | Proxy starts iff at least one enabled tool declares a capability. |
| `enforce` | Proxy always starts; with no capabilities declared, every request is denied (useful to verify no tool silently uses kitty). |
| `disabled` | Proxy never starts; `KITTY_LISTEN_ON` is not exposed inside the sandbox. |

### Capabilities

| Capability | Allows |
| --- | --- |
| `launch_overlay` | `kitty @ launch --type=overlay` |
| `launch_window` | `kitty @ launch --type=window` |
| `launch_tab` | `kitty @ launch --type=tab` |
| `launch_os_window` | `kitty @ launch --type=os-window` |
| `close_owned` | `close-window` scoped to windows the sandbox opened |
| `wait_owned` | `wait` scoped to windows the sandbox opened |
| `focus_owned` | `focus-window` scoped to windows the sandbox opened |
| `send_text_owned` | `send-text` scoped to windows the sandbox opened |
| `get_text_owned` | `get-text` scoped to windows the sandbox opened |
| `set_title_owned` | `set-window-title` scoped to windows the sandbox opened |
| `list_owned` | `ls` - response is filtered to owned windows only |

`launch_*` capabilities equal arbitrary host code execution and must be paired with command patterns declared by the tool that requests them. For revdiff, devsandbox accepts only the launch command that the revdiff launcher writes. A launch that you write by hand, such as `kitty @ launch revdiff` or `sh -c 'revdiff --staged'`, is denied.

Command patterns also pin the program to its **resolved absolute path** (`exec.LookPath` plus symlink resolution), not just its basename. Basename matching accepted any path ending in the allowed program name, including one inside a directory the sandbox can write - and the [shared temp directory](#shared-temp-directory) is a write-through bind shared with the host at an identical path, so sandboxed code could plant its own `revdiff` there and have kitty run it on the host. If the binary cannot be resolved, every launch is denied rather than falling back.

There is **no basename fallback left for any pattern.** A pattern that pins no resolved path now requires `argv[0]` to be that exact spelling, which is how the wrapping shell in `sh -c '<tool> ...'` is constrained: a shell has no single resolved path worth pinning, so only `sh` and `/bin/sh` are accepted and the host resolves them itself. The same planted-binary path applied there - `<shared temp>/sh` ends in `sh` and was accepted as the wrapper.

### revdiff arguments

A revdiff overlay that is started from the sandbox runs on your host. devsandbox therefore accepts only the arguments that the revdiff skill passes today (revdiff plugin 0.8.26), and denies a launch that has any other argument. This applies to kitty and to herdr.

| Arguments | Rule |
| --- | --- |
| `--staged`, `--untracked`, `--all-files`, `--word-diff`, `--filter-unreviewed`, `--cross-file-motion`, `--stop-at-annotations`, `--start-at-change`, `--wrap`, `--collapsed` | Accepted. |
| `--description=<text>` | Accepted. |
| `--only=`, `--exclude=`, `--annotations=`, `--description-file=`, `--compare-old=`, `--compare-new=` | A relative path with no `..` part, or an absolute path in the project directory or the [shared temp directory](#shared-temp-directory). |
| `--output=` | A file directly in the shared temp directory. |
| Up to two revisions, such as `main`, `HEAD~3` or `trunk()..@` | Accepted unless the word starts with `/` or has a `..` path part. |
| Anything else | Denied. |

What you should know:

- Write each option as one word: `--only=a`, not `--only a` or `-F a`.
- A value must not start with `"`, and no argument may contain a control character.
- An option that is not in the table denies the launch. This includes display options such as `--blame`, `--line-numbers` and `--include`. Set display options, keybindings and themes in `~/.config/revdiff/` on the host, which the overlay uses, or use the keys in the overlay.
- If `REVDIFF_CONFIG` is set inside the sandbox, unset it there. The launcher changes it into `--config`, which is denied.
- To review a file that is outside the project, such as `~/.claude/plans/a.md`, copy it to `$TMPDIR` in the sandbox and name the copy.
- After an update of the revdiff plugin that passes a new option, launches are denied until a devsandbox release accepts that option.

The path rules for files that revdiff reads are not a strict limit. Through a symlink in the project, or a relative path on kitty, sandboxed code can make the host's revdiff open a file outside the project. That file is shown in the overlay on your terminal, and an error message that returns to the sandbox can contain one line of it. The rule for `--output` does not have this gap.

### The environment prefix

A launch command may carry a `KEY=VAL` prefix ahead of the program, either as `/usr/bin/env 'KEY=VAL' …` or as a leading shell assignment. The revdiff launcher emits one so the overlay inherits the editor from the caller's shell, whose exports the terminal's own process never saw. The same rules apply to the kitty patterns and to the [herdr launch script](#launch-scripts-are-validated-and-relocated), which share one validator.

| Variable | Accepted value |
| --- | --- |
| `EDITOR`, `VISUAL` | A known editor, named either bare or by an absolute path the host's own `PATH` lookup of that name yields, optionally followed by option words that editor is known to treat as a switch. Empty is accepted, and so is a value byte-identical to your own host `EDITOR`/`VISUAL` - both forms subject to the `PATH` rule below. |
| `REVDIFF_EXIT_CODE_ON_ANNOTATIONS` | A short scalar with no path separator. |
| Anything else | Denied. |

The value matters as much as the name: revdiff spawns whatever `EDITOR` names when the user opens a file in the overlay, so an unconstrained value is host code execution regardless of how narrow the key set is.

Two things bound it. The **program has to be an editor** - one devsandbox recognizes, or whatever your own `EDITOR`/`VISUAL` is set to on the host, which is how an editor the built-in list does not carry keeps working. Resolving the name against the host's `PATH` is not enough on its own: the file the editor opens sits in the project tree, which is bind-mounted read-write, so `EDITOR=sh` would make the sandbox's own file the program. And the **path is compared literally** against what the host's lookup yields, never resolved from the value itself - resolving the sandbox's path first would accept a symlink into the [shared temp directory](#shared-temp-directory) pointed at the real editor and repointed before the host runs it.

The **option words are an allowlist keyed on the editor**, not a shape. Editors that detach have to be told to block, so `EDITOR="code --wait"`, `subl -w` and `emacsclient -t` all work - but every editor in the list also has at least one flag that makes its trailing operand a *program* rather than a document: `nvim -u` sources the file as the init vimrc, `vim -S` as a Vim script, `emacs -l` as Elisp, `hx -c` as a config, `kak -e` as a command to run. Since the operand is the file in the project tree, accepting any dash-prefixed word would have reinstated exactly the host execution the editor list exists to deny. The same word means different things to different programs - `-c` is `--create-frame` to emacsclient and an ex command to vim - so it is accepted only for the editors that treat it as a switch. A value that matches your host's own `EDITOR`/`VISUAL` byte for byte is taken whole, flags included: that is the setting the host would have run anyway. Only the flags ride on that match - the program word goes through the `PATH` rule below like any other, since "the setting the host would have run" still names a file by name, and which file that is comes from the same lookup.

Relative paths, values carrying a path argument or shell-significant characters, flags outside that editor's list, and names outside the table are refused rather than interpreted. The `env` program itself is pinned to `/usr/bin/env` or the host's own resolution of `env`, never to a path that merely ends in `/env`.

The host's `PATH` lookup is the anchor for every form - bare name, absolute path, and your own host setting alike - so it is checked in turn: if that lookup lands **inside the project directory or the [shared temp directory](#shared-temp-directory)**, the value is refused whichever way it was written. Both are bind-mounted read-write, so a program found there is one the sandbox wrote - and a project-local bin directory on `PATH` is ordinary (`.venv/bin`, `node_modules/.bin`, a `bin` direnv or mise adds). The same rule applies to `env`, and to the `sh` the kitty launch patterns accept: if the host resolves `sh` inside one of those directories, revdiff's kitty launch patterns are dropped entirely and every launch request is denied, since the argv reaches kitty as the sandbox wrote it.

Where a name is spelled bare, **both halves of the lookup are checked** - the directory entry `PATH` found and the file it points at. A `bin/sh` symlink in your project aimed at the real `/bin/sh` resolves outside every bound, but the file the terminal opens is the link, and the sandbox can repoint it after the check and before the launch. The `revdiff` binary the patterns pin is bounded the same way: an installation the host resolves inside the project directory or the shared temp directory drops the patterns, because the pin would otherwise name a file whose contents the sandbox chooses. A revdiff installed anywhere else - the usual case - is unaffected.

**Both bounds cover both spellings of their directory.** devsandbox learns the project directory as your shell reports it, which keeps a symlink you entered it through, while the mount follows that link to the tree behind it. A project entered as `~/proj-link` is therefore refused for a program `PATH` resolves under `~/proj-link/.venv/bin` *and* for one it resolves under the real path that link points at - both spellings reach the same read-write mount.

If a launch is denied and your editor is an unusual one, export `EDITOR` on the host before starting devsandbox - the deny line in `devsandbox logs` carries the rejected command line, including the assignment.

### Request options

The command line is not the only thing a kitty request carries. `kitty @ launch` accepts around forty further options, and the proxy decodes every one of them: an option it does not model is a **denial**, not a pass-through, because an approved request is forwarded to the host socket byte for byte.

| Option | Treatment |
| --- | --- |
| `--env`, `--copy-env` | Denied. Both set environment variables for a process running on the host, and an agent the sandbox controls picks the program that reads them (`EDITOR`, `LD_PRELOAD`). |
| `--copy-cmdline` | Denied. It discards the command line the pattern allowlist just vetted and runs the source window's instead. |
| `--watcher` | Denied. kitty imports the named Python file into its own process. |
| `--stdin-source` | Denied unless `none`. It pipes another window's screen contents, scrollback or selection into the launched process. |
| `--allow-remote-control`, `--remote-control-password` | Denied. Either one hands the launched process control of kitty outside this proxy. |
| `--cwd` | Only kitty's host-resolved keywords (`current`, `oldest`, `last_reported`, `root`). An explicit path is the one cwd value the sandbox chooses, and it decides which tree the launched program reads. |
| `--match` | Only the host window devsandbox itself runs in (`window_id:$KITTY_WINDOW_ID`, read on the host side). Otherwise the sandbox picks which host tab its window lands in. |
| `--source-window`, `--next-to`, `--add-to-session`, `--os-panel` | Denied. |
| `--hold`, `--hold-after-ssh` | Denied - kitty runs the host user's shell in the window after the launched command exits, which would put a program the allowlist never approved behind an approved launch. |
| `--color` | Only the inline `name=value` form. A spec without `=` is a path kitty opens and parses, so it reads a host file the sandbox names. |
| `--marker`, `--logo` | Denied. A `function` marker spec has kitty run the named Python file (`runpy.run_path`), and both resolve an absolute path verbatim - including one in the temp directory shared read-write with the host. |
| Titles, placement, `--keep-focus` | Allowed - none of them changes what runs or what it can read. |

The owned-scoped commands are decoded the same way. `send-text --all` and `send-text --match-tab` reach past the matched window to every window of the host tab (or every window kitty has), so both are denied even when the `match` selector names an owned id; `send-text --session-id` is denied for the same reason, since a broadcast session is not scoped to owned windows; `ls --output-format session` is denied because its response is not in the shape the owned-id response filter can rewrite; and `ls --all-env-vars` is denied because that filter narrows *which* windows come back, not what each one discloses - an owned window still reports the environment kitty launched it with, which is the host user's. If an `ls` response nevertheless comes back in a shape that filter cannot parse, the sandbox gets a denial rather than the raw reply - the unfiltered body is every OS window, tab, title, working directory, foreground command line and per-window environment on the host.

Two envelope fields are refused before any of that: an **encrypted** request (kitty runs the command inside `encrypted` and ignores the outer name, so the proxy would be approving a command it cannot see) and a **password-authenticated** one.

The option lists come from kitty **0.46.2**. A newer kitty that adds an option denies the launch naming the unknown field, rather than forwarding it unchecked.

### What Gets Mounted

| Resource | Mode | Purpose |
|----------|------|---------|
| Proxy socket (`$HOME/.run/<pid>/kitty.sock`) | read-only mount of a host-only directory | kitty remote-control via the filtering proxy |
| `kitty` binary | read-only | CLI for `kitty @ launch`, `kitty @ ls`, etc. |

The host's real kitty socket is **not** bind-mounted into the sandbox.

### Environment Variables

- `KITTY_LISTEN_ON` - rewritten to `unix:$HOME/.run/<pid>/kitty.sock` inside the sandbox, where `<pid>` is the devsandbox process owning the session. Host value is never exposed.
- `KITTY_WINDOW_ID`, `KITTY_PID` - passed through from host (read-only signals about the host pane).

### Limitations

- Async / streaming kitty commands (`get-text --watcher`, async kittens) are denied in this MVP.
- `remote_control_password` in `kitty.conf` is unsupported - use `allow_remote_control = socket-only` instead.

Run `devsandbox tools check kitty` to confirm the tool is detected and see the active mode.

## herdr Terminal Workspace

When running inside a [herdr](https://herdr.dev) session, devsandbox runs a **filtering proxy** for the herdr control socket. The host socket is **not** bind-mounted into the sandbox; only the proxy socket is. Sandboxed code can perform only the herdr operations declared by enabled tools, scoped to tabs and panes the sandbox itself created.

This is the same model as kitty, and the opposite of zellij: herdr speaks newline-delimited JSON with named methods, which makes real per-method filtering practical.

### Why filtering is necessary

herdr exposes 86 methods. Handing the raw socket to sandboxed code would grant `pane.read` (read any pane's contents, including other terminals), `pane.send_text` and `agent.send` (type into any pane), `worktree.*` (mutate git state), `plugin.*` (load code), and `server.stop`. Only the methods below are reachable through the proxy; everything else is denied.

### Activation

The proxy starts when all of:

1. `HERDR_ENV=1` on the host (that is, devsandbox is running inside a herdr session).
2. The `herdr` binary is on PATH.
3. The host control socket exists (`$HERDR_SOCKET_PATH`, else `~/.config/herdr/herdr.sock`).
4. At least one enabled tool declares a herdr capability, or `mode = "enforce"` is set.

**Behavior change.** Launching a supported agent directly - `devsandbox claude`, `devsandbox pi`, `devsandbox codex` - now satisfies condition 4 on its own, because that launch enables `agent_reporting`. Such a command inside a herdr pane previously started no proxy at all; it now starts one, binds the proxy socket into the sandbox, and prints the usual `herdr proxy active` notice. Since `auto` mode can now reach the socket check for an ordinary agent launch, an unreachable or stale host socket is a warning there rather than a launch failure - the sandbox starts without a proxy. Under `mode = "enforce"`, where the proxy was asked for explicitly, it is still a hard error.

### Configuration

```toml
[tools.herdr]
mode = "auto"
```

| Mode | Behavior |
| ------ | ---------- |
| `auto` (default) | Proxy starts only when some enabled tool declares a capability. |
| `disabled` | Proxy never starts and `HERDR_SOCKET_PATH` is not exported, so the sandboxed CLI cannot reach herdr at all. |
| `enforce` | Proxy always starts; with no capabilities declared, every request is denied (useful to verify no tool silently uses herdr). |

There is deliberately no `extra_capabilities` setting as kitty has: with this few capabilities it would configure nothing, and each grants host-visible effects.

### Capabilities

| Capability | Permits |
| ------------ | --------- |
| `launch_overlay` | `tab.create`, then `pane.send_input` and `tab.close` **scoped to the tab and pane that call returned** |
| `notify` | `notification.show` |
| `agent_reporting` | `pane.report_agent_session`, `pane.report_agent`, `pane.release_agent`, **all confined to this sandbox's own pane and the agent devsandbox launched** |

`ping` is permitted unconditionally, independent of declared capabilities. It is a liveness handshake that observes and mutates nothing, returning only the server's version, protocol number, and feature flags - strictly less than a successful `connect(2)` to the socket already reveals. Without it `herdr status` fails, which is a poor signal for no safety gain. One consequence: under `mode = "enforce"` the proxy answers `ping` and denies everything else.

Ownership is taken from the server's `tab.create` response, never from anything the client claims. `pane.send_input` is generic keystroke injection, so it is additionally restricted to exactly one command plus `Enter`, and the command must match the requesting tool's declared pattern.

A new tab must start inside the project directory. devsandbox resolves symlinks in the requested directory and gives herdr the resolved path. A tab label and a notification title or body with a control character are refused. A newline is a control character.

### Launch scripts are validated and relocated

Unlike kitty, where the launcher passes an inline command, herdr's `pane run` is invoked as `sh <path>` - the payload is a *file*. That file lives in a directory the sandbox can write, yet it executes on the host, outside the sandbox.

The proxy therefore reads the script **once**, validates the bytes against the declared pattern, writes them to a host-only directory (`~/.cache/devsandbox/herdr-scripts/<session>`, mode `0700`, files `0500`, never bind-mounted into the sandbox), and rewrites the request to name that copy. Validation and execution operate on the same immutable bytes, so there is no window in which the sandbox can swap the script after it passes.

The copy carries one addition devsandbox makes itself: a `set -C` line after the shebang. The accepted script ends by writing the launch's exit code into `<sentinel>.tmp` and renaming that over the sentinel, and the sentinel lives in the [shared temp directory](#shared-temp-directory) - which the sandbox can write at the same path the host sees. Without `set -C` a symlink planted at `<sentinel>.tmp` is followed by the host's own shell, so that redirect would truncate whatever the link names and write the exit code into it. Under `set -C` the redirect refuses an existing path instead of following it, and the rename that follows acts on the link rather than its target. The command is also handed to `/bin/sh` by absolute path rather than to whatever `sh` the pane's `PATH` resolves.

The script may also redirect the launched program's stderr into a file (`2>'<path>'`, the last thing on the command line and the only redirect accepted): revdiff 0.8.23 and later capture it there because the overlay closes the moment a fast-failing viewer exits, taking the error text with it. That file is a second path the host opens for writing on sandboxed code's word, so it is confined to the shared temp directory the same way the sentinel is, and `set -C` covers it the same way. One extra step goes with it - the launcher creates the file with `mktemp`, and noclobber refuses to open a path that already exists, so devsandbox unlinks it before the run and lets the redirect create it fresh. That unlink cannot be steered outside the shared directory by a symlinked component in the middle of the path, which a purely textual bound would not catch; such a launch is denied instead.

One consequence is user-visible: the command shown in the herdr pane names the relocated copy, not the original path. Relocated scripts are removed when the sandbox exits.

"Host-only" is checked, not assumed. The relocation directory is refused if it falls inside anything the sandbox can write at the same path - the sandbox home, the [shared temp directory](#shared-temp-directory), or the project directory, which is bind-mounted read-write at the path the host knows it by. A project directory that contains the relocation root (running devsandbox from `~/.cache`, say) therefore starts the session with a warning and **no** relocator, and every script launch is denied for that session; the rest of the herdr capabilities are unaffected. The comparison takes each path under both its literal spelling and the one it resolves to, so a project entered through a symlink is caught as well - devsandbox is told the link's name while the mount binds the tree behind it, and only one of those two names would otherwise ever be compared.

The program named inside the script is pinned to its resolved absolute path, for the same reason described in the kitty section, and any `KEY=VAL` prefix ahead of it is held to the same allowlist - see [The environment prefix](#the-environment-prefix).

### Agent session capture and restore

herdr can remember which agent a pane was running and, after the server restarts, resume that agent by typing its own resume command back into the restored pane (`claude --resume <id>`, `pi --session <id>`, `codex resume <id>`). Both halves need help to work for an agent running inside devsandbox: the report has to cross the filtered proxy, and the resume command has to re-enter the sandbox instead of running the agent on the host.

**What `agent_reporting` permits.** Exactly three methods, all of which only tell herdr *what* the pane is running:

| Method | Sent by | Purpose |
| -------- | --------- | --------- |
| `pane.report_agent_session` | Claude, Pi, Codex | the agent's native session ID and/or transcript path |
| `pane.report_agent` | Pi | the same, plus a status label (`idle`, `working`, `blocked`) |
| `pane.release_agent` | Pi | the agent is exiting |

**What it deliberately does not permit.** No pane reads, no input injection, no host execution, no `pane.clear_agent_authority`. Every report is bound to two anchors derived on the host, never from the report itself: the pane ID herdr gave this devsandbox process (`HERDR_PANE_ID`), and the agent devsandbox was asked to launch. A report naming another pane, or claiming to be another agent, is denied. The session ID is restricted to `[A-Za-z0-9._-]` and capped at 128 bytes - herdr shell-quotes that value and types it into a host pane shell on restore, so it is treated as hostile input rather than trusted to a third-party quoter. The transcript path must be absolute, control-character free, restricted to `[A-Za-z0-9._-]` plus `/`, contain no `..`, and sit inside that agent's own session directory (`~/.claude/projects`, `~/.pi/agent/sessions`, `~/.codex/sessions`), so a report cannot name `auth.json`. The path carries the same charset restriction as the session ID because herdr persists a path-kind session ref exactly as it persists an ID and types either back into a host pane shell on restore - and Pi reports only a path. Confinement bounds where the path points, not what it is named, so a session under a directory whose name falls outside that charset is not captured.

**Activation.** `agent_reporting` is enabled only for a **direct** `devsandbox <agent>` launch inside a herdr pane - both anchors have to exist. Running `devsandbox` to get a shell and then typing `claude` inside it leaves the launched agent unknown, so the capability is never enabled and the in-sandbox integration's report is denied. `devsandbox tools check herdr` reports whether agent reporting is active and, when it is not, which anchor is missing.

**Setting up restore.** Capture alone is not enough: herdr's resume command is compiled into its binary as a bare `claude --resume <id>`, which would run the host agent against a different, host-side session store. herdr delivers that command as typed input to the pane's shell, so the [shell wrappers](#shell-wrappers-run-agents-sandboxed-by-default) intercept it and re-enter the sandbox.

1. Add the activation line to the startup file of **the shell herdr starts panes with**, which is not necessarily your login shell - herdr uses `[terminal] default_shell`, falling back to `$SHELL`. `devsandbox shell-wrappers activate <shell>` prints the definitions for any supported shell, and the line to add is in `devsandbox shell-wrappers --help`.
2. Restart the herdr server so new panes pick up the wrappers.

**What is written on the host.** Launching an agent from a herdr pane records one JSON file per pane under `$XDG_STATE_HOME/devsandbox/herdr-panes/` (`~/.local/state/devsandbox/herdr-panes/` when unset), directory `0700`, files `0600`. Each record names the pane, the agent, the project directory and the sandbox state root that launch used - it is what the restore guard below compares against. The pane ID is hashed into the filename, so an opaque herdr-supplied string never influences a path, and the store lives outside every path mounted into the sandbox, so sandboxed code cannot read or write it. `devsandbox sandboxes prune` removes a record once the sandbox state root it names no longer exists - after a `--rm`, a prune of that sandbox or a `scratchpad rm`. The check runs before that run's own removals, so a record whose sandbox this very prune deletes is reclaimed by the next one. A record whose sandbox still exists is kept however old it is: herdr panes routinely stay open for weeks, and removing the record of a live pane would silently disable the restore guard below. Delete the directory to clear them all.

**Restoring into the right sandbox.** A recorded session is reachable again only from the directory it was launched in: the agent's session store lives in the synthetic home under that launch's sandbox state root, and the agent keys its own sessions by project path. When a resume-shaped command reaches a pane, `run-agent` checks the record before re-entering, and refuses when the current directory would reach neither the same project directory nor the same sandbox state root. Resume-shaped means herdr's own argv (`claude --resume ID`, `pi --session ID`, `codex resume ID`) plus the agent's own equivalents you may type by hand - `claude -c` / `claude --continue` reach the same session store, so the guard sees them too. The error names the directory to change to, or - for a `--worktree` session - the original invocation to re-run. A record that exists but cannot be read fails closed too; a pane with no record at all re-enters normally.

**Rolling it back.** Remove the activation line from your rc file. Delete `~/.local/state/devsandbox/herdr-panes/` to drop the pane records. To stop herdr replaying resume commands at all, set `resume_agents_on_restore = false` under `[session]` in herdr's config. Setting `mode = "disabled"` under `[tools.herdr]` turns off the proxy, and with it capture.

**Session IDs are never logged.** The proxy logs one line per request carrying the method and the reason for the decision. Neither ever includes the session ID, the transcript path, or any part of a rejected value - including for denied reports, where the rejected string is the interesting one.

**Limitations.**

- Capture requires a direct `devsandbox <agent>` launch, as above.
- Interception only works for panes running fish, bash, or zsh. If herdr's `default_shell` is something else, no wrapper runs and herdr types the resume command to the host agent. That fails on functionality, not on isolation: the ID names a session inside the sandbox's overlay that the host agent cannot see, so it errors or starts fresh.
- An agent left out of the activation line's [`--agents`](#shell-wrappers-run-agents-sandboxed-by-default) selection is not wrapped, so herdr types its resume command to the host agent. Same failure mode as an unsupported `default_shell` above, and equally silent - keep `claude`, `pi` and `codex` selected if you rely on restore.
- fish's wrapper lives in `conf.d`, which fish also sources for non-interactive `fish -c`. bash and zsh wrap interactive shells only.
- Sessions launched with `--worktree` **fail closed** on restore, from either directory. Their sandbox state is keyed to the repo root while the session runs in the worktree, so re-entering from the repo root reaches the right state root under the wrong project, and re-entering from the worktree reaches a different state root entirely. Both open a different agent session store, so `run-agent` refuses with a message naming the original invocation to re-run instead.
- A resume typed from any other directory is refused for the same reason, with the directory to change to named in the error.
- `devsandbox --rm` destroys the sandbox state a recorded session lives in. herdr will still have the ID; the resume finds nothing and starts fresh.
- A pane that previously ran an *unsandboxed* agent may carry a herdr-recorded host session ID. Resuming it through the wrapper looks for that ID inside the sandbox, does not find it, and starts a fresh session.

### What Gets Mounted

| Resource | Mode | Purpose |
| ---------- | ------ | --------- |
| Proxy socket (`$HOME/.run/<pid>/herdr.sock`) | read-only mount of a host-only directory | herdr control via the filtering proxy |
| Proxy socket, second path (`$HOME/.config/herdr/herdr.sock`) | read-write bind mount | the path herdr's client derives on its own, for subcommands that ignore `HERDR_SOCKET_PATH` |
| `herdr` binary | read-only | CLI for `herdr tab create`, `herdr pane run`, etc. Skipped when the binary already sits under a mounted directory, as mise installs do. |

The host's real herdr socket is **not** bind-mounted into the sandbox, and neither is the script relocation directory.

### How the proxy socket reaches the sandbox

On Linux with bwrap or Docker, the proxy socket is bind-mounted into the sandbox and `HERDR_SOCKET_PATH` points at it. That does not work on macOS, where the Docker backend keeps the sandbox home in a named volume and a unix socket bind-mounted into it accepts no connections. There devsandbox runs a **socket relay** instead:

- Once the container is ready and before the workload starts, devsandbox runs `devsandbox-shim socket-relay` inside the container as the sandbox user, with stdin and stdout attached to the devsandbox process on the host. The guest end listens on `$HERDR_SOCKET_PATH` and on `~/.config/herdr/herdr.sock`; every connection it accepts is multiplexed over that pipe, and the host end connects it to the proxy socket - the same filter, the same capabilities, the same scoping. The kitty proxy socket goes through the same relay.
- Nothing listens on the host for it. The pipe belongs to the `docker exec` devsandbox started, so no other process on the host, and no other sandbox, can reach the relay. The host end answers only the socket names it registered itself, caps the streams open at once, closes a stream whose client stops reading rather than stalling the rest, and ends the relay on a malformed frame rather than skipping it.
- The relay ends with the session: closing the pipe removes the guest sockets and their per-session directory. A relay that dies mid-session is announced on the terminal, since every request to those sockets would otherwise hang.
- A transcript path the agent reports from inside the container is spelled against `/home/sandboxuser`. The filter translates it to the host spelling to check it against the launched agent's session directory, and forwards the report as sent: herdr keeps the reference without reading the file, and on restore types it back into a new sandbox, where only the container spelling exists. The same applies on Linux Docker.

The relay lives in the image, so after upgrading devsandbox the image has to carry the matching shim: `docker pull ghcr.io/zekker6/devsandbox:latest`, `devsandbox image build`, then remove the kept container so it is recreated. With an older image a launch in `auto` mode still proceeds, with a warning that names these steps and that the herdr socket is unreachable from the sandbox; under `mode = "enforce"`, where the proxy was asked for by name, a relay that cannot start fails the launch. The relay needs a kept container (`keep_container = true`, the default): an ephemeral `docker run --rm` session cannot be exec'd into, and such a launch warns that the sockets are unreachable for that run.

The krun backend shares its mounts over virtio-fs and has the same problem. It has no relay yet, so herdr and kitty remain unreachable from a krun sandbox.

The second socket path exists because a few subcommands bypass the environment variable. `herdr session list` connects directly to `<config dir>/herdr.sock` and reports the session `stopped` when that fails - which it always did in the sandbox, since the host socket is never mounted. That probe is `connect(2)` only, with no protocol traffic, so pointing it at the proxy makes the status correct without any request crossing the filter. It is the same filtered socket under a second name, so it grants no additional reach.

### Environment Variables

- `HERDR_SOCKET_PATH` - set to `$HOME/.run/<pid>/herdr.sock` inside the sandbox, and only while the proxy is running. The host value is never exposed.
- `HERDR_ENV`, `HERDR_SESSION`, `HERDR_WORKSPACE_ID`, `HERDR_TAB_ID`, `HERDR_PANE_ID` - passed through from the host as read-only signals about the calling pane. `HERDR_WORKSPACE_ID` matters: launchers read it from the environment rather than querying the API, which is why no read-only introspection capability is needed.

### Limitations

- Streaming methods (`events.subscribe`, `events.wait`, `pane.wait_for_output`) are denied in this iteration.
- Read-only introspection (`pane.list`, `tab.list`, `pane.current`, `session.snapshot`) is denied; nothing needs it yet. Commands built on them fail with a `forbidden` error rather than degrading quietly.
- Verified against herdr v0.7.4 (protocol 16). A protocol bump can change parameter shapes the filter validates; the failure mode is denial, not bypass.

Run `devsandbox tools check herdr` to confirm the tool is detected and see the active mode and capabilities.

## herdr-core (hc) Terminal Runtime

When devsandbox starts in a [herdr-core](https://herdr.dev) terminal - the terminals the Herdr desktop app shows, driven by the `hc` CLI - it can run a **filtering proxy** for the herdr-core socket. The host socket is **not** bind-mounted into the sandbox; only the proxy socket is. Sandboxed code can do one thing through it: start a command **you listed** in a new terminal and follow that terminal until it ends.

Nothing is listed by default, so the proxy is off until you configure it.

This is a different program from the [herdr terminal workspace](#herdr-terminal-workspace) above, with a different socket and protocol. A herdr-core terminal sets `HC_TERMINAL_ID` and does not set `HERDR_ENV`, so the herdr proxy does not start there.

### Why filtering is necessary

herdr-core runs any program on the host (`terminal.run`, `machine.exec`), reads any terminal's screen (`terminal.read`), types into any terminal (`terminal.send`, `terminal.keys`), reads and writes host files (`file.*`), and reaches other machines over SSH (`machine.*`). None of that is reachable through the proxy.

### Configuration

```toml
# ~/.config/devsandbox/config.toml
[tools.hc]
commands = [
  "/home/you/.local/libexec/devsandbox-review plan <file> <output>",
  "/home/you/.local/libexec/devsandbox-review diff <ref>",
]
```

Each entry is one command: words separated by whitespace. The first word is the absolute path of a program on the host. Each later word is one of:

- a **fixed word**, which the launch must repeat exactly;
- a **placeholder** written `<name>`, which stands for exactly one argument that the sandbox chooses. The name is for you; it has no effect.

A launch must match an entry word for word: the same program, the same number of arguments, the same fixed words in the same places. An entry with no arguments permits a launch with no arguments, and nothing more. To permit two shapes of the same program, list both.

A placeholder value can be any text up to 4096 bytes without control characters, including an empty string, text with spaces, and text that starts with `-`. There is no quoting in an entry, so a word cannot contain a space, and a placeholder is always a whole word: `--file=<path>` is refused, write `--file <path>`.

**`commands` is a host-level setting.** It is read from the global config and its includes. A `commands` key in a project `.devsandbox.toml` is ignored with a warning, because the sandbox can write that file.

An entry is ignored, with a warning that names it, when:

- it cannot be read as a command (see above);
- its program is not a clean absolute path, or does not name an executable file;
- the program is in a directory the sandbox can write at the same path: the project directory or the [shared temp directory](#shared-temp-directory). An entry that is a symlink to such a file is refused too.

A file inside your home directory is safe in this sense: the sandbox sees an overlay of the home, and what it writes there does not reach the host.

### Activation

The proxy starts when all of:

1. `commands` holds an entry that was not ignored.
2. `HC_TERMINAL_ID` is set on the host (that is, devsandbox runs in a herdr-core terminal).
3. The `hc` binary is on PATH.
4. The host socket exists (`$HC_SOCKET`, else `$XDG_RUNTIME_DIR/herdr-core/<session>.sock`, where the session is `$HC_SESSION` or `default`). A socket path set only in herdr-core's `config.toml` is not read; export `HC_SOCKET` in that case.

When commands are listed and the host socket is not reachable, the sandbox starts without the proxy and a warning says so.

### Permitted requests

Every method not listed here is denied.

| Method | Permitted when |
| -------- | ---------------- |
| `terminal.run` | The command matches a `commands` entry word for word. See below for the options. |
| `terminal.get` | The terminal is the sandbox's own, or one this session launched. |
| `terminal.wait` | The terminal is one this session launched. Waiting on output or on children is denied, because both reach beyond that terminal. |
| `terminal.kill`, `terminal.rm` | The terminal is one this session launched. |

**The program is matched as a path, not as a name.** `review`, `/usr/bin/env /path/to/review` and `/path/to/../to/review` do not match an entry `/path/to/review`. herdr-core executes the command directly, with no shell, so an argument cannot become a second command.

**The caller is pinned.** Every request must name the host's `HC_TERMINAL_ID` as its caller. A new terminal is always a child of that terminal and ends with it: `no_parent`, `outlive_parent`, `keep` and a different `parent` are denied.

**Everything else about the launch is fixed.** A shell line (`hc run "a && b"`), an environment override, another machine (`--on`), `wait`, `display`, `size` and labels are denied. The working directory must be inside the project directory; devsandbox resolves symlinks in it and gives herdr-core the resolved path. Because the hc CLI sends its whole option set on every call, an option added by a newer herdr-core is denied, naming itself, until devsandbox knows it; the list is pinned to herdr-core 0.1.23.

**"Launched by this session" is decided by herdr-core's own record**, read each time a request names a terminal: the terminal must be a child of the sandbox's terminal and must be running a command that matches a `commands` entry. A terminal name or an address taken from the request proves nothing on its own, and the request is forwarded with the address herdr-core reported.

**Requests are rebuilt, not forwarded.** The proxy sends herdr-core a request built from the fields it checked, so a field the proxy does not know cannot reach herdr-core.

### Writing a wrapper

The proxy decides *which program* runs and *how many arguments* it gets. What the program does with each placeholder value is the wrapper's job, and those values come from the sandbox. A wrapper that passes them to `sh -c` or `eval`, or forwards them unchecked to a program with a "run this" flag, gives back everything the list removed.

- Use an absolute path for every program the wrapper runs, or set `PATH` at the top. The terminal inherits herdr-core's `PATH`, which can hold a directory inside a project.
- The wrapper starts in a working directory inside the project, which the sandbox writes. Do not source or execute anything relative to it.
- The sandbox cannot set the environment. Take every input from the arguments and validate each one: check a path against the directory it has to be in, and put `--` before a value you pass to another program, because a value can start with `-`.
- Any path the wrapper reads or writes on the sandbox's word is a host path. Exchange files through the [shared temp directory](#shared-temp-directory), which both sides see at the same path, and treat its contents as untrusted.

From the sandbox, the launcher then runs:

```bash
t=$(hc run --bg --no-notify --json --cwd "$PWD" -- /home/you/.local/libexec/devsandbox-review plan "$FILE" "$OUTPUT" | jq -r .address)
hc wait "$t"     # returns when the program ends, or after the wait's own timeout
hc rm "$t"
```

A launcher with no herdr-core branch fails with "no overlay terminal available" in such a terminal, in the sandbox and outside it; devsandbox cannot change that.

### What Gets Mounted

| Resource | Mode | Purpose |
| ---------- | ------ | --------- |
| Proxy socket (`$HOME/.run/<pid>/hc.sock`) | read-only mount of a host-only directory | herdr-core access via the filtering proxy |
| `hc` binary | read-only | Skipped when the binary already sits under a mounted directory. |

The host's herdr-core socket is **not** bind-mounted into the sandbox. On macOS Docker the proxy socket reaches the sandbox through the same [socket relay](#how-the-proxy-socket-reaches-the-sandbox) as herdr and kitty.

### Environment Variables

- `HC_SOCKET` - set to `$HOME/.run/<pid>/hc.sock` inside the sandbox, and only while the proxy is running. The host value is never exposed.
- `HC_TERMINAL_ID` - passed through from the host while the proxy is running.

### Limitations

- A launched terminal carries no `herdr.space` label, so the Herdr window does not open a tab for it on its own. It is listed under the terminal that started it.
- Without the proxy, `hc` in the sandbox finds no socket and starts a private herdr-core there, which shows nothing in the Herdr window.
- `hello`, and with it the framed connection `terminal.attach` needs, is denied. So is every streaming method.
- Verified against herdr-core 0.1.23 (protocol generation 1). A newer release that changes a request the filter validates is denied, not passed through.

Run `devsandbox tools check hc` to see the listed commands and whether each one is usable.

## Zellij Terminal Multiplexer

When running inside a [zellij](https://zellij.dev/) session, devsandbox can forward the session socket and `ZELLIJ*` env vars into the sandbox so `zellij run`, `zellij action`, etc. attach to the host multiplexer.

**Disabled by default.** Unlike kitty, the zellij socket has no capability filtering - exposing it gives sandboxed code unrestricted control over the host multiplexer (execute commands in any pane, read pane contents, swap layouts). Opt in only if you trust the workload.

### Configuration

```toml
[tools.zellij]
enabled = true
```

### Activation

When `enabled = true`, the tool activates if all of:

1. `ZELLIJ` env var is set on the host.
2. The `zellij` binary is on PATH.
3. A zellij socket directory exists (`$ZELLIJ_SOCKET_DIR`, `$XDG_RUNTIME_DIR/zellij/`, or `/tmp/zellij-<uid>/`).

### What Gets Mounted

| Resource | Mode | Purpose |
|----------|------|---------|
| Zellij socket directory | read-write bind mount | IPC socket for `zellij` CLI commands |
| `zellij` binary | read-only | CLI for `zellij run`, `zellij action`, etc. |

### Environment Variables

`ZELLIJ`, `ZELLIJ_SESSION_NAME`, `ZELLIJ_PANE_ID` are forwarded from the host.

Run `devsandbox tools check zellij` to confirm the tool is detected and see the active state.

## XDG Desktop Portal (Linux only)

Sandboxed applications can send desktop notifications to the host via [XDG Desktop Portal](https://flatpak.github.io/xdg-desktop-portal/). This uses `xdg-dbus-proxy` to expose only the notification portal interface - no other D-Bus access is granted.

### Requirements

- `xdg-dbus-proxy` binary installed on the host
- `xdg-desktop-portal` running with a backend (e.g., `xdg-desktop-portal-gtk`, `xdg-desktop-portal-kde`)
- A D-Bus session bus available (`DBUS_SESSION_BUS_ADDRESS` set)

```bash
# Arch Linux
sudo pacman -S xdg-dbus-proxy xdg-desktop-portal xdg-desktop-portal-gtk

# Debian/Ubuntu
sudo apt install xdg-dbus-proxy xdg-desktop-portal xdg-desktop-portal-gtk

# Fedora
sudo dnf install xdg-dbus-proxy xdg-desktop-portal xdg-desktop-portal-gtk
```

### Configuration

Notifications are enabled by default when the requirements are met. To disable:

```toml
[tools.portal]
notifications = false
```

### How It Works

1. `xdg-dbus-proxy` starts as a background process, creating a filtered D-Bus socket
2. Only notification requests are allowed through. Sandboxed code cannot use the other portal features, such as opening a URL in your browser, screenshots, screen recording and file dialogs. One effect: a GUI program in the sandbox cannot read your desktop color scheme through the portal
3. The proxy socket is bind-mounted into the sandbox at `$XDG_RUNTIME_DIR/.dbus-proxy/bus`
4. `DBUS_SESSION_BUS_ADDRESS` inside the sandbox points to the proxy socket
5. A `.flatpak-info` file is created so that programs such as `notify-send` use the portal

The proxy is started before the sandbox launches and stopped when the sandbox exits. Each session runs its own proxy with its own socket on the host, so starting or exiting a second session for the same project leaves a running session's notifications working.

### Checking Portal Status

```bash
devsandbox tools check portal
```

Example output:

```
✓ portal (/usr/bin/xdg-dbus-proxy)
    ✓ /run/user/1000/bus
    notifications: enabled
```

### Limitations

- Linux only (bwrap backend) - not available on macOS Docker backend
- Only the notification portal is currently supported
- The host must have a running D-Bus session bus with a unix socket

## Adding Custom Tools

To make additional tools available:

1. **Install via mise** (recommended):

   ```bash
   mise install mytool@version
   ```

2. **System tools** - Tools in `/usr/bin`, `/usr/local/bin` are available

3. **Project-local tools** - Place executables in your project directory

## See Also

- [Sandboxing](sandboxing.md) - how isolation works, overlay filesystem for writable tools
- [Sandboxing: Overlay Filesystem](sandboxing.md#overlay-filesystem) - allow mise to install tools inside the sandbox
- [Configuration: Tool Settings](configuration.md#tool-specific-configuration) - git, mise, and Docker config options
- [Use Cases: AI Coding Assistants](use-cases.md#ai-coding-assistants) - workflows for Claude Code and Copilot
- [Use Cases: Development Workflows](use-cases.md#development-workflows) - language-specific examples

[Back to docs index](index.md) | [Back to README](https://github.com/zekker6/devsandbox/blob/main/README.md)
