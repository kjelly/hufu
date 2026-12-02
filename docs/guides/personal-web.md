# Personal Web console
> Status: active
> Authority: guide
> Verified-Commit: —
> Supersedes: —
> Superseded-By: —

Run `hufu serve` from the project directory on a machine that stays on. Use the
same OS account and Hufu state root as your CLI runs so the console can find
your teams and earlier results.

Set `HUFU_WEB_PASSWORD` to a strong password of at least 16 characters in your
shell or service environment, then run:

```sh
hufu serve
```

The default listener is `127.0.0.1:8484`. Open `http://127.0.0.1:8484` on the
host and sign in as `hufu` with that password.

Use `--host` to choose an IPv4 or IPv6 address and `--port` to choose the port.
To listen on every IPv4 interface on port 9000, run

```sh
hufu serve --host 0.0.0.0 --port 9000
```

Connect using the host's reachable IP or DNS name. For IPv6, pass an address
without brackets, such as `--host ::1`. The listener uses HTTP with Basic
Authentication, so restrict network access and use an HTTPS proxy when
credentials traverse the network.

For access over a private HTTPS connection, you can keep the default loopback
listener and use Tailscale Serve on the host

```sh
tailscale serve --bg http://127.0.0.1:8484
```

Use the HTTPS URL printed by Tailscale from a device on your tailnet. Keep the
proxy private. The account can run all discovered teams with the host
account's Hufu configuration and permissions.

Select a team and submit a prompt in **New task**. You can queue more prompts
while another task runs. The host starts tasks in submission order, one at a
time, in unattended mode. Each run or resume has a one-hour runtime budget.
Closing the browser leaves the task running. Another device can open the same
task from **Web tasks**. Each project's queued jobs run when `hufu serve` is
bound to that project.

Use **Cancel** to remove a queued or waiting task from the queue. A running task
shows `cancelling` until its Hufu process exits. If it completed before the
cancellation took effect, the console shows the recorded outcome.

When a run reaches its budget during provider quota cooldown, the console can
show `waiting` with a local wake-up time. This job holds its place at the front
of the queue across server restarts. The server checks that the saved run can
resume before waiting and again when the cooldown expires. A task can wait up to
eight times and 24 hours in total. If the budget runs out, the console shows
the recorded partial outcome and a command for manual resume.

**History** browses the current project's registered team workspaces and
includes previous sessions on other branches. It can show the saved final
response, subtasks and reports when available. Refresh to include results
completed since the page loaded. The queue is stored in
`<stateRoot>/web/jobs.sqlite`. Hufu keeps the newest 200 terminal Web jobs per
project and preserves any interruption awaiting acknowledgment. The canonical
result history has its own workspace retention policy. The console includes
legacy JSON history and keeps those files read-only except when acknowledging
a legacy interruption.

On restart, Hufu checks the recorded invocation of a task that was running.
When it finds a recorded outcome, it settles the job automatically. If it
cannot confirm the outcome, the job becomes `interrupted` and the queue
pauses. Check that the previous Hufu process has stopped and inspect its
[saved state and recovery options](operator-journeys.md#c-recover-after-interruption).
Restart from the same project with `hufu serve --acknowledge-interrupted`.
Acknowledging verifies that the workspace lock is free, then allows the queued
jobs to proceed. The interrupted task stays in history. An unresolved task in
another project prevents startup when both projects share a state root.
