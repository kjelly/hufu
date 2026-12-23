# SSH Tool Usage Guide

> Status: active
> Authority: guide
> Verified-Commit: `6ab9951`
> Supersedes: —
> Superseded-By: —

## Overview

The SSH tool in hufu allows agents to execute commands on remote hosts via SSH. It supports key-based authentication, connection reuse, SSH config integration, and comprehensive error diagnostics.

## Basic Usage

```yaml
- tool: ssh
  args:
    host: user@example.com
    command: "uptime"
```

## Parameters

| Parameter | Type | Required | Default | Description |
|-----------|------|----------|---------|-------------|
| `host` | string | ✅ | — | Remote hostname. **CRITICAL**: Use exact hostname from user (e.g., `offline-test-gpu`), NOT resolved IP. SSH config requires hostnames. |
| `user` | string | ❌ | — | SSH username. Can also specify as `user@host`. Priority: explicit `user` > `user@host` > SSH config. |
| `command` | string | ❌ | — | Command to execute (omit to test connectivity) |
| `port` | number | ❌ | 22 | SSH port (0-65535). Explicit port overrides SSH config. |
| `identity_file` | string | ❌ | — | Path to SSH private key file. Explicit file overrides SSH config. |
| `timeout` | number | ❌ | 30 | Timeout in seconds (max 600s) |
| `connection_reuse` | boolean | ❌ | false | Enable SSH connection reuse (ControlMaster) |
| `control_path` | string | ❌ | /tmp/hufu-ssh-%r@%h:%p | Custom ControlPath for connection reuse |
| `interactive` | boolean | ❌ | false | Enable interactive mode for password prompts. When true, SSH will prompt for passwords (sudo, SSH password auth) and use `ask_user` to request input from the user. |
| `password` | string | ❌ | — | Pre-provided password for SSH or sudo. ⚠️ **SECURITY WARNING**: Avoid using this in YAML files. Prefer `interactive: true` to let the agent prompt the user securely. |

### Parameter Priority

Parameters are resolved in this order (highest priority first):

1. **Explicit parameter** — Specified in tool call (e.g., `user: "admin"`)
2. **user@host format** — Username in host string (e.g., `admin@server.com`)
3. **SSH config** — From `~/.ssh/config`
4. **No default** — If not specified anywhere, SSH uses system default

Example:
```yaml
# Uses explicit user "root", port 2222 from config, identity from config
- tool: ssh
  args:
    host: server.example.com
    user: root
    port: 0  # 0 means "use config"
```

## Advanced Features

### Connection Reuse

Enable SSH connection reuse for faster subsequent connections to the same host:

```yaml
- tool: ssh
  args:
    host: user@example.com
    command: "uptime"
    connection_reuse: true
```

### Custom Identity File

```yaml
- tool: ssh
  args:
    host: user@example.com
    identity_file: ~/.ssh/id_ed25519
    command: "uptime"
```

### SSH Config Integration

The SSH tool automatically reads `~/.ssh/config` for:
- User
- Port
- IdentityFile
- ProxyJump
- HostName

## SSH Config Integration

The SSH tool automatically reads `~/.ssh/config` for:
- User
- Port
- IdentityFile
- ProxyJump
- HostName
- ForwardAgent

### Parameter Resolution Order

Parameters are resolved with this priority (highest first):

1. **Explicit parameter** — Specified in tool call
2. **user@host format** — Username embedded in host string
3. **SSH config** — From `~/.ssh/config`
4. **No default** — SSH uses system default if nothing specified

**Example**: If you specify `user: "root"` explicitly, it overrides both `admin@server.com` format and SSH config's `User admin` setting.

Example `~/.ssh/config`:
```
Host offline-test-gpu
    User kjelly
    Port 22
    IdentityFile ~/.ssh/id_ed25519

Host example.com
    User admin
    Port 2222
    IdentityFile ~/.ssh/id_ed25519

Host *.prod.example.com
    User deploy
    Port 22
```

### Usage Examples

