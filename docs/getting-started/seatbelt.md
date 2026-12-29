# Seatbelt backend (experimental)

Run native macOS command-line tools without Docker, a VM, or a container image:

```sh
cd ~/projects/my-app
devsandbox --isolation=seatbelt --proxy pi
```

Install the macOS versions of your tools on the host first. Seatbelt does not run Linux binaries or install the tools bundled in the Docker image. It uses `/usr/bin/sandbox-exec` to apply a deny-by-default macOS Seatbelt policy before starting the command.

Seatbelt is explicit-only. `--isolation=auto` still selects Docker on macOS and bwrap on Linux. You can also opt in through your host configuration:

```toml
[sandbox]
isolation = "seatbelt"
```

## Experimental status

`sandbox-exec` is deprecated, and its SBPL policy language is not a supported third-party API. Apple may change behavior across macOS releases. Maintaining these profiles is a compatibility and security risk, not a supported substitute for Apple's App Sandbox entitlements. See [Apple DTS on sandbox-exec](https://developer.apple.com/forums/thread/661939).

[OpenAI Codex](https://github.com/openai/codex) and [Anthropic sandbox-runtime](https://github.com/anthropics/sandbox-runtime) also use Seatbelt for native macOS sandboxing. They are useful implementation references, not evidence that devsandbox's policy has the same permissions or guarantees.

The startup policy permits both `hw.pagesize` and `hw.pagesize_compat`. macOS libc uses the latter for `getpagesize()` and `sysconf(_SC_PAGESIZE)`; denying it can make zsh exit with status 1 or Rust tools such as mise panic while allocating a guard page. These are named read-only grants, not unrestricted sysctl access.

The policy also permits the named queries that `gethostname`, `getifaddrs` and `getloadavg` use, and the CPU and macOS version names. The workload can therefore read your host name, the addresses of your network interfaces and the system load. It cannot read the process list of the host.

The baseline includes read-only grants for `/var/select/sh` and `/var/select/developer_dir`, including their `/private/var` spellings, plus `file-test-existence` for the developer selectors. These rules do not expose the surrounding directory tree. Apple's in-sandbox developer-selector lookup can still fail on macOS 15.7.3 even when Command Line Tools are installed.

To avoid that lookup, devsandbox queries `/usr/bin/xcode-select -p` on the host before each launch and passes the selected directory as `DEVELOPER_DIR` into the sandbox. The query has a five-second timeout and a scrubbed environment, retaining only standard PATH/locale settings and the host's `DEVELOPER_DIR` override. An explicit sandbox environment setting or passthrough for `DEVELOPER_DIR` takes precedence, including an explicitly empty value. No system selection is changed, no developer tools are installed, and the selection grants no filesystem permissions.

The sandbox can read the Command Line Tools in `/Library/Developer` and each Xcode in `/Applications` whose name starts with `Xcode`, such as `Xcode.app`, `Xcode_26.6.app` or `Xcode-beta.app`. It can also read `/Library/Preferences/com.apple.dt.Xcode.plist`, where Xcode records that you accepted its license, because Apple's tools do not start without that record. If you select a toolchain in another place, Apple's developer tools, including `/usr/bin/git`, fail in the sandbox with `invalid DEVELOPER_DIR path`.

If discovery fails, devsandbox reports it as an informational message and continues so non-developer commands can still run. Apple developer tools may then fail during selection. Use verbose output or the wrapper log to inspect the discovery error.

Linux tests can compile both Darwin architectures, but cannot validate macOS enforcement. Actual filesystem, network, service-access and process behavior must be tested on macOS before relying on this experimental backend.

## Files and private home

System roots and selected tool sources are readable. The system roots include `/usr`, `/opt/homebrew`, `/Library/Frameworks`, `/nix/store` and `/nix/var/nix/profiles`. The root directory `/` itself is readable for macOS dyld/libignition startup; this permits listing its entries, not recursively reading their contents. Without that literal-directory grant, the preflight can abort before `/usr/bin/true` starts. The project and a private native `HOME` are writable, subject to the denials below. The rest of your host home is not generally accessible. Selected host tool sources remain accessible read-only at their original paths so absolute shebangs can find their interpreters.

Ancestors of explicitly readable or writable paths permit metadata queries so tools such as Git can resolve absolute paths. For example, a project under `/Users/name/projects/repo` permits metadata queries on `/Users`, `/Users/name`, and `/Users/name/projects`. These literal grants do not permit listing those directories, reading sibling files, or writing outside the existing writable roots. Read hiding explicitly denies metadata as well as contents, including for ancestors of nested tool-source grants. This covers denied host paths, hidden `.env` paths, and hidden `.devsandbox.toml` paths. Seatbelt's operation-specific rules take precedence over operation-class rules, so a broad `file-read*` denial alone does not counter an explicit metadata grant.

Seatbelt compares a path with the spelling that the volume stores, byte for byte, while the usual macOS volume opens a file under any letter case. devsandbox resolves symlinks and corrects the letter case of the project path, your home directory, tool sources and mount rule paths before it writes the policy. A project that you enter as `~/code/app` and a rule for `~/documents` thus work when the disk has `~/Code/App` and `~/Documents`. To read a stored name, devsandbox lists the parent directory. If it cannot read the name there, the launch stops with the error.

The native home lives in separate sandbox state whose name ends in `-seatbelt`. It does not reuse a Docker volume or bwrap home. This is a copied home, not a mount namespace or a kernel overlay filesystem:

| Mode | Native behavior |
| --- | --- |
| `split`, the default | Config copies refresh from the host on each launch. Nested persistent data and caches survive the refresh. |
| `overlay` | Copies are seeded once and remain writable. Later host changes do not merge into them. |
| `tmpoverlay` | Copies refresh on each launch, discarding changes from the previous run. |
| `readonly` | Config copies refresh on each launch. Read-only data and installations can use host-backed links. All remain read-only to the workload. |
| `readwrite` | Rejected, globally and per tool. |

File bindings requested as overlays become read-only, matching the existing builder behavior. Agent seed files such as Claude's `.claude.json` remain persistent and writable. Missing optional tool paths are not copied. Writes elsewhere in the private home persist unless they fall under a declared temporary binding. A temporary tool config does not make the whole home temporary.

Read-only installations such as `~/.local/bin` and Claude's installed binaries use host-backed links instead of payload copies. Under the default `split` mode, existing mise versions are also linked read-only into the private data directory; missing host versions are seeded on later launches. Existing private version directories are preserved, and newly installed sandbox-only versions remain private and writable. Configuration and writable state are still copied. Explicit `overlay` and `tmpoverlay` modes retain their copy behavior for mise data.

Shared installations reflect host changes, so removing a host version can leave its link unusable. Persistent copies do not merge later host changes. On APFS a copy is a copy-on-write clone of the host file, so it uses disk space only after one side changes. On another file system, or across volumes, the files are copied and can use significant disk space.

`.env` hiding and `.devsandbox.toml` visibility use policy denials rather than empty-file masks. A denied file returns a permission error instead of reading as an empty file. Matching is case-insensitive. Existing protected project symlinks also protect their resolved targets; an unresolvable protected path aborts the launch. The settings remain [`hide_env_files` and `config_visibility`](../configuration.md#sandbox-settings); disabling hiding deliberately exposes those secrets.

The child environment is scrubbed rather than inherited wholesale. The proxy credential is passed in the environment, never in process arguments. Seatbelt reserves `HOME`, `PATH`, `TMPDIR`, `SHELL`, and variables starting with `XDG_`, `DEVSANDBOX`, `DYLD_`, or `GIT_`; attempts to override them through environment passthrough, explicit environment settings, or extra proxy variables fail.

## Custom mounts

Seatbelt restricts a path where it is. It cannot show a path at another place or keep a second copy of it, so two of the [mount modes](../sandboxing.md#custom-mounts) apply and the other three stop the launch:

| Mode | Native behavior |
| --- | --- |
| `readonly` | The matched host path is readable at its own location and cannot be written. Inside the project, the rule makes the path read-only. |
| `hidden` | The matched path cannot be read or written. A directory match hides everything below it. |
| `readwrite`, `overlay`, `tmpoverlay` | Rejected. |

A rule for `~/.config/myapp` makes `/Users/you/.config/myapp` readable. It does not copy the directory into the private home, so a tool that looks below `$HOME` does not find it. Give the tool the host path.

A `readonly` rule is not applied to a symlink in the project or the private home that leads out of that directory. Sandboxed code can plant such a link, so devsandbox skips the rule and reports it. A `hidden` rule follows the link and hides the target too. A rule that matches a directory which contains the sandbox state stops the launch. `~/**` is such a rule with the default sandbox location.

## Git

The default `readonly` mode prepares sanitized, read-only metadata snapshots for repositories discovered beneath the project at launch, including registered linked worktrees and nested regular repositories. On APFS a snapshot shares its data with the repository, so a large object store adds almost no launch time or disk space. Linked worktrees use their own HEAD and index with the shared repository metadata. Original metadata remains inaccessible. Snapshot refs are fixed at launch, so host commits and ref changes do not appear until the next launch.

A protected `git` command wrapper chooses the snapshot for each invocation, including `git -C`. It does not export a project-wide `GIT_DIR` or `GIT_WORK_TREE`, so changing into a nested repository selects that repository rather than the outer one. Fresh `git init` and `git clone` operations are not redirected into an existing snapshot. Credential sections, embedded remote URL credentials, and repository config includes are removed from the snapshots; per-worktree config is sanitized too.

Use `git` through the supplied PATH. Absolute Git paths, clients that inspect `.git` directly, and shell configuration that replaces the wrapper do not get snapshot routing; original metadata is still denied rather than exposed as a fallback. The wrapper provides routing, not the security boundary.

`--git-mode=disabled` permits ordinary writes to a regular project's `.git`, including local commits, without importing host Git authentication or configuration. Linked worktrees require `readonly`. Git `readwrite` credential sharing, arbitrary gitdir indirection, and creating worktrees through `--worktree` remain unsupported. Snapshot preparation rejects symlinked metadata it would read, and configuration or worktree-pointer files larger than 1 MiB.

## Network and macOS services

By default the workload cannot bind or listen on IP ports. Unix socket bind, connect, and accept operations are allowed only beneath the private `$TMPDIR` and `$XDG_RUNTIME_DIR`. Tools can use these directories for local IPC without gaining access to host SSH-agent or Docker sockets. Symlinks do not authorize socket targets outside those roots. Mach services are denied, including Keychain access, GUI `open` and AppleEvents integrations. The one exception is the directory service that answers user and group lookups, so `whoami` and `getpwuid` work. That service does not resolve host names. Named POSIX semaphores are allowed, because Python `multiprocessing` needs them. They share one namespace with host programs of the same user.

Without proxy mode, ordinary outbound IP connections and host name lookups are allowed. This is not an outbound destination filter and can include host loopback or LAN services.

With `--proxy`, the policy permits direct outbound IPv4 TCP only to the actual authenticated proxy port on localhost. IPv6 and UDP remain denied, including on that port. It does not permit every loopback port, and it does not permit host name lookups. A proxy client sends the name to the proxy, so a program that resolves a name itself fails. The proxy runs outside the sandbox and still applies its own [destination filters](../proxy.md#http-filtering). Without a restrictive filter, destinations blocked as direct connections may remain reachable through the proxy. Use `--filter-default=block` and allow rules if you need a destination allowlist.

A JVM opens dual-stack sockets by default and reaches `127.0.0.1` as `::ffff:127.0.0.1`, which the proxy rule and the loopback rule do not match. In proxy mode and with `allow_local_binding`, devsandbox therefore adds `-Djava.net.preferIPv4Stack=true` to `JAVA_TOOL_OPTIONS`, after a value that you pass in. Each JVM then prints `Picked up JAVA_TOOL_OPTIONS` when it starts, and it cannot use IPv6.

Node and OpenSSL-based clients work with the exported CA environment variables and need no more than the default policy.

### Opt-in settings

Two settings widen the policy. Both are off by default, because each one opens a path that does not go through the proxy:

```toml
[sandbox.seatbelt]
allow_local_binding = true
allow_trustd = true
```

`allow_local_binding` lets the workload listen on IP ports and connect to every loopback port. A dev server, Go's `httptest` and most test suites need it. In proxy mode the workload can then reach every service on your host's loopback interface directly.

The setting permits a listener on every local address, not only on loopback. Seatbelt accepts only `localhost` or `*` as the host of an address, and `localhost` does not match a dual-stack socket that binds `127.0.0.1`, which is what a JVM and many servers open. A server that binds `0.0.0.0` is thus open to other machines on your network. If they must not reach a port that the workload opens, use the macOS firewall.

`allow_trustd` lets the workload ask the macOS trust service to verify certificates. Go programs such as `gh` and `terraform` verify TLS through it, and so does each client that uses the system trust store. The trust service fetches revocation data for the workload, and those requests do not go through the proxy. With MITM in proxy mode, the system verifier must also trust the proxy CA. On macOS, Go [does not read `SSL_CERT_FILE`](https://pkg.go.dev/crypto/x509#SystemCertPool).

## Finding what the policy denied

A denied operation fails with `Operation not permitted` and no other detail. macOS writes each denial to the system log, and devsandbox tags each one with the sandbox name. Start this command in a second terminal on the host, then repeat the operation that failed:

```sh
log stream --style compact --predicate 'eventMessage CONTAINS "devsandbox-my-app-1a2b3c4d-seatbelt"'
```

The tag is `devsandbox-` and the sandbox name, which is the value of `DEVSANDBOX_PROJECT` inside the sandbox. Each line names the process, the operation and its target. This includes a path that devsandbox hides on purpose, such as an `.env` file.

## Unsupported features and lifecycle

Seatbelt rejects settings it cannot enforce rather than silently ignoring them:

- Mount rules with mode `readwrite`, `overlay` or `tmpoverlay`, and remapping outside the private home. See [Custom mounts](#custom-mounts).
- Memory, CPU or process caps under `[sandbox.resources]`.
- Port forwarding, including `port_forwarding.auto_detect`.
- Global or per-tool `readwrite` mount modes and multi-layer tool overlays.
- Creating worktrees with `--worktree`, arbitrary gitdir indirection, and Git `readwrite` credential sharing.
- A second native session for the same project while one is running.
- A policy that does not fit on a macOS command line, which has a limit of 1 MiB. Each hidden file and each mount rule match adds rules. The error gives the counts.

A program that applies its own Seatbelt sandbox does not work in this backend. macOS does not let a sandboxed process apply a second profile, so `sandbox-exec` exits with status 71 and `sandbox_apply: Operation not permitted`. The Codex CLI, Claude Code with its sandbox on, Bazel and `swift build` do this. Turn off the inner sandbox where the tool has a switch, for example `swift build --disable-sandbox`.

Optional active integrations, host-terminal integrations and shared-temp integrations are detached with an informational notice. Explicit requests for unsupported integrations fail. This includes host socket integrations rather than offering the filtered terminal proxies available on other backends.

Native launches appear in `devsandbox sessions` with or without proxy mode. Use `--name` for a chosen name, otherwise one is generated. The table identifies the `seatbelt` backend and marks forwarding unavailable. JSON records include `backend` and the workload PID, with no `network_ns`. Records are removed on exit, and stale records use the existing PID-based cleanup. `devsandbox forward` rejects native sessions before attempting any namespace operations.

On exit or cancellation, devsandbox kills the child process group. A child that detaches into its own session can survive, but retains its sandbox restrictions. Seatbelt shares the macOS kernel and provides neither a VM boundary nor a PID namespace. Process-group cleanup is not a guarantee that every descendant has exited.
