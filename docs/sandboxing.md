# Sandboxing

How filesystem, process, and network isolation works in devsandbox.

By default, devsandbox uses [bubblewrap](https://github.com/containers/bubblewrap) on Linux or Docker containers on macOS to create
isolated environments for running untrusted code. On Linux, bwrap and pasta binaries are embedded - no system packages
required. To use system-installed binaries instead, see [configuration](configuration.md). Proxy mode is the one
exception: its egress lockdown needs `iproute2` and `nft`/`iptables` on the host, and a `--proxy` launch aborts without
them (see [proxy mode](proxy.md#requirements-bwrap-backend)).

> **macOS users:** Docker remains the default. The explicit, experimental [Seatbelt backend](getting-started/seatbelt.md) runs native host tools without Docker or a VM. For Docker, see [How It Works (Docker)](#how-it-works-docker) and [Platform Differences](#platform-differences).

## Isolation Backends

devsandbox supports four isolation backends:

| Backend | Platform | Description |
| --------- | ---------- | ------------- |
| `bwrap` | Linux only | Uses bubblewrap for namespace-based isolation. Preferred on Linux. |
| `docker` | Linux, macOS | Uses Docker containers. Default on macOS, optional on Linux. |
| `seatbelt` | macOS only | **Experimental, explicit-only.** Native host binaries under a Seatbelt policy, with no container image or VM. See [Seatbelt](getting-started/seatbelt.md). |
| `krun` | Linux, macOS | **Experimental.** Runs the sandbox image inside a libkrun microVM (`podman --runtime krun`) for hardware-level isolation. Opt-in only. See [krun microVM backend](configuration.md#krun-microvm-backend-experimental). |

`bwrap` and `docker` share the host kernel; a kernel-level exploit escapes both. `krun` puts the workload behind a hardware virtualization boundary with its own guest kernel - the right choice for genuinely untrusted code.

### Automatic Selection

By default (`--isolation=auto`), devsandbox selects the best backend for your platform:

- **Linux**: Uses `bwrap` (bubblewrap)
- **macOS**: Uses `docker`

`krun` and `seatbelt` are never auto-selected; request either explicitly.

### Manual Override

Force a specific backend with the `--isolation` flag:

```bash
# Use Docker on Linux
devsandbox --isolation=docker

# Explicitly use bwrap (Linux only)
devsandbox --isolation=bwrap

# Use the krun microVM backend (requires podman + libkrun + /dev/kvm)
devsandbox --isolation=krun

# Native macOS tools under Seatbelt (experimental)
devsandbox --isolation=seatbelt --proxy pi
```

Or configure in `~/.config/devsandbox/config.toml`:

```toml
[sandbox]
isolation = "docker"  # "auto", "bwrap", "docker", "krun", or "seatbelt"
```

### Choosing a Backend (Linux)

| Choose bwrap when | Choose Docker when |
| --- | --- |
| You want sub-second startup | SELinux/AppArmor blocks namespace operations |
| You prefer minimal dependencies | You need Dockerfile customization |
| You want native filesystem performance | You want consistency with macOS teammates |
| You're on a standard kernel with user namespaces | You prefer container-based isolation |

## Security Model

The table and mount behavior below describe bwrap and container backends. Seatbelt uses a private copied home and path denials, not a mount namespace. Its system roots and selected tool sources are readable, and the project and private home are writable. `.env` hiding and `.devsandbox.toml` policy return permission errors rather than empty masked files. See [Seatbelt files and private home](getting-started/seatbelt.md#files-and-private-home).

Seatbelt permits Unix sockets only in its private temporary and runtime directories, and by default denies IP listeners, host sockets and Mach services other than user lookup. It allows ordinary outbound IP without proxy mode and restricts direct outbound to the actual authenticated localhost proxy port with `--proxy`. It has no VM or PID namespace boundary. See [Seatbelt network and service restrictions](getting-started/seatbelt.md#network-and-macos-services).

| Resource                          | Access                              |
|-----------------------------------|-------------------------------------|
| Project directory                 | Read/Write                          |
| `.env` files                      | Hidden (overlaid with /dev/null), within the scan scope below (configurable) |
| `~/.ssh`                          | Not mounted (configurable)          |
| `~/.gitconfig`                    | Sanitized copy (configurable)       |
| `~/.aws`, `~/.azure`, `~/.gcloud` | Not mounted                         |
| mise-managed tools                | Read-only or overlay                |
| Custom mount rules                | User-configurable (see below)       |
| Network (default)                 | Full access                         |
| Network (proxy mode)              | Isolated, routed through MITM proxy; enforced deny-by-default on bwrap and krun, advisory on Docker (see [per-backend behavior](proxy.md#backend-specific-behavior)) |
| Terminal (bwrap)                  | Host tty session shared, so job control works. The sandbox cannot put input into it: the `TIOCSTI` and `TIOCLINUX` calls fail with a permission error. Docker and krun allocate their own pty |

### What's Not Available (by default)

**SSH Keys** - The `~/.ssh` directory is not mounted by default:

- SSH authentication requires `git.mode = "readwrite"` (see [configuration](configuration.md))
- Use HTTPS for git operations in default mode
- SSH agent forwarding is available in readwrite mode

**Cloud Credentials** - These directories are not mounted:

- `~/.aws` (AWS CLI credentials)
- `~/.azure` (Azure CLI credentials)
- `~/.gcloud` (Google Cloud SDK credentials)
- `~/.config/gcloud` (Google Cloud config)

**Environment Files** - Files matching `.env` and `.env.*` patterns (e.g., `.env`, `.env.local`, `.env.production`) in your project are overlaid with `/dev/null`, preventing secrets from being read by sandboxed code. Files like `config.env` that don't start with `.env` are not hidden. The scan descends up to 3 directory levels below the project root and skips `node_modules`, `.git`, `vendor`, and `.venv`, so matching files deeper than that or inside a skipped directory stay readable.

Hiding is on by default and can be turned off: [`hide_env_files = false`](configuration.md#sandbox-settings) in the `[sandbox]` section, or `--no-hide-env` for a single run. Either one makes every matching file readable inside the sandbox, so check a shared config before assuming a run has the default. When a tool only needs a secret's *value*, pass it through [`[sandbox.environment]`](configuration.md#sandbox-environment-variables) or have the proxy inject it instead of exposing the file.

**Git Credentials** - By default, `~/.gitconfig` is replaced with a sanitized copy carrying only your identity
(`user.name`, `user.email`) and your global ignore and attributes files, which are copied in read-only. Values
defined through an `[include]` or `[includeIf]` block are resolved and carried in; everything else, credential
helpers and signing keys included, is dropped. See [what the safe copy carries](configuration.md#what-the-safe-copy-carries).
Use `git.mode = "readwrite"` for full git access.

### What's Available

**Project Directory** - Full read/write access to the current directory and all subdirectories (except `.env` files).

**Development Tools** - All tools managed by [mise](https://mise.jdx.dev/) are available read-only:

- Node.js, Python, Go, Rust, etc.
- Package managers (npm, pip, cargo)
- Build tools

**Network** - By default, full network access is allowed. Use [proxy mode](proxy.md) to isolate and inspect traffic.

## How It Works (bwrap)

The following sections describe how the bwrap (bubblewrap) backend implements isolation on Linux. For Docker-specific behavior, see [Docker Backend](#docker-backend-all-platforms) below.

### Filesystem Isolation

Bubblewrap creates a new mount namespace with selective bind mounts:

```
/ (new root)
├── /usr, /lib, /lib64, /bin  → Host system (read-only)
├── /etc                       → Host /etc (read-only, some files masked)
├── /tmp                       → Fresh tmpfs
├── /home/user                 → Sandbox home (~/.local/share/devsandbox/<project>/home)
├── /home/user/.config/mise   → Host mise config (read-only)
└── /path/to/project          → Host project directory (read/write)
```

#### Local time

When the host's `/etc/localtime` resolves to a file under `/usr/share/zoneinfo` or in the NixOS store's `share/zoneinfo` directory, bwrap creates a link to that file. Node.js can then report the time zone name, such as `Asia/Tbilisi`, without a `TZ` setting.

For a plain file or a target outside these directories, bwrap mounts `/etc/localtime` read-only. Programs can still read the UTC offset, but they might not find the zone name.

#### NixOS

When `/run/current-system/sw` exists as a directory, bwrap mounts it and `/nix/store` read-only at their original paths.
This lets a shell such as `/run/current-system/sw/bin/fish` find its executable and libraries. devsandbox adds
`/run/current-system/sw/bin` to the sandbox `PATH` so commands installed in the system profile are also available.
Before the system profile, bwrap searches the `bin` directories of these user profiles in order:

- `~/.nix-profile`
- `$XDG_STATE_HOME/nix/profile` if the host uses a custom absolute state directory
- `~/.local/state/nix/profile`
- `/etc/profiles/per-user/$USER`

Only directories that resolve inside `/nix/store` are used. The sandbox uses their resolved paths, not the host profile links.
This makes commands installed with `nix profile` or Home Manager available without sharing the host Nix daemon or database.
The mise shims and `~/.local/bin` still take precedence. Start a new sandbox to pick up a changed profile.

If `$SHELL` is unset or names a shell other than Bash, Fish, or Zsh, devsandbox uses `/run/current-system/sw/bin/bash`.
devsandbox also creates the `/etc/static` link to the store, because the system CA bundle in `/etc/ssl/certs` points
through it. If `/etc/static` points outside `/nix/store`, the sandbox does not start.

When `/etc/zoneinfo` or `/etc/static/zoneinfo` resolves into the store, bwrap links `/etc/zoneinfo` to that directory
and sets `TZDIR`, `PYTHONTZPATH`, and `ZONEINFO` to `/etc/zoneinfo`. This lets programs such as `date`, Python, and Go look up named zones independently of the local time zone.

In proxy mode, devsandbox uses a host `rm` at `/bin/rm` or `/run/current-system/sw/bin/rm` to remove its private proxy argument file. It does not search `PATH` for `rm`. If neither path has an executable `rm`, or if removal fails, the sandbox does not start.

The sandbox can read files in the Nix store that the launching user can read. Do not put secrets in the store.
devsandbox does not mount `/run/wrappers` or `/nix/var` as part of this setup. You can remove any manual read-only mount
rule for `/nix/store`. A rule that requests writable or overlay access to that mount stops the launch.

### PID Isolation

Processes inside the sandbox:

- Cannot see processes running outside
- Cannot send signals to external processes
- Have their own PID namespace (init is PID 1)

### User Namespace

devsandbox uses unprivileged user namespaces:

- No root privileges required
- UID/GID mapping preserves file ownership
- Works on most modern Linux distributions

### Resource Limits

bwrap itself has no cgroup controls, so memory, CPU and process caps are applied
by running the sandbox inside a **systemd transient scope**. When
`[sandbox.resources]` is configured, the launch becomes:

```
systemd-run --user --scope --quiet --collect \
  --unit=devsandbox-<pid>-<rand> --description="devsandbox sandbox" \
  -p MemoryMax=4G -p CPUQuota=200% -p CPUWeight=20 -p TasksMax=2048 \
  - bwrap [args] - <command>
```

`--description` is load-bearing: without it systemd derives `Description=` from
the full command line, writing every host path bound into the sandbox to the
journal and to `systemctl --user list-units`. `--unit` names the scope
predictably, with a random suffix so a scope leaked by an earlier run plus PID
reuse cannot collide. The preflight probe described below creates a second,
short-lived unit (`...-probe`) that you will see if you are watching
`systemctl --user`.

`MemoryMax=` bounds `memory.max` only; no `MemorySwapMax=` accompanies it, so
`memory.swap.max` stays at `max` and **swap is not bounded on bwrap**. A process
that outgrows the cap is reclaimed into swap and throttled there on a host with
swap, rather than OOM-killed the instant its RSS crosses the line, and it can
keep growing in swap past the configured number. On a host with no swap the cap
is a hard ceiling and the process is OOM-killed at it.

**This is weaker than the container backends**, and knowing so matters on a
swap-enabled host: docker and krun pass `--memory` with `--memory-swap` unset,
which the engine expands to a combined memory+swap ceiling of twice the value -
`memory = "4g"` there means 4g resident plus at most 4g of swap, after which the
workload is killed. Under bwrap the same config throttles a runaway allocator
into swap instead of killing it.

Adding `MemorySwapMax=0` was considered and rejected. It would make the
configured number a hard ceiling, but it cannot be verified: `memory.swap.max`
exists only with kernel swap accounting, and without it systemd logs a warning
and starts the scope regardless, which no preflight check can observe. Asserting
a guarantee the host may not be enforcing is worse than documenting the weaker
one bwrap actually delivers.

`systemd-run` execs in place, so the scope adds no process of its own. devsandbox
does stay alive as the sandbox's parent, and deliberately: nothing host-side can
notice that a sandbox was OOM-killed once devsandbox has replaced itself with
bwrap. It stays out of the way of the exit - it returns as soon as the sandbox
does, propagates its exit status, and for a sandbox that was *terminated* raises
the same signal on itself so it dies the same way, escalating to `SIGKILL` if that
signal turns out to be blocked. Dying of the signal is what a status code cannot
express: a shell only aborts a `while` loop on a child that actually died of
`SIGINT`. `SIGINT`, `SIGTERM`, `SIGHUP` and `SIGQUIT` aimed at devsandbox alone are
forwarded on to the sandbox, since the terminal delivers them to the whole process
group anyway. In proxy mode the scope wraps `pasta`, the outermost sandbox process

- devsandbox itself stays outside it, so the proxy is never capped by the sandbox's
memory limit.

**Limits are opt-in and there are no bwrap defaults.** With no
`[sandbox.resources]` block the sandbox launches byte-for-byte as it always has,
and nothing about systemd is required. The deprecated
`[sandbox.docker.resources]` block does **not** opt bwrap in - it stays scoped to
the container backends, precisely so a config written for docker cannot turn into
a failed bwrap launch on a host without the requirements below. See
[Configuration](configuration.md#resource-limits) for the config surface.

Requirements, all checked before the sandbox starts:

- a cgroup v2 unified hierarchy (`/sys/fs/cgroup/cgroup.controllers` present)
- `systemd-run` on `PATH`
- a running systemd **user** manager (`systemctl --user is-system-running`)
- the controllers the limits need, **delegated** to `user@<uid>.service`:
  `memory` for `memory`, `cpu` for `cpus` and `cpu_weight`, `pids` for `pids`
- for `cpu_weight = "idle"`, the `cpu.idle` interface (Linux 5.15 or newer)

**Fail fast, never silently unlimited.** A configured limit that cannot be
enforced aborts the run with an error naming exactly what is missing. devsandbox
never falls back to running without the limit, because that would leave you
believing the sandbox is capped when it is not. The three ways enforcement can
silently fail are each guarded:

- **Controller not delegated.** systemd accepts `CPUQuota=` in a user scope and
  ignores it with only a journal warning when `cpu` is not delegated. Preflight
  rejects it instead, naming the controller. Delegation is granted with a drop-in
  on `user@.service` setting `Delegate=cpu cpuset io memory pids`.
- **Value rounds to nothing.** `cpus = "0.004"` would become `CPUQuota=0%`, a
  sandbox that never schedules. It is rejected during translation. A zero memory
  limit (`memory = "0"`, `"0m"`, `"0g"`) is rejected the same way *on this path*:
  `MemoryMax=0` would grant the scope no memory at all. The config layer still
  accepts it, because it is docker's documented spelling of unlimited.
- **systemd refuses the scope.** A property the user manager rejects at D-Bus
  time makes `systemd-run` exit 1, which is indistinguishable from the sandboxed
  command exiting 1. Preflight therefore creates a throwaway probe scope carrying
  the same properties first, so a refusal surfaces as a specific error before
  anything launches. When the refusal happens in a session outside
  `user@<uid>.service` - the usual case on SSH and bare-TTY logins, where the
  common cgroup ancestor is the root-owned `user-<uid>.slice` and the user
  manager cannot migrate the process into the scope - the error says so, rather
  than passing systemd's bare "Permission denied" through.

Hosts without a systemd user manager, or on cgroup v1, cannot use bwrap limits
at all. They keep working normally as long as no limits are configured.

#### Detecting the OOM kill

A limit that is doing its job eventually kills something, and the kernel does that
silently. The scope makes it observable: while the session runs, devsandbox watches
the scope's `memory.events` for `oom_kill` and `oom_group_kill`, and reports each
increase to stderr, to a `sandbox.oom` audit event, and to the sandbox's metadata
where `devsandbox sandboxes list` shows it. See
[Configuration: OOM Tracking](configuration.md#oom-tracking) for what is reported.

Three details make it work rather than nearly work:

- **The watch is driven by inotify, not polling.** The kernel notifies from the OOM
  path itself, while the victim is still dying. The cgroup - and with it
  `memory.events` - is removed a few milliseconds after the last process in it
  exits, so a poll interval cheap enough to leave running would lose that race on
  exactly the case that matters most, a sandbox killed outright.
- **The cgroup must be ours.** The scope is matched by unit name, not by position
  in the hierarchy, because systemd chooses the slice a user scope lands in. Only
  the scope this launch asked for is trusted; a sandbox with no limits is left
  alone rather than credited with the OOM kills of everything else sharing the
  invoking shell's cgroup.
- **Monitoring never delays the sandbox, at either end.** The watch attaches in the
  background, because waiting for systemd to publish the scope would otherwise sit
  in front of the launch, and a process stays a member of the cgroup it was launched
  in until it is reaped - so a launch that never reaches its scope would keep that
  wait going right through the sandbox's exit. When the sandbox ends, an attach
  still in flight is abandoned rather than waited out.

Where the counters cannot be read, devsandbox says so instead of leaving you to
assume a sandbox is monitored. The exception is the states where there was never
anything to watch: a launch with no limits, and a sandbox that exited before its
scope resolved.

## Data Locations

Sandbox data follows XDG conventions:

```
~/.local/share/devsandbox/<project-hash>/
├── home/                    # Sandbox $HOME (isolated per-project)
│   ├── .config/             # XDG_CONFIG_HOME
│   ├── .local/share/        # XDG_DATA_HOME
│   ├── .cache/              # XDG_CACHE_HOME
│   │   ├── go-build/        # Go build cache
│   │   └── go-mod/          # Go module cache
│   └── go/                  # GOPATH
├── overlay/                 # Upper layers of persistent overlays
├── run/                     # Proxy sockets, one directory per session
├── generated/               # Config files devsandbox writes and mounts read-only
├── .ca/                     # Proxy CA (if proxy mode used)
│   ├── ca.crt
│   ├── ca.key
│   └── .lock                # Serializes CA creation across launches
└── logs/
    ├── proxy/               # HTTP request logs, and .ask/ with one ask mode socket per session
    └── internal/            # Internal error logs
```

Only `home/` is writable from inside the sandbox. `overlay/`, `run/` and `generated/` sit beside it because the host mounts or deletes what they hold, and a path the sandbox can write could be replaced with a symlink to a host directory. The sandbox sees `run/` read-only at `~/.run`.

Other users on the host cannot enter a sandbox directory: devsandbox creates it with mode `0700`. A directory from an earlier version gets that mode at its next launch.

A sandbox created by an earlier version kept its overlay data in `home/overlay/`. The next launch moves it to `overlay/`, and until then `devsandbox overlay migrate` reads it where it is. If that tree holds a symlink where a directory belongs, the launch stops and names the path. Inspect it and remove it to continue. If `home/overlay` itself is a symlink or a file, the launch leaves it alone, warns you once and starts with empty overlay data.

> **macOS (Docker backend):** The sandbox home directory is stored as a named Docker volume rather than at the host path shown above. Use `docker volume ls | grep devsandbox` to see volumes, or `devsandbox sandboxes list` to view all sandboxes with their storage type.

### Project Naming

New sandbox directories are named `<project-basename>-<hash>` where the hash is derived from the full project path. When
that name exceeds 24 bytes after sanitization, a new directory uses only the same 8-character hash. This leaves more room
for Unix socket paths, including on macOS. The limit is internal and requires no configuration; an unusually long
`sandbox.base_path` can still exceed the platform's socket limit.

The full `<project-basename>-<hash>` name and project path remain in `metadata.json`, so `devsandbox sandboxes list`
still identifies hash-only directories by their full names. Shell prompts keep the full name too.

Projects with the same basename in different locations get different hashes.

Existing directories keep their original names, even above the limit. Launches, logs, scratchpad management and session
restore checks continue to use that state without renaming or migrating it. If both the original and hash-only directory
exist, the original takes precedence. The shorter naming scheme applies only when no original directory exists.
Docker container and volume names are unchanged.

## Environment Variables

Inside the sandbox, these environment variables are set:

| Variable             | Value                | Description                             |
|----------------------|----------------------|-----------------------------------------|
| `DEVSANDBOX`         | `1`                  | Indicates running inside sandbox        |
| `DEVSANDBOX_PROJECT` | Project name         | Base name of project directory          |
| `DEVSANDBOX_PROXY`   | `1`                  | Set only in proxy mode                  |
| `GOTOOLCHAIN`        | `local`              | Prevents Go from downloading toolchains |
| `HOME`               | Sandbox home         | Points to isolated home directory       |
| `XDG_CONFIG_HOME`    | `$HOME/.config`      | XDG config directory                    |
| `XDG_DATA_HOME`      | `$HOME/.local/share` | XDG data directory                      |
| `XDG_CACHE_HOME`     | `$HOME/.cache`       | XDG cache directory                     |

## Startup Warnings

Anything devsandbox warns about while preparing a sandbox is collected and shown again as one block immediately before
the workload starts, and the launch waits for confirmation:

```
2 warnings while preparing the sandbox:

  [warn] unknown config key in /home/user/.config/devsandbox/config.toml, ignored: sandbox.docker.keep_containers
  [warn] MITM disabled - HTTPS request bodies and headers cannot be inspected for secrets. Redaction only applies to plain HTTP requests.

Start the sandbox anyway? [y/N]:
```

Answering anything other than `y`/`yes` aborts with a non-zero exit status. The default is no.

A warning means something you configured is not in effect: a config key that was ignored, a cleanup that did not run,
or - as in the second line above - secret scanning that reaches only plain HTTP because `--no-mitm` turned off HTTPS
interception. Something devsandbox cannot honor at all is an error rather than a warning: a `--no-mitm` run with a
`path`- or `url`-scoped filter rule aborts instead of enforcing less than the rule says, see
[Filtering without MITM](proxy.md#filtering-without-mitm). Each one is already printed when it happens, but sandbox setup emits enough output that the first is
usually off-screen by the time the last arrives, and the workload's own output covers the rest a second later.

- `--yes` starts without the prompt. Warnings are still printed as they happen.
- Without a terminal on both stdin and stderr there is nobody to answer, so the summary is printed and the sandbox
  starts. A scripted launch never fails on a warning alone, and neither does one that redirects stderr - the question is
  written there, so a prompt nobody can see is never waited on.
- Warnings raised *after* this point - mount-plan problems, OOM kills - are reported as they happen instead. They cannot
  be confirmed, because the sandbox is already running.

## Managing Sandboxes

### Listing Sandboxes

```bash
# List all sandboxes
devsandbox sandboxes list

# Skip disk usage calculation (faster)
devsandbox sandboxes list --no-size

# JSON output for scripting
devsandbox sandboxes list --json

# Sort by last used
devsandbox sandboxes list --sort used
```

### Pruning Sandboxes

```bash
# Remove orphaned sandboxes (project directory no longer exists)
devsandbox sandboxes prune

# Keep only 5 most recently used
devsandbox sandboxes prune --keep 5

# Remove sandboxes unused for 30 days
devsandbox sandboxes prune --older-than 30d

# Remove all sandboxes
devsandbox sandboxes prune --all

# Restrict any of the above to orphaned sandboxes only
devsandbox sandboxes prune --keep 5 --orphaned

# Also remove the Docker volumes belonging to the pruned sandboxes
devsandbox sandboxes prune --all --volumes

# Preview what would be removed
devsandbox sandboxes prune --dry-run
```

A sandbox with a live session is left out of the candidate set. Each sandbox is checked again when it is
removed, so one that a session started to use *during* the confirmation prompt is kept and reported as
skipped. For a kept Docker container, a `docker exec` that you started yourself counts as a session too.
`--orphaned` narrows the candidate
set rather than selecting on its own, so it combines with `--keep`, `--older-than` and `--all`; bare
`prune` already removes only orphaned sandboxes.

`prune` is also where devsandbox reclaims the state it keeps outside the sandboxes themselves. It
sweeps every location it writes on the host - the egress markers, session records, herdr pane
records, probe caches and private bwrap argument files under `~/.local/state/devsandbox/`, the wrapper log, the sandbox trees a killed `--rm`
teardown stranded, and the shared `$TMPDIR` directories under `~/.cache/devsandbox/tmp/` whose
sandbox is gone - and then, for each sandbox that is left, the shared temp directory that sandbox
still owns and the [ask mode](proxy.md#ask-mode) sockets in `logs/proxy/.ask/` whose session is
gone. Each location is reported with what it holds and how much it reclaimed; the locations bounded
by their own writer, such as the proxy request logs and the internal error logs, are reported
without being swept, and so are the small lock files of kept Docker containers.

Those sweeps are not behind the confirmation prompt, which stays what it is: a gate on removing
sandboxes. They delete only state whose owner is provably gone - a dead process id, a sandbox that
no longer exists, a host check recorded before the last reboot - or that has aged past the location's own limit, and the launch path already
performs the equivalent sweeps without asking. They also run before the `No sandboxes found.` and
`No sandboxes to prune.` returns, so a host with nothing to prune still gets its state reclaimed.
`--keep` and `--older-than` select **sandboxes** only: each location's rule is a correctness
constraint rather than a preference, so neither flag overrides it. Under `--dry-run` nothing is
swept and every location is reported with its current entry count and size, except the per-sandbox
locations of the sandboxes the run is previewing the removal of - the report describes the state a
real run would leave behind.

The session-record sweep retains worktree-cleanup information while the checkout exists, including
when selection keeps its sandbox or you decline confirmation. A later prune unregisters the worktree
before removing the sandbox. A cleanup failure keeps that sandbox for a retry. Stale-record cleanup
rereads the store rather than deleting snapshot names, so a live session that reused a name survives.
Herdr pane saves and orphan checks share a store lock, so pruning an old mapping cannot unlink
a replacement written by a concurrent launch.

`sandbox.base_path` is a host-level setting and is read from the global config only. A project
`.devsandbox.toml` or an `[[include]]` file that sets it is ignored, with a warning naming the
file. Both layers are selected by the working directory, and these commands are not run from the
project's - so a base that varies by directory is one they cannot resolve, and they would judge the
whole host against whichever value their own directory happens to select. Shared temp ownership
records also cover previous base paths, so changing the global setting does not make old sessions'
`$TMPDIR` directories orphaned. Unattributed directories are kept rather than deleted by age alone.
See [Shared temp cleanup](tools.md#cleanup).

A sandbox tree that a `--rm` teardown renamed aside and was then killed before deleting is one of
those locations. It is removed once the teardown's process is gone, or once it has been staged for
30 days when that cannot be confirmed - it is not a sandbox, so `--keep` and `--older-than` do not
select it, and `sandboxes list` does not show it.

### Automatic Expiry

Set `sandbox.max_age` in `~/.config/devsandbox/config.toml` to have every launch remove the sandboxes
created longer ago than that:

```toml
[sandbox]
max_age = "30d"   # also "2w", "12h"; unset (the default) disables expiry
```

The age is counted from when the sandbox was created, not from its last use, so a sandbox you use
every day is still rebuilt once per period. That bounds the persistent overlay: tool installs, caches
and anything else the sandbox home accumulated start over. The launching project's own sandbox is
included - an expired one is removed and recreated empty before the session starts - along with every
other project's.

A launch removes a sandbox only when no session holds it, and re-checks its age under the sandbox's
lock, so a concurrent launch that just recreated it keeps the new one. It never removes a sandbox
that holds a `--worktree` checkout, which can carry uncommitted work, or one on the Docker backend,
whose volumes it does not decide about: those are named in a notice at launch and left for
`devsandbox sandboxes prune`. A sandbox whose metadata is missing or unreadable is never expired,
because its age is unknown.

`max_age` is read from the global config and its `[[include]]` files. A project `.devsandbox.toml`
that sets it is ignored with a warning: the file is writable from inside the sandbox, and the key
decides the fate of every project's sandbox.

## Port Forwarding

### Runtime Port Forwarding

Instead of pre-configuring static port rules, you can forward ports to a running sandbox on demand.

**Auto-detect listening ports** (opt-in, disabled by default for security):

```toml
[port_forwarding]
# Automatically detect and forward listening ports inside the sandbox
auto_detect = false

# How often to scan for new listening ports
scan_interval = "2s"

# Ports to never auto-forward (e.g., internal services)
exclude_ports = [22, 80, 443]
```

When `auto_detect = true`, devsandbox monitors IPv4 and IPv6 TCP listeners inside the sandbox and forwards them through the same port on the host's `127.0.0.1`. It connects to the address the app actually listens on, using family-matched loopback for wildcard listeners. If several addresses listen on one port, it prefers IPv4, then loopback within that family, then lexical address order. This does not enable IPv6 egress in proxy mode. UDP and ports below 1024 are not auto-forwarded.

On bwrap, auto-detect requires proxy mode. Without it, sandbox listeners already use the host network stack and need no forwarding. When the preferred host port is occupied, devsandbox chooses an ephemeral host port. Run `devsandbox sessions` to see the actual mapping; normal mapping announcements go to `wrapper.log` unless `--verbose` is set.

Failed forwarding setup is retried on subsequent scans. Scan and connection failures reach the terminal even while the workload runs; identical scan or setup errors are reported once until recovery. Stopping an app closes its forwarded connections and removes its mapping, without preventing other ports from being discovered. Changes to the listening address are picked up on the next scan. A mapping means the host listener is open; the sandbox connection is established only when a client connects.

**Manual forwarding to a running sandbox:**

```bash
# Forward a single port (host:3000 → sandbox:3000)
devsandbox forward 3000

# Forward sandbox port 3000 to host port 8080
devsandbox forward 3000:8080

# Target a specific sandbox by name
devsandbox forward --name myapp 3000

# Bind to all interfaces (for LAN access)
devsandbox forward --bind 0.0.0.0 3000

# Forward multiple ports at once
devsandbox forward 3000 5173 9090
```

Port spec format: `<sandbox_port>[:<host_port>]`. The sandbox port (the dev server you want to reach) comes first. If `host_port` is omitted, it defaults to the same as `sandbox_port`.

> **krun backend:** `devsandbox forward` is best-effort for the experimental `krun` microVM backend. The session is registered for forwarding, but reaching a listener inside the guest through the microVM network namespace has not yet been validated on a `/dev/kvm` host. See [krun microVM backend](configuration.md#krun-microvm-backend-experimental).

**Named sessions:**

Use `--name` when starting a sandbox to give it a human-readable identifier:

```bash
devsandbox --proxy --name myapp
```

If omitted, the name is auto-generated from the working directory basename.

Seatbelt launches are listed with or without `--proxy`. Their backend is `seatbelt`, forwarding is marked unavailable, and `devsandbox forward` refuses them because they have no network namespace. JSON records include a `backend` field and omit `network_ns` for native launches. Existing namespace records without `backend` remain usable for forwarding.

Each session is recorded as a JSON file under `$XDG_STATE_HOME/devsandbox/sessions/` (`~/.local/state/devsandbox/sessions/` when unset). The record is removed once its process is gone. A record whose process cannot be confirmed gone - a process id since reused by another user - is kept until nothing has written it for 30 days, and holds its session name for that long.

**List running sessions:**

```bash
devsandbox sessions
devsandbox sessions --json
```

The `BACKEND` column, after `NAME`, shows the isolation backend of each session. A session that an older devsandbox
started shows `(unknown)`.

## Troubleshooting

### Checking Installation

```bash
devsandbox doctor
```

This verifies:

- Required binaries (bwrap - embedded or system-installed)
- Optional binaries (pasta for proxy mode - embedded or system-installed)
- The egress firewall proxy mode needs (`proxy: firewall` - `nft`/`iptables` plus the `nf_tables`/`nf_conntrack` modules)
- User namespace support
- Directory permissions
- Overlayfs support (for tool writable layers)
- Docker availability and daemon status
- Docker base image (`ghcr.io/zekker6/devsandbox:latest`) presence
- Configuration file validity
- Kernel version
- Recent errors in internal logs
- Detected development tools (mise, editors, etc.)

### Debug Mode

```bash
# Show bwrap arguments and startup timing
DEVSANDBOX_DEBUG=1 devsandbox

# Keep wrapper diagnostics on stderr while the child owns the terminal
devsandbox --verbose claude
```

Wrapper diagnostics (port-forward notices, proxy setup info, container progress) always go to
`$XDG_STATE_HOME/devsandbox/wrapper.log` (`~/.local/state/devsandbox/wrapper.log` when that variable
is unset). They also reach stderr during startup and teardown, but
not while the child process owns the terminal - there they would corrupt a full-screen TUI, so a
one-line banner on exit points at the log instead. `--verbose` writes them to stderr in every phase,
so you can watch a running sandbox without tailing the log. The log is rotated when it reaches
8 MiB and three files are kept (`wrapper.log`, `wrapper.log.1`, `wrapper.log.2`), so it is
bounded without you having to clear it. `DEVSANDBOX_DEBUG=1` implies it and adds
the bwrap arguments, with private proxy arguments omitted from stderr, the wrapper log and audit
receivers, a startup timing summary that shows how long each launch step took on every backend,
and a [per-request proxy trace](proxy.md#debugging-the-requestresponse-lifecycle).

### Common Issues

**"Docker daemon not running" (macOS)**

Start your Docker runtime:

```bash
# Docker Desktop
open -a Docker

# OrbStack
open -a OrbStack

# Colima
colima start
```

Then verify with `devsandbox doctor`.

**"User namespaces not enabled"**

This varies by distribution:

- **Arch Linux / Fedora**: User namespaces are enabled by default. If you see this error, check for a hardened kernel with `kernel.userns_restrict` and adjust if needed.
- **Debian / Ubuntu (< 23.10)**: May need `sudo sysctl -w kernel.unprivileged_userns_clone=1`. The sysctl `kernel.unprivileged_userns_clone` is a Debian/Ubuntu-specific patch and does not exist on all kernels.
- **Ubuntu 23.10+**: AppArmor may restrict unprivileged user namespaces even when the sysctl is set. Run `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0` or create an AppArmor profile exception for devsandbox.
- **Hardened kernels**: Check `kernel.userns_restrict` and adjust if needed.

If namespace restrictions cannot be resolved, use the Docker backend instead (`--isolation=docker`).

**"bwrap not found"**

- devsandbox includes embedded bwrap - this error means extraction failed and no system package is installed
- Check `devsandbox doctor` output for details (embedded vs system source)
- Install bubblewrap as a fallback: see [Installation](getting-started/install.md)
- To disable embedded binaries and use only system packages, set `use_embedded = false` in [configuration](configuration.md)

**"Permission denied" on project files**

- Ensure your user owns the project directory
- Check for ACLs that might interfere

### Security Modules

devsandbox does not include SELinux or AppArmor handling. On systems with these security modules, sandbox operations may be blocked.

**SELinux (Fedora, RHEL, CentOS):**

- SELinux policy may block bwrap namespace operations
- Workaround: `sudo setsebool -P user_namespace_allowed 1` or create a custom policy module
- Check audit log: `sudo ausearch -m avc -ts recent`

**AppArmor (Ubuntu, Debian):**

- On Ubuntu 23.10+, `kernel.apparmor_restrict_unprivileged_userns=1` is enabled by default
- Workaround: `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0`
- Alternative: Create an AppArmor profile exception for devsandbox

**Fallback:** If security module restrictions cannot be resolved, use the Docker backend (`--isolation=docker`) which avoids direct namespace creation.

## Overlay Filesystem

Seatbelt uses [copies rather than overlays](getting-started/seatbelt.md#files-and-private-home). Under `split`, config refresh preserves nested persistent caches and data. Persistent copies are seeded once, never merge later host changes, and can take significant disk space. Read-only installations and data can use host-backed links; default `split` mode seeds mise versions this way while preserving existing private versions. Configuration still refreshes as copies, file overlays become read-only, and missing optional paths are not copied. The overlayfs mechanics below apply to bwrap; Seatbelt rejects `readwrite` and multi-layer overlays.

By default, tool directories use the `split` mount mode: config paths get a tmpoverlay (discarded on exit) while caches and data get a persistent overlay. This protects host configs from supply chain attacks while preserving expensive caches across sessions. Use the `[overlay]` section to change the global default, or per-tool `mount_mode` overrides to fine-tune individual tools.

### Configuration

Set the global default in `~/.config/devsandbox/config.toml`:

```toml
[overlay]
# Default mount mode for all tool bindings
# split (default): configs → tmpoverlay, caches/data → persistent overlay
default = "split"

[tools.mise]
# Override for mise: persist all state across sessions
mount_mode = "overlay"
```

### How Overlay Works

Overlayfs creates a layered filesystem:

```
┌─────────────────────────────────────┐
│  Sandbox view (merged)              │  ← What you see inside sandbox
├─────────────────────────────────────┤
│  Upper layer (writable)             │  ← New/modified files go here
├─────────────────────────────────────┤
│  Lower layer (host, read-only)      │  ← Original host files
└─────────────────────────────────────┘
```

- **tmpoverlay**: Upper layer is tmpfs, discarded on exit
- **overlay** (persistent): Upper layer stored in `~/.local/share/devsandbox/<project>/overlay/`, outside the sandbox home

Only the `bwrap` backend realizes a `tmpoverlay` directory as a kernel overlayfs
mount. The `docker` and `krun` backends copy the host source into the sandbox on
start instead: Docker's default seccomp profile denies the namespace creation the
mount would need in a container without `CAP_SYS_ADMIN` (which the sandbox drops),
the krun guest rejects an overlayfs whose lower layer is on virtio-fs, and Docker
Desktop on macOS has no overlayfs at all. The discard semantics are preserved by
clearing the copy target at the start of every run rather than at exit, so a
previous run's writes are never visible - but they do sit in the sandbox home
between runs instead of vanishing when the sandbox stops.

### Choosing an Overlay Mode

| Mode | Writes persist? | Host modified? | Use when |
| --- | --- | --- | --- |
| `split` (default) | Caches/data: yes. Configs: no | Never | Default - protects host configs from supply chain attacks |
| `overlay` | Yes (all) | Never | You want all tool state to persist across sessions |
| `tmpoverlay` | No | Never | Disposable experiments, CI, untrusted code |
| `readonly` | No (writes fail) | Never | Maximum lockdown, no tool installation |
| `readwrite` | Yes | Yes | Trusted projects where you want write-through to host |

### Use Cases

- Install project-specific tool versions without polluting host (`overlay` or `split`)
- Test new tool versions before committing to them (`tmpoverlay`)
- Allow AI assistants to install tools they need temporarily (`split` keeps caches, discards config changes)
- Run untrusted code with no persistent state (`tmpoverlay`)
- Trusted projects where you want direct host access (`readwrite`)

### Migrating Overlay Data to Host

Under the default `split` policy, category-`data` and category-`cache` bindings mount as persistent overlays. Writes made inside the sandbox (e.g. Claude Code session JSONLs under `~/.claude/projects`, installed mise tools under `~/.local/share/mise`) accumulate in the sandbox's overlay upper directory under `~/.local/share/devsandbox/<sandbox>/overlay/.../upper/` and are **never** promoted to the real host path.

If you want to flip a binding from `overlay`/`split` to `readwrite` - or just surface accumulated sandbox state onto the host - use `devsandbox overlay migrate`:

```bash
# Preview (dry-run, default): shows what would be written, overwritten, deleted.
devsandbox overlay migrate --sandbox my-project --tool claude

# Apply for real:
devsandbox overlay migrate --sandbox my-project --tool claude --apply

# Promote overlay data from every sandbox into the host path in one go:
devsandbox overlay migrate --all-sandboxes --tool claude --apply

# Target an arbitrary host path rather than a tool:
devsandbox overlay migrate --sandbox my-project --path ~/.local/share/mise --apply

# After migration, flip the binding to readwrite so future writes go straight to host:
devsandbox overlay migrate --sandbox my-project --tool claude --apply --set-mode readwrite
```

**Flags:**

| Flag | Purpose |
| --- | --- |
| `--sandbox NAME` | Operate on one sandbox (mutually exclusive with `--all-sandboxes`). |
| `--all-sandboxes` | Iterate every sandbox under `~/.local/share/devsandbox/`. |
| `--path HOST_PATH` | Promote a specific host path (mutually exclusive with `--tool`). |
| `--tool NAME` | Shorthand: expand to every overlay binding the named tool declares. |
| `--primary-only` | Ignore per-session uppers; only promote the primary persistent upper. |
| `--apply` | Actually perform the migration (default is dry-run). |
| `--set-mode MODE` | After a successful apply, set the tool's `mount_mode` in `.devsandbox.toml`. Requires `--tool`. |
| `--force` | Proceed even if a targeted sandbox appears to have an active session (racy - only use when you're sure). |
| `--yes` | Skip the multi-sandbox confirmation prompt when `--set-mode` would touch more than one config file. |

**Safety model:**

- **Dry-run by default.** Nothing is written without `--apply`. The preview lists every create / overwrite / delete the apply phase would perform.
- **Stopped-sandbox check.** The command refuses to run if any targeted sandbox has an active session (`--force` bypasses).
- **Last-write-wins across stacked uppers.** The primary persistent upper comes first, followed by per-session uppers in mtime order. The most recent upper's version of any file wins.
- **Whiteouts honored.** Files the sandbox deleted (overlayfs char-device whiteouts) become host-file deletions on apply. Deleting a directory also hides whatever an earlier session had written inside it, so those entries are neither listed nor migrated - the same holds for a directory the sandbox deleted and recreated, whose old contents from earlier sessions stay hidden while the new ones are promoted, and for one it replaced with a file or a symlink, which hides the earlier contents with no marker at all. Files the *host* already had in such a directory are a separate case: they are left in place and merged with what is promoted, so a directory the sandbox emptied and refilled comes out holding both. Remove them yourself if you want the host to match what the sandbox showed.
- **Type changes replace the destination.** When an entry's type differs between the sandbox and the host, the host entry is replaced rather than merged: a sandbox file or symlink at a path the host holds as a *directory* removes that directory and everything under it. The preview marks each such line `← replaces a host directory: its contents are deleted` and counts them in its summary, so a recursive delete is visible in the dry run rather than reading as an ordinary file overwrite. A destination the sandbox also has as a directory keeps its existing host contents.
- **Runtime entries are skipped.** Sockets, FIFOs and device nodes in an upper are neither listed nor migrated. They carry no meaning on the host and reading one would stall or abort the apply partway through.
- **Deterministic plan.** The same uppers always yield the same operations in the same order, with each directory created before anything inside it, so the preview is what apply performs.
- **Confined to the target path.** The apply phase writes only at the paths the preview listed. A symlink at one of those paths is replaced by the migrated entry rather than written through, so the file it pointed at is left alone. A symlink among the directories *below* the target path aborts the migration naming that component - following it would put the write somewhere the preview never showed.
- **No automatic host backup.** If you want one, make it yourself before passing `--apply`.

## Custom Mounts

Beyond the built-in security rules, you can configure custom mount rules to control exactly what the sandbox can access.

### Modes

| Mode         | Behavior                                                     |
|--------------|--------------------------------------------------------------|
| `readonly`   | Host path visible inside sandbox, but writes blocked         |
| `readwrite`  | Full read/write access to host path                          |
| `hidden`     | Path replaced with `/dev/null` (files only)                  |
| `overlay`    | Writes saved in the sandbox's overlay directory, host unchanged |
| `tmpoverlay` | Writes go to tmpfs, discarded on exit                        |

`hidden` is the only mode that conceals anything, and it applies to files only: a directory cannot be replaced with
`/dev/null`, so a rule that resolves to a directory is skipped and devsandbox warns at startup. The other modes all leave
the host files readable. To keep a directory's contents out of the sandbox, match the *files inside* it (`**/secrets/**`,
`~/secrets/**/*`) rather than the directory itself (`secrets/**`, `~/secrets`).

### How Custom Mounts Work

Custom mounts are processed **before** the sandbox home is mounted. This means:

1. Home directory paths (`~/.config/myapp`) are mounted from the **host**
2. Project-relative patterns (`**/secrets/**`) are applied to the project directory
3. First matching rule wins when patterns overlap

```
Mount Order:
1. System bindings (/usr, /lib, /etc)
2. Network bindings (/etc/resolv.conf, etc)
3. Custom mounts ← Your rules applied here
4. Sandbox home (~/)
5. Project directory
6. Tool bindings (mise, git, etc)
```

### Pattern Matching

Patterns use glob syntax with the [doublestar](https://github.com/bmatcuk/doublestar) library:

| Pattern             | Description                           |
|---------------------|---------------------------------------|
| `~/.config/myapp`   | Exact path (~ expanded to $HOME)      |
| `*.conf`            | Files ending in .conf (current dir)   |
| `**/*.key`          | All .key files at any depth           |
| `**/secrets/**`     | Anything under any "secrets" dir      |
| `/opt/tools`        | Absolute path (no expansion)          |

### Examples

**Mount application config:**

```toml
[[sandbox.mounts.rules]]
pattern = "~/.config/myapp"
mode = "readonly"
```

**Hide project secrets:**

```toml
[[sandbox.mounts.rules]]
pattern = "**/secrets/**"
mode = "hidden"
```

The trailing `/**` is what makes this work - it matches the files under every `secrets` directory. `secrets/**` would
resolve to the directory itself, which cannot be hidden.

**Writable cache with persistence:**

```toml
[[sandbox.mounts.rules]]
pattern = "~/.cache/expensive-builds"
mode = "overlay"
```

**Temporary scratch space:**

```toml
[[sandbox.mounts.rules]]
pattern = "~/.local/share/myapp/tmp"
mode = "tmpoverlay"
```

### Viewing Active Mounts

Use `--info` to see what custom mounts are active:

```bash
devsandbox --info
```

Output includes a "Custom Mounts" section if rules are configured.

## How It Works (Docker)

The Docker backend provides isolation via containers, enabling macOS support and simplified distribution. The following sections are Docker-specific. For bwrap behavior, see [How It Works (bwrap)](#how-it-works-bwrap) above.

### Docker-Specific Configuration

Configure Docker settings in `~/.config/devsandbox/config.toml`. See [Configuration: Isolation Backend](configuration.md#isolation-backend) for the full TOML reference.

### Container Persistence

By default, Docker containers are kept after exit to enable fast restarts. This significantly improves startup time from ~5-10 seconds to ~1-2 seconds.

**Container Lifecycle:**

| State | Behavior |
| ------- | ---------- |
| Container doesn't exist | Creates new container, then starts it |
| Container stopped | Starts existing container (~1-2s) |
| Container running | Exec into running container (instant) |
| Settings changed, no open session | Removes the container and creates a new one |
| Settings changed, another session open | Stops the launch with an error, and the open session continues |

**Several sessions in one project.** Sessions with the same container settings share the kept container.
Some settings differ between sessions although you changed nothing: in proxy mode each session has its own
proxy port, and on Linux each launch from [herdr](tools.md#herdr-terminal-workspace) has its
own socket. In these cases a second session cannot share the container, so exit the first session before
you start the second one. Launches that start at the same time wait for each other until the container is
ready. If Docker does not answer, a launch stops with an error: after 5 minutes for a single command, such as
`docker create`, or after 90 seconds while it waits for the container to become ready. An image build has no
time limit.

`keep_container = false` gives each session its own container, but the sessions are not independent. All
containers of a project share one sandbox home, and each new container resets the
[`tmpoverlay`](#how-overlay-works) directories in it, such as `~/.claude`, to the host's copy. Changes that an
open session made there are lost. On macOS, the setting also turns off the relay for tool sockets such as
herdr and kitty, and a launch with a tool in `mode = "enforce"` that needs one of these sockets fails.

**Container Naming:**

Containers are named `devsandbox-<project>-<hash>` where hash is derived from the project path:

- Same project directory always gets the same container
- Different directories with same project name get different containers

**Configuration:**

```toml
[sandbox.docker]
keep_container = true   # Keep container after exit (default)
keep_container = false  # Remove container on exit
```

**One-off Fresh Containers:**

Use `--rm` flag for ephemeral mode - sandbox state is removed after exit:

```bash
devsandbox --rm
```

This works for both backends:

- **Docker**: don't keep container after exit (fresh container each run)
- **bwrap**: remove sandbox home directory after exit

**Concurrent sessions.** The first bwrap launch for a project owns its persistent
overlay. A second launch started while that one is running cannot share those
directories, so it runs in *concurrent mode*: it reports
`Another session is active` at startup, gets its own session-scoped upper layer
stacked on the first session's state as a read-only lower, and discards that
upper when it exits. Reads see everything the first session has written; writes
do not survive. The designation runs under a lock held across the whole decision

- checking whether anyone else is here and registering as present are one
indivisible step - so exactly one of two launches started together owns the
persistent overlay, whichever wins the tie. A launch only owns it while no other
session holds the sandbox at all, including one that outlived the session that
started before it.

Sandbox state is removed only when no other session is still using it. Because a
concurrent session's lower layers are that state, deleting it would take the
running session with it; the removal is skipped and reported instead. The
worktree is removed on the same answer: when another session still holds the
sandbox, a `--rm --worktree` run leaves both the state and the checkout in
place, whether it was the primary session or a concurrent one.

**Managing Containers:**

```bash
# List all sandboxes including Docker container state
devsandbox sandboxes list

# Remove the containers of deleted projects
devsandbox sandboxes prune

# Force remove specific container
docker rm -f devsandbox-myproject-abc123
```

The `sandboxes list` command shows container state (running/stopped/exited) in the STATUS column, and `active` while a
session uses the container.

### How Docker Backend Works

The Docker backend:

1. **UID/GID Mapping**: Creates a container user matching your host UID/GID for proper file ownership
2. **Project Mount**: Mounts your project directory at its host path (read/write)
3. **Sandbox Home**:
   - **Linux**: Bind mount for consistency with bwrap
   - **macOS**: Named volume for better performance
4. **Tool Configs**: Mounts nvim, tmux, starship configs read-only from host
5. **Host mise Tools** (Linux hosts): Mounts `~/.local/share/mise/installs` read-only and seeds the versions into the sandbox on startup, so host-installed tools resolve without a reinstall (see [Tools: mise](tools.md#tool-management-with-mise))
6. **Proxy Support**: Uses `host.docker.internal` for proxy connections
7. **Tool Socket Relay** (macOS): The herdr and kitty proxy sockets cannot be bind-mounted into a named volume, so they reach the sandbox through a relay the shim runs over the stdio of a `docker exec` devsandbox owns; see [How the proxy socket reaches the sandbox](tools.md#how-the-proxy-socket-reaches-the-sandbox)

### Docker Image

devsandbox uses a Dockerfile-based workflow. On first run, a default Dockerfile is created at
`~/.config/devsandbox/Dockerfile` with:

```dockerfile
FROM ghcr.io/zekker6/devsandbox:latest
```

The image is rebuilt on every sandbox start. Docker layer caching keeps this fast when the Dockerfile
hasn't changed.

The base image (`ghcr.io/zekker6/devsandbox:latest`) includes:

- Debian slim base
- mise for tool management
- Node.js and the bundled coding agents (Claude Code, Pi, Codex, OpenCode)
- Common development tools (git, curl, bash, zsh)
- `devsandbox-shim`, which drops from container root to the sandbox user itself
- passt/pasta for network isolation (if needed)

Build-time npm and mise download caches are excluded from the image. Tools and caches created
inside the sandbox still use its persistent home. When building a derived image, clean download
caches in the same `RUN` instruction that installs the tools so they do not remain in earlier layers.

### Customizing the Image

Edit the default Dockerfile at `~/.config/devsandbox/Dockerfile` to add tools globally:

```dockerfile
FROM ghcr.io/zekker6/devsandbox:latest

# Add project-specific tools
RUN apt-get update && apt-get install -y postgresql-client

# Pre-install mise tools
RUN mise install node@20 python@3.12
```

The global Dockerfile produces a `devsandbox:local` image tag.

### Per-Project Dockerfiles

For project-specific customizations, point to a different Dockerfile in `.devsandbox.toml`:

```toml
[sandbox.docker]
dockerfile = "Dockerfile.devsandbox"
```

Per-project Dockerfiles produce a `devsandbox:<project-name>-<hash>` image tag.

### Manual Image Build

Build the image without starting a sandbox:

```bash
devsandbox image build
```

### Platform Differences

This table compares bwrap with Docker. For native macOS behavior, see [Seatbelt setup and limitations](getting-started/seatbelt.md).

| Feature | Linux (bwrap) | Linux (docker) | macOS (docker) |
| --------- | --------------- | ---------------- | ---------------- |
| Sandbox home | Bind mount | Bind mount | Named volume |
| File performance | Native | Near-native | Slower (volume) |
| .env hiding | Overlay | Volume mount | Volume mount |
| Network isolation | pasta | HTTP_PROXY | HTTP_PROXY |
| Host integration | Full | Via mounts | Via mounts |

### macOS Docker Environments

#### Supported Runtimes

| Runtime | Notes |
| --------- | ------- |
| [Docker Desktop](https://docs.docker.com/desktop/install/mac-install/) | Official Docker runtime. Best compatibility. |
| [OrbStack](https://orbstack.dev/) | Lightweight alternative. Faster startup, lower resource usage. |
| [Colima](https://github.com/abiosoft/colima) | Free, open-source. Uses Lima VMs. |

All three provide a Docker-compatible daemon. devsandbox auto-detects the Docker socket location (see [tools.md](tools.md#docker) for socket detection details).

#### Recommended Resources

Docker Desktop (or equivalent) should be configured with at least:

- **RAM**: 4 GB+
- **CPUs**: 2+

These are Docker Desktop minimum allocations. devsandbox containers use these resources but can be further constrained via `[sandbox.resources]` in your config. The container limit cannot exceed what Docker Desktop allocates. Lower values work but may slow builds and tool installations inside the sandbox.

#### Volume Performance

On macOS, the sandbox home directory uses a **named Docker volume** instead of a bind mount. This is necessary because bind mounts on macOS go through a virtualization layer (VirtioFS or gRPC-FUSE) that can be 2-5x slower than native filesystem access.

Named volumes store data inside the Docker VM's filesystem, providing near-native performance for operations like `npm install`, Go builds, and other I/O-heavy tasks. The tradeoff is that volume contents are not directly accessible from the macOS Finder - use `devsandbox sandboxes list` to view sizes and `devsandbox sandboxes prune` to reclaim space. To see Docker volumes directly: `docker volume ls | grep devsandbox`.

#### File Watching Limitations

File watching (inotify) across the macOS ↔ Docker boundary can be unreliable. If your dev server doesn't detect file changes, configure it to use polling:

```bash
# Next.js / webpack
WATCHPACK_POLLING=true devsandbox npm run dev

# Vite
devsandbox - npx vite --force

# Generic: set CHOKIDAR_USEPOLLING for chokidar-based watchers
CHOKIDAR_USEPOLLING=true devsandbox npm run dev
```

### Docker Socket Forwarding Security Warning

When `[tools.docker] enabled = true`, the sandbox gains filtered access to the host
Docker daemon. The proxy allows:

- **Read operations**: List all containers, images, volumes, and networks on the host
- **Exec/attach**: Execute commands inside ANY running container on the host

This is **intentional** - it enables Docker-in-Docker workflows. However, it
effectively grants the sandbox **host-level access via Docker**, which is often
equivalent to root. **Only enable this for trusted code.**

Container creation, deletion, and image manipulation are blocked by the proxy filter.

### Known Limitations (Docker)

- **No pasta network**: Network isolation uses HTTP_PROXY instead of pasta
- **Proxy filtering**: Proxy mode with request filtering is supported via per-project Docker networks
- **.env hiding**: Uses Docker volume mounts (`-v /dev/null`) to hide `.env` files - no special privileges required
- **macOS file performance**: Named volumes are slower than native filesystem
- **inotify limitations**: File watching may be less reliable on macOS
- **No nested Docker**: Cannot run Docker commands inside the sandbox

## Limitations

### Bwrap Backend (Linux)

- **Linux only** - Uses Linux-specific namespaces and capabilities
- **User namespaces required** - Most modern distros have this enabled
- **No nested containers** - Running Docker inside the sandbox is not supported
- **Some tools may break** - Tools that require specific system access may fail
- **Overlay requires kernel support** - Unprivileged overlayfs (inside user namespaces) requires kernel 5.11+
- **Resource limits need systemd** - `[sandbox.resources]` requires cgroup v2 and a systemd user manager with the relevant controllers delegated; without limits configured, none of that is needed

### Docker Backend (All Platforms)

- **Docker required** - Docker Desktop or Docker Engine must be installed and running
- **No pasta network** - Uses HTTP_PROXY for network isolation instead
- **Performance on macOS** - File operations may be slower due to volume mounts
- **Image build** - First run builds the image from a Dockerfile (requires downloading the base image ~200MB)

## See Also

- [Proxy Mode](proxy.md) - network isolation and traffic inspection
- [Tools](tools.md) - how development tools are made available inside the sandbox
- [Configuration](configuration.md) - config file reference, custom mounts, overlay settings
- [Use Cases](use-cases.md) - workflows and shell setup

[Back to docs index](index.md) | [Back to README](https://github.com/zekker6/devsandbox/blob/main/README.md)