```yaml
# Uses SSH config values for offline-test-gpu (User=kjelly, Port=22)
- tool: ssh
  args:
    host: offline-test-gpu
    command: "uptime"

# Explicit user overrides SSH config
- tool: ssh
  args:
    host: offline-test-gpu
    user: root  # Overrides SSH config's User=kjelly
    command: "uptime"

# Explicit port overrides SSH config
- tool: ssh
  args:
    host: offline-test-gpu
    port: 2222  # Overrides SSH config's Port=22
    command: "uptime"
```

## Interactive Mode (Password Authentication)

The SSH and SCP tools support password-based authentication via the `interactive` parameter:

```yaml
# SSH: Enable interactive mode for password prompts
- tool: ssh
  args:
    host: user@example.com
    command: "sudo apt update"
    interactive: true

# SCP: Enable interactive mode for password prompts
- tool: scp
  args:
    source: /workspace/file.txt
    destination: /remote/path/
    host: user@example.com
    interactive: true
```

When `interactive: true`:
1. SSH/SCP runs without `BatchMode=yes`, allowing password prompts
2. If a password prompt is detected (e.g., "password:", "sudo", "passphrase"), the agent uses `ask_user` to securely request input from you
3. The password is then provided via `sshpass` for the actual connection
4. **Password is cached for 5 minutes** in the SSH session manager for subsequent connections to the same host
5. **Session idle timeout**: SSH sessions are automatically closed after 30 minutes of inactivity

### Security Best Practices

**Preferred**: Use `interactive: true` to let the agent prompt you securely:
```yaml
- tool: ssh
  args:
    host: server.example.com
    command: "sudo systemctl restart nginx"
    interactive: true
```

**Avoid**: Embedding passwords in YAML files:
```yaml
# ⚠️ INSECURE: Password visible in plain text
- tool: ssh
  args:
    host: server.example.com
    password: "my-secret-password"
    command: "uptime"
```

### Use Cases

| Scenario | Recommended Approach |
|----------|---------------------|
| SSH password authentication | `interactive: true` |
| Sudo password on remote host | `interactive: true` |
| SSH key with passphrase | `interactive: true` (agent prompts for passphrase) |
| SCP file transfer with password | `interactive: true` |
| Automated scripts | Use SSH keys instead of passwords |
| CI/CD pipelines | Use SSH keys or secrets manager |

### How It Works

1. Agent attempts SSH/SCP connection with `interactive: true`
2. If stderr contains password prompt patterns ("password:", "sudo", "passphrase"), the agent detects it
3. Agent calls `ask_user` tool with a secure prompt: "SSH to server.example.com (user) requires password. Please enter:"
4. User provides password via TUI dialog
5. Agent retries using `sshpass -p <password>` (or `SSHPASS=<password> scp`) to provide the password
6. **Password is cached for 5 minutes** for subsequent connections to the same host
7. Connection succeeds or fails with appropriate error message

### Password Caching

When you provide a password via `ask_user`, it is **cached for 5 minutes** for that specific host. This means:

- ✅ **Second SSH connection to same host**: No password prompt (uses cached password)
- ✅ **SCP transfer to same host**: No password prompt (uses cached password)
- ⏰ **After 5 minutes**: Password expires, next connection prompts again
- 🔒 **Session-only**: Password is stored in memory only, cleared when hufu exits
- 🧹 **Idle timeout**: Sessions are automatically closed after 30 minutes of inactivity

Example workflow:
```yaml
# First connection: prompts for password
- tool: ssh
  args:
    host: server.example.com
    command: "uptime"
    interactive: true

# Second connection (within 5 min): uses cached password, no prompt
- tool: ssh
  args:
    host: server.example.com
    command: "whoami"
    interactive: true

# SCP transfer (within 5 min): uses cached password, no prompt
- tool: scp
  args:
    source: /workspace/file.txt
    destination: /tmp/
    host: server.example.com
    interactive: true

# Disconnect and clear cached password (optional)
- tool: ssh_disconnect
  args:
    host: server.example.com
```

### Managing Sessions

#### Viewing Active Sessions

Active SSH sessions are displayed in the TUI status bar and team info panel.

#### Disconnecting from a Host

Use the `ssh_disconnect` tool to manually close a session and clear cached credentials:

```yaml
- tool: ssh_disconnect
  args:
    host: server.example.com
```

