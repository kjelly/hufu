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

Select a team and submit a prompt in **New task**. The host executes it in
unattended mode with a one-hour runtime budget. Closing the browser leaves the
task running, and another device can open the same task from **Web tasks**.
One Web task can run at a time. Use teams that can run unattended with their
existing configuration. Interactive prompts, approvals, and cancellation stay
in the CLI workflow.

**History** browses the current project's registered team workspaces and
includes previous sessions on other branches. It can show the saved final
response, subtasks and reports when available. Refresh to include results
completed since the page loaded. Hufu keeps the last 50 Web submissions in its
private state directory. The canonical result history has its own workspace
retention policy.

If the server was terminated abruptly during a task, it displays the previous
submission as interrupted and pauses new submissions. Check that the previous
Hufu process has stopped and inspect its [saved state and recovery options](operator-journeys.md#c-recover-after-interruption).
Then restart from the interrupted task's project with
`hufu serve --acknowledge-interrupted` to re-enable submissions. Starting from
another project that shares the state root is blocked until that recovery check
is complete.
