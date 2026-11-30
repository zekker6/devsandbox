# Use Cases

Workflows, shell setup, aliases, and practical examples for devsandbox.

## AI Coding Assistants

### Claude Code

Run Claude Code with reduced risk:

```bash
# Basic usage
devsandbox claude

# Skip permission prompts (runs autonomously)
devsandbox claude --dangerously-skip-permissions

# With proxy mode for traffic inspection
devsandbox --proxy claude --dangerously-skip-permissions
```

`--dangerously-skip-permissions` is a Claude Code flag - safe inside the sandbox because devsandbox provides the security boundary. See [Tools: Claude Code](tools.md#claude-code) for details.

See [Security Model](sandboxing.md#security-model) for full details on what's accessible inside the sandbox.

#### Running Claude Code Autonomously

A complete workflow for autonomous AI coding with monitoring:

```bash
# 1. Basic sandboxed run
devsandbox claude --dangerously-skip-permissions

# 2. Enable git readwrite mode for Claude to commit
# In ~/.config/devsandbox/config.toml or .devsandbox.toml:
#   [tools.git]
#   mode = "readwrite"

# 3. Set up GitHub credential injection (token stays on host)
# In ~/.config/devsandbox/config.toml:
#   [proxy]
#   enabled = true
#   [proxy.credentials.github]
#   enabled = true

# 4. Run with proxy monitoring
devsandbox --proxy claude --dangerously-skip-permissions

# 5. In another terminal, watch traffic in real-time
devsandbox logs proxy -f

# 6. Restrict network access to known domains
devsandbox --proxy --filter-default=block \
  --allow-domain="api.anthropic.com" \
  --allow-domain="*.github.com" \
  --allow-domain="registry.npmjs.org" \
  claude --dangerously-skip-permissions

# 7. Post-session audit
devsandbox logs proxy --stats
devsandbox logs proxy --errors
```

See [Configuration: Complete Example](configuration.md#complete-example) for a full config file.

### aider

```bash
# Run aider in sandbox
devsandbox aider

# With proxy monitoring
devsandbox --proxy aider
```

### OpenCode

```bash
# Run opencode in sandbox
devsandbox opencode
```

### GitHub Copilot

Copilot works inside editors running in the sandbox:

nvim and gh are not baked into the default image. Install them with `mise install neovim gh` inside the sandbox, or add
them in a derived Dockerfile (`FROM ghcr.io/zekker6/devsandbox`) pointed at by `sandbox.docker.dockerfile`. To bake them
into the base image instead, build it from a checkout of this repository - `devsandbox image build` takes no flags, so
call `docker build` directly, from the repository root so the build context includes `go.mod` and `cmd/`:

```bash
docker build --build-arg INSTALL_NVIM=true --build-arg INSTALL_GH=true \
  -t devsandbox:local -f docker/Dockerfile .
```

Then point `sandbox.docker.dockerfile` at a one-line Dockerfile containing `FROM devsandbox:local`. Tag the build
locally rather than as `ghcr.io/zekker6/devsandbox:latest`, which would shadow every later pull of the upstream image.

```bash
# Run Neovim with Copilot
devsandbox nvim

# VS Code (if installed via mise or system)
devsandbox code .
```

### Other AI Tools

Any CLI-based AI coding tool works in the sandbox. Electron-based desktop apps (Cursor, VS Code) may require the Docker backend with additional configuration.

## Databases and Other Services

On the bwrap backend, rootless podman can run a database, cache or queue inside the sandbox, next to the code under test. The container shares the sandbox network, so it listens on the sandbox's loopback and stays under proxy mode's egress rules. It needs a small wrapper script and some flags for images that switch users; see [Containers inside the sandbox](containers.md).

## Scratchpads

Managed throwaway workspaces for one-off experiments. See [Scratchpads](index.md#scratchpads) on the docs home for full usage and management commands.

## Shell Autocompletion

### Bash

Add to `~/.bashrc`:

```bash
# devsandbox completion
if command -v devsandbox &> /dev/null; then
    eval "$(devsandbox completion bash)"
fi
```

Or generate and source from a file:

```bash
devsandbox completion bash > ~/.local/share/bash-completion/completions/devsandbox
```

### Zsh

Add to `~/.zshrc`:

```zsh
# devsandbox completion
if command -v devsandbox &> /dev/null; then
    eval "$(devsandbox completion zsh)"
fi
```

Or add to your completions directory:

```bash
devsandbox completion zsh > "${fpath[1]}/_devsandbox"
```

### Fish

```fish
# Add to ~/.config/fish/config.fish
devsandbox completion fish | source
```

Or generate completion file:

```bash
devsandbox completion fish > ~/.config/fish/completions/devsandbox.fish
```

## Useful Aliases

For the supported agents (`claude`, `pi`, `codex`, `opencode`, `copilot`, `agy`), prefer `devsandbox shell-wrappers activate` over a hand-written alias: it passes arguments through untouched, provides `<agent>-no-ds` and `command <agent>` escape hatches, and does not recurse inside the sandbox. For `claude`, `pi`, and `codex` it is also what herdr's session restore hooks into. See [Tools: Shell wrappers](tools.md#shell-wrappers-run-agents-sandboxed-by-default). The same activation wraps any command listed in [`[shell_wrappers] commands`](configuration.md#shell-wrappers), which replaces the `snpm`-style aliases below with the plain command name (see [Node.js Project](#nodejs-project)). The aliases remain useful for flag presets such as `--proxy`.

Add these to your shell configuration:

### Bash / Zsh

```bash
# ~/.bashrc or ~/.zshrc

# Quick sandbox shell
alias sb='devsandbox'

# Claude with permissions disabled
alias claude-safe='devsandbox claude --dangerously-skip-permissions'

# Claude with proxy monitoring
alias claude-monitored='devsandbox --proxy claude --dangerously-skip-permissions'

# View Claude's network activity
alias claude-logs='devsandbox logs proxy --last 50'

# Follow proxy logs in real-time
alias sb-watch='devsandbox logs proxy -f'

# Quick proxy mode
alias sbp='devsandbox --proxy'

# Run npm in sandbox
alias snpm='devsandbox npm'

# Run yarn in sandbox
alias syarn='devsandbox yarn'

# Run pnpm in sandbox
alias spnpm='devsandbox pnpm'

# Sandbox info
alias sb-info='devsandbox --info'

# Check sandbox health
alias sb-doctor='devsandbox doctor'
```

### Fish

```fish
# ~/.config/fish/config.fish

# Quick sandbox shell
alias sb='devsandbox'

# Claude with permissions disabled
alias claude-safe='devsandbox claude --dangerously-skip-permissions'

# Claude with proxy monitoring
alias claude-monitored='devsandbox --proxy claude --dangerously-skip-permissions'

# View Claude's network activity
alias claude-logs='devsandbox logs proxy --last 50'

# Follow proxy logs in real-time
alias sb-watch='devsandbox logs proxy -f'

# Quick proxy mode
alias sbp='devsandbox --proxy'
```

## Shell Functions

### Bash / Zsh

```bash
# Run command in sandbox and show proxy logs after
sb-run() {
    devsandbox --proxy "$@"
    echo ""
    echo "=== Network Activity ==="
    devsandbox logs proxy --last 20 --compact
}

# Watch proxy logs for specific URL pattern
sb-watch-url() {
    devsandbox logs proxy -f --url "$1"
}

# Quick audit of recent API calls
sb-audit() {
    local hours="${1:-1}"
    echo "=== API calls in last ${hours}h ==="
    devsandbox logs proxy --since "${hours}h" --stats
    echo ""
    devsandbox logs proxy --since "${hours}h" --compact
}
```

## Development Workflows

### Node.js Project

```bash
# Install dependencies
devsandbox npm install

# Run development server
devsandbox npm run dev

# Run tests
devsandbox npm test

# Build for production
devsandbox npm run build
```

Typing `devsandbox` in front of every command stops protecting you the first time you forget it, and a forgotten `npm install` runs every dependency's install scripts on the host. Wrap the package tooling instead, so the plain command name enters the sandbox:

```toml
# ~/.config/devsandbox/config.toml
[shell_wrappers]
commands = ["bun", "node", "npm"]
```

With the [activation line](tools.md#shell-wrappers-run-agents-sandboxed-by-default) in your startup file, `npm install` in a new shell runs `devsandbox run-command npm install`. `npm-no-ds install` or `command npm install` runs the host npm when you need it. To wrap a command for one project only, list it in that project's `.devsandbox.toml` and trust the file. Project lists add to the global one, and a shell already open picks up the change once you run activation again in that directory. See [Wrapping other commands](tools.md#wrapping-other-commands).

> **macOS:** File watching (hot reload) may require polling mode. Set `WATCHPACK_POLLING=true devsandbox npm run dev` or see [File Watching Limitations](sandboxing.md#file-watching-limitations) for other frameworks.

### Python Project

```bash
# Create virtual environment (in project dir)
devsandbox python -m venv .venv

# Activate and install dependencies
devsandbox bash -c "source .venv/bin/activate && pip install -r requirements.txt"

# Run application
devsandbox bash -c "source .venv/bin/activate && python app.py"
```

### Go Project

```bash
# Download dependencies
devsandbox go mod download

# Run tests
devsandbox go test ./...

# Build
devsandbox go build ./cmd/myapp
```

### Rust Project

```bash
# Build
devsandbox cargo build

# Run tests
devsandbox cargo test

# Run application
devsandbox cargo run
```

## Security Monitoring

### Real-time Traffic Monitoring

Terminal 1 - Run the sandbox:

```bash
devsandbox --proxy claude --dangerously-skip-permissions
```

Terminal 2 - Watch traffic:

```bash
devsandbox logs proxy -f --compact
```

### Post-Session Audit

After a coding session:

```bash
# Summary statistics
devsandbox logs proxy --stats

# All external API calls
devsandbox logs proxy --url https:// --compact

# Any errors or failures
devsandbox logs proxy --errors

# Export for review
devsandbox logs proxy --json > session-traffic.json
```

### Alerting on Suspicious Activity

Create a script to check for suspicious patterns:

```bash
#!/bin/bash
# check-suspicious.sh

# Check for credential-related URLs
suspicious=$(devsandbox logs proxy --since 1h --json | \
    jq -r '.[] | select(.url | test("password|token|secret|credential|auth"; "i")) | .url')

if [ -n "$suspicious" ]; then
    echo "WARNING: Suspicious URLs accessed:"
    echo "$suspicious"
    exit 1
fi
```

## Avoiding GitHub Rate Limits

This is particularly relevant on macOS where mise runs inside a Docker container and cannot reuse the host's GitHub authentication.

Without a token, tool installation via mise inside the sandbox may hit GitHub's 60 requests/hour limit, causing transient failures during initial setup. Enabling credential injection with a **read-only** GitHub token raises this limit to **5,000 requests per hour**. A token with no permissions granted is sufficient - it only needs to authenticate requests, not access private resources.

**Step 1: Create a fine-grained personal access token**

1. Go to [GitHub Settings → Fine-grained tokens](https://github.com/settings/personal-access-tokens/new)
2. Set a descriptive name (e.g., `devsandbox-mise`)
3. Set expiration as desired
4. Under **Repository access**, select "Public Repositories (read-only)"
5. Under **Permissions**, grant nothing - leave all permissions at "No access"
6. Click **Generate token**

**Step 2: Set the environment variable**

Add to your shell profile (`~/.zshrc`, `~/.bashrc`, etc.):

```bash
export GITHUB_TOKEN="github_pat_..."
```

**Step 3: Enable credential injection**

In `~/.config/devsandbox/config.toml`:

```toml
[proxy]
enabled = true

[proxy.credentials.github]
enabled = true
```

The proxy injects the token into GitHub API requests automatically. The token never enters the sandbox environment - it stays on the host side and is added to matching requests by the proxy.

> **Tip:** To avoid conflicts with `gh` CLI or other tools that read `GITHUB_TOKEN`, use a dedicated environment variable:
>
> ```bash
> export DEVSANDBOX_GITHUB_TOKEN="github_pat_..."
> ```
>
> ```toml
> [proxy.credentials.github]
> enabled = true
>
> [proxy.credentials.github.source]
> env = "DEVSANDBOX_GITHUB_TOKEN"
> ```

> **Security note:** Use minimum-permission tokens. A fine-grained token with "Public Repositories (read-only)" and no additional permissions is all that's needed. The token never enters the sandbox - it stays on the host and is injected by the proxy into matching requests only.

## Troubleshooting

See the dedicated troubleshooting sections:

- [Sandbox troubleshooting](sandboxing.md#troubleshooting) - installation checks, user namespaces, permissions, SELinux/AppArmor
- [Proxy troubleshooting](proxy.md#troubleshooting) - pasta, timeouts, certificates, missing logs

## See Also

- [Sandboxing](sandboxing.md) - security model and isolation details
- [Proxy Mode](proxy.md) - traffic inspection, HTTP filtering, log formats
- [Tools](tools.md) - tool-specific configuration (git, mise, editors, AI assistants)
- [Configuration](configuration.md) - full config reference, per-project settings

[Back to docs index](index.md) | [Back to README](https://github.com/zekker6/devsandbox/blob/main/README.md)