This is useful when:
- You're finished with a host and want to clear cached passwords
- You need to reconnect with different credentials
- You want to free resources

#### Session Idle Timeout

Sessions are automatically closed after **30 minutes of inactivity** to free resources and clear cached credentials. The cleanup daemon checks every 5 minutes.

**Note**: `sshpass` must be installed on your system for password-based authentication to work. Install with:
- Debian/Ubuntu: `sudo apt install sshpass`
- RHEL/CentOS: `sudo yum install sshpass`
- macOS: `brew install sshpass`

## SCP File Transfer

### Upload (Local → Remote)

```yaml
- tool: scp
  args:
    source: /workspace/file.txt
    destination: /remote/path/
    host: user@example.com
```

### Download (Remote → Local)

```yaml
- tool: scp
  args:
    source: /remote/file.txt
    destination: /workspace/
    host: user@example.com
    direction: download
```

### Recursive Transfer

```yaml
- tool: scp
  args:
    source: /workspace/directory/
    destination: /remote/path/
    host: user@example.com
    recursive: true
```

### SCP Parameters

| Parameter | Type | Required | Default | Description |
|-----------|------|----------|---------|-------------|
| `source` | string | ✅ | — | Source file path |
| `destination` | string | ✅ | — | Destination path |
| `host` | string | ✅ | — | Remote host |
| `port` | number | ❌ | — | SSH port (0-65535). Explicit port overrides SSH config. If not specified, uses SSH config value only (no default). |
| `identity_file` | string | ❌ | — | SSH private key file |
| `timeout` | number | ❌ | 30 | Timeout in seconds |
| `recursive` | boolean | ❌ | false | Transfer directories recursively |
| `direction` | string | ❌ | auto | "upload" or "download" |

## Error Diagnostics

The SSH tool provides enhanced error messages with troubleshooting guidance:

### Authentication Failed
```
[SSH Error: Authentication Failed]

SSH authentication failed. Check:
- Identity file permissions (chmod 600)
- SSH agent forwarding (ssh-add -l)
- User@host format

Original error: Permission denied (publickey,password).
```

### Connection Refused
```
[SSH Error: Connection Refused]

SSH connection refused. Check:
- SSH daemon running on remote (systemctl status sshd)
- Correct port number
- Firewall rules

Original error: ssh: connect to host example.com port 22: Connection refused
```

### Host Unreachable
```
[SSH Error: Host Unreachable]

Host unreachable. Check:
- Network connectivity
- Hostname/IP correctness
- DNS resolution

Original error: ssh: connect to host example.com port 22: No route to host
```

### Timeout
```
[SSH Error: Timeout]

SSH connection timed out. Consider:
- Increasing timeout parameter
- Checking network latency
- Verifying host availability

Original error: ssh connection timed out
```

## Force-MCP Mode

When `--force-mcp` is enabled, SSH and SCP tools are blocked. Use MCP servers instead:

```bash
hufu --force-mcp @my-team "ssh into remote"
# Error: ssh tool is blocked by --force-mcp. Use an MCP server for SSH operations instead.
```

## Session Tracking

Active SSH sessions are tracked and displayed in the TUI:

- **Status Bar**: Shows "SSH: N active" when sessions are present
- **Team Info Panel** (press `i`): Displays active SSH session count

**Important**: Sessions represent **currently-executing SSH commands**, not persistent connections.

Session lifecycle:
1. Created when `executeSSH()` starts
2. Tracked in SSHSessionManager during command execution
3. Closed automatically when command completes (via defer)

The session count shows how many SSH commands are running **concurrently**.
This is useful for:
- Monitoring parallel SSH operations
- Audit trail (which agents connected to which hosts)
- Debugging stuck or long-running commands

For persistent SSH connections, use the `connection_reuse` parameter (ControlMaster),
which keeps the underlying SSH socket open for subsequent commands.

Sessions are automatically created when SSH connections are established and closed when commands complete.

## Audit Logging

All SSH connections are logged to the audit log:

- **Location**: `workspace/logs/audit/audit-{date}.jsonl`
- **Fields**: timestamp, team, agent, host, command, exit_code, duration_ms

Example log entry:
```json
{
  "timestamp": "2026-05-20T10:30:00Z",
  "team": "my-team",
  "agent": "developer",
  "tool": "ssh",
  "action": "ssh_connection",
  "input": "host=user@example.com, command=uptime",
  "result": "exit_code=0, duration_ms=150"
}
```

## Security Considerations

1. **Batch Mode**: SSH tool uses `BatchMode=yes` — no password prompts
2. **Key-Based Auth**: Requires SSH keys or established agent
3. **Host Key Checking**: Uses `StrictHostKeyChecking=accept-new`
4. **Workspace Boundaries**: SCP transfers respect workspace limits
5. **Force-MCP**: Enterprise control via `--force-mcp` flag

## Examples

### Check Connectivity
```yaml
- tool: ssh
  args:
    host: user@example.com
```

### Run Command
```yaml
- tool: ssh
  args:
    host: user@example.com
    command: "docker ps"
```

### Multiple Commands (Connection Reuse)
```yaml
- tool: ssh
  args:
    host: user@example.com
    command: "uptime"
    connection_reuse: true

- tool: ssh
  args:
    host: user@example.com
    command: "df -h"
    connection_reuse: true
```

### Deploy Application
```yaml
# Upload files
- tool: scp
  args:
    source: /workspace/build/
    destination: /opt/app/
    host: user@example.com
    recursive: true

# Run deployment
- tool: ssh
  args:
    host: user@example.com
    command: "systemctl restart app"
```

## Troubleshooting

### "Permission denied (publickey)"
1. Check key permissions: `chmod 600 ~/.ssh/id_ed25519`
2. Verify key is loaded: `ssh-add -l`
3. Add key if needed: `ssh-add ~/.ssh/id_ed25519`

### "Connection refused"
1. Check SSH daemon: `systemctl status sshd` on remote
2. Verify port number (default 22)
3. Check firewall rules

### "Host key verification failed"
1. Remove old host key: `ssh-keygen -R hostname`
2. Reconnect to accept new key

### SCP Transfer Fails
1. Verify remote directory exists
2. Check write permissions
3. Use absolute paths

## Restricted SSH Mode (Hardened)

Restricted SSH mode enforces operator-managed target inventories, pinned host
keys, strict structured operations, task-bound mutation authorization, and
centralized denial of conflicting tools (`bash`, `sudo`, `scp`,
`ssh_disconnect`, `golang`, `wait_for`, terminal tools, and network fetch
tools). It reuses the built-in `ssh` tool without introducing a separate SSH
action provider.

Legacy teams that do **not** enable `restricted-ssh` keep the existing
`host`/`command`/`accept-new` behavior. Once enabled at either the operator
(`hufu.yaml`) or team (`team.yaml`) level, the tool refuses to fall back to
legacy SSH, interactive password prompts, or free-form commands.

A task's first restricted-mode admission is recorded as a durable policy
binding. If an operator later disables `restricted-ssh`, that recorded
admission still governs the task: the `ssh` tool refuses legacy mode for it
(`no_downgrade`) instead of widening a task that was authorized under the
hardened runtime.

### Differences from Legacy Mode

| Behavior | Legacy mode | Restricted mode |
|----------|-------------|-----------------|
| Target selection | Free-form `host`, `user`, `port`, `identity_file` | Logical `target_id` from external inventory |
| Endpoint identity | Hostname resolved by the local resolver at connect time | Literal IP address from the inventory; hostnames and IPv6 zones are rejected when the inventory loads |
| Remote execution | Arbitrary `command` string | Fixed `operation_id` mapped to `remote_entrypoint` with JSON Schema-validated `params` over stdin |
| Host key verification | `StrictHostKeyChecking=accept-new` | `StrictHostKeyChecking=yes` with isolated `known_hosts` containing only pinned keys |
| SSH config / agent / reuse | Reads `~/.ssh/config`, allows `ControlMaster` & agent | `-F /dev/null`, isolated `HOME`, stripped `SSH_AUTH_SOCK`, forwarding/PTY/reuse/ProxyJump disabled |
| Password auth | `interactive` / `password` via `sshpass` | Disabled (`BatchMode=yes`, `PreferredAuthentications=publickey`) |
| Target scope | Unbounded | Intersection of operator, team, role, and task scope (default `max_targets: 1`; a higher cap requires explicit per-target task approval) |
| Mutations | Allowed with arbitrary command | Requires runtime-verifiable approval bound to task, target, operation, and params hash; the approval is reserved atomically immediately before the remote process starts, so concurrent duplicate calls cannot both execute |
| Retry on unknown outcome | Re-runnable | Latched (`mutation_outcome_unknown`); automatic retry blocked until reconciled |

Mutation approvals are task-bound and held in memory by the runtime that
constructs the coordinator. The `hufu` CLI does not yet expose a command to
grant them, so mutating operations are denied in CLI-driven runs. Keep
`allow_mutations: false` until an approval source is integrated.

### Configuration Examples

Operator policy (`hufu.yaml`):

```yaml
restricted-ssh:
  enabled: true
  inventory_path: /etc/hufu/ssh-inventory.yaml
  credentials:
    ops-staging-key: /etc/hufu/keys/staging_ed25519
  allowed_environments:
    - staging
  max_targets: 1
```

External inventory (`/etc/hufu/ssh-inventory.yaml`):

```yaml
version: "2026-12-22.1"
targets:
  - target_id: app-staging-1
    environment: staging
    endpoint: 192.0.2.10
    port: 22
    user: hufu-ops
    credential_ref: ops-staging-key
    host_keys:
      - "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA..."
    allowed_operations:
      - read_status
operations:
  - operation_id: read_status
    mode: read_only
    remote_entrypoint: /usr/local/bin/hufu-ssh-entry
    timeout_seconds: 30
    params_schema:
      type: object
      additionalProperties: false
      properties:
        service:
          type: string
```

Team policy (`team.yaml`):

```yaml
restricted-ssh:
  enabled: true
  allowed_targets:
    - app-staging-1
  allowed_operations:
    - read_status
  max_targets: 1
  allow_mutations: false
```

Agent frontmatter (explicit `tools:` is required; empty or `all` is rejected):

```yaml
tools: ssh
restricted-ssh:
  allowed_targets:
    - app-staging-1
  allowed_operations:
    - read_status
  max_targets: 1
```

The `restricted-ssh` section is decoded strictly at every layer — operator
`hufu.yaml`, team `team.yaml`, and agent frontmatter: an unknown or duplicate
field, a value of the wrong type, or a non-mapping section is a configuration
error, not an ignorable extension. An invalid operator section rejects that
`hufu.yaml` layer before merging, so a typo cannot silently drop the operator's
narrowing and leave the wider team scope in force.

An explicitly empty narrowing list (`allowed_targets: []`, and likewise
`allowed_environments` or `allowed_operations`) is also an error at every
layer: omit the field to leave that layer unset. An empty list never widens a
scope.

The first time a task binds a target, the runtime records the effective
`PolicyVersion` and approved scope as a `policy_decision` event. A restarted
or resumed session recomputes the snapshot from that binding; if the
inventory version, a target or operation definition, or any policy layer
changed, the task fails closed with a policy-drift error instead of silently
rebinding to the new inventory. Start a new session to authorize the change.

Raising `max_targets` above 1 only takes effect together with explicit
per-target task approval (`approved_targets`). A higher cap alone is rejected
whenever more than one inventory target would be admitted, so adding a target
to the inventory cannot silently widen an existing task's scope.

### Denial Categories

| Category | Meaning |
|----------|---------|
| `invalid_arguments` | Malformed JSON, missing required fields, or duplicate JSON keys |
| `unknown_field` | Argument outside `target_id`, `operation_id`, `params` |
| `option_like_input` | Identifier starts with `-` or contains whitespace or `@` |
| `no_downgrade` | Attempted legacy override (`host`, `user`, `port`, `command`, `identity_file`, `proxy_jump`, `connection_reuse`, `control_path`, `interactive`, `password`, `ssh_config`), or the task was admitted under restricted SSH and the policy is now disabled |
| `target_not_allowed` | Target is not in the frozen policy snapshot intersection |
| `operation_not_allowed` | Operation is not permitted on the target in the snapshot |
| `params_schema_violation` | `params` failed the operation's JSON Schema validation |
| `mutation_unapproved` | Mutating operation lacks a matching runtime-verifiable approval |
| `approval_expired` | Mutation approval has passed its expiry time |
| `approval_replayed` | Approval belongs to another task, was already used, or is reserved by a concurrent call |
| `policy_revoked` | Target, operation, or approval is revoked in current inventory |
| `policy_drift` | Inventory version, target definition, operation definition, or the credential path resolved for an admitted target drifted from the task snapshot |
| `credential_invalid` | `credential_ref` is missing or does not map to a regular file |
| `host_key_mismatch` | Remote host key was unknown or changed; a read-only operation did not run (mutating operations are reported as `outcome_unknown` with `mutation_outcome_unknown` instead) |
| `tool_conflict` | Agent or call attempted to use a conflicting tool (e.g. `bash`, `scp`, `sudo`) |
| `unknown_agent` | The call's agent identity does not resolve to a configured worker, so no role policy can be applied |
| `mutation_outcome_unknown` | Prior mutating call timed out, cancelled, disconnected, or ended with an ambiguous exit 255 after the client refused the connection; retry forbidden until reconciled |
| `network_blocked` | `--no-net` or the worker's `no-net` blocked a restricted SSH call before launch |
| `force_mcp_blocked` | `--force-mcp` blocked the built-in `ssh` tool |

### Execution Outcomes

Each coordinator writes restricted SSH decisions to its own workspace under
`logs/audit/`. Loading or closing another team leaves that log open. Extra
model workers share the parent team's log. If the log cannot be opened,
restricted mode stops during initialization before any SSH operation.

Every decision record carries one execution outcome: `not_executed`,
`executed_succeeded`, `executed_failed`, or `outcome_unknown`. OpenSSH exits
255 for its own client-side failures. A refusal that names an auth or
connectivity failure (`Permission denied`, `Connection refused`, or `No route
to host`) is recorded as `not_executed` for a read-only operation, because the
remote entrypoint never ran. A remote entrypoint can print the same text and
exit 255, so a mutating operation stays ambiguous: it is recorded as
`outcome_unknown`, latched as `mutation_outcome_unknown`, and cannot be retried
automatically. Any other remote exit status is `executed_failed`.

A mid-flight transport disconnect (exit 255 without an explicit client-side
refusal) also reports `outcome_unknown`; mutating operations are latched the
same way.

### Remote Deployment Requirements

Client-side hardening alone **cannot** guarantee that a remote account does not
open lateral connections or run unauthorized commands if compromised. Operators
deploying restricted SSH must also enforce server-side controls:

1. **Dedicated low-privilege remote account** with no interactive shell and no
   unrestricted `sudo`.
2. **Forced command and key options** in `authorized_keys` (for example
   `command="/usr/local/bin/hufu-ssh-entry",no-port-forwarding,no-X11-forwarding,no-agent-forwarding,no-pty,restrict`).
   The entrypoint must parse the JSON payload from stdin without shell
   interpolation and validate operations and parameters again server-side.
3. **Network egress isolation** on the target host / bastion so the remote
   account cannot reach unauthorized internal endpoints.

See [OpenSSH `ssh_config`](https://man.openbsd.org/ssh_config) and
[OpenSSH `sshd` `AUTHORIZED_KEYS` format](https://man.openbsd.org/sshd#AUTHORIZED_KEYS_FILE_FORMAT).

### Migration from Legacy Mode

1. Create an external inventory YAML with unique `target_id` entries, pinned
   `host_keys`, `credential_ref` names, and strict `params_schema` definitions.
2. Deploy the forced remote entrypoint script on target hosts and restrict
   `authorized_keys`.
3. Change agents from `tools: all` or `bash`/`scp`/`ssh` to explicit `tools: ssh`
   (plus read-only workspace tools if needed).
4. Enable `restricted-ssh.enabled: true` in `hufu.yaml` and/or `team.yaml`.
5. Update prompts to call `ssh` with `target_id`, `operation_id`, and `params`.
