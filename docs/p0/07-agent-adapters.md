# P0-07 · Desktop agent capabilities

**All 16 desktop results remain `unverified`.** On 2026-12-27 the Windows amd64 host reported `codex-cli 0.179.0` and `agy` version `1.6.4`. The latter differs from the 1.6.1 planning baseline. Both shipping adapters refuse writes. No account, session, message, desktop database or GUI was opened for this check.

## Read-only reproduction

Use Go 1.27.5 with `CGO_ENABLED=0` in `daemon` and a private scratch directory for `TEMP`, `TMP` and `GOTMPDIR`. Put the intended CLI installations first on PATH.

```powershell
go run ./cmd/pane-agent-probe
go test -count=1 -v ./internal/agent/...
```

The probe used `codex --version`, `codex --help`, `codex app-server --help`, `agy --version`, `agy --help` and `agy help acp`. It copies only numeric versions and allowlisted feature names into the [v1 matrix](../../shared/protocol/agent-events.schema.json). A separate `agy help conversations` inspection listed `list`, `clean` and `compact`. None of those commands ran. Neither CLI was asked for session history or credentials.

Each command has five seconds and a shared 64 KiB capture limit across stdout and stderr. Overflow cancels the process and discards the entire result. `TestProbeOutputLimit` exercised a subprocess attempting 8 MiB on stderr and one writing a combined 65,537 bytes. Both stopped without returning partial evidence. An exact 65,536-byte write fit.

<details>
<summary>Exact sanitized pane-agent-probe output</summary>

```json
{"kind":"capabilities","codex":{"version":"0.179.0","limitations":"CLI help lists app-server, remote-control, resume, queue, daemon, proxy, generate-json-schema, --listen, --stdio, --ws-auth. Desktop App Server ownership and turn/steer with expectedTurnId unverified. Desktop writes disabled.","list_sessions":"unverified","live_progress":"unverified","continue_session":"unverified","notifications":"unverified","approval":"unverified","create_task":"unverified","interrupt":"unverified","send_attachment":"unverified"},"antigravity":{"version":"1.6.4","limitations":"CLI help lists acp, conversations, --conversation, --project, remote-control, --stdio. ACP cannot load desktop-saved sessions. Sidecar agentapi not advertised in CLI help. Desktop writes disabled.","list_sessions":"unverified","live_progress":"unverified","continue_session":"unverified","notifications":"unverified","approval":"unverified","create_task":"unverified","interrupt":"unverified","send_attachment":"unverified"}}
```

</details>

Codex advertises an experimental App Server, daemon and proxy tooling, schema generation, transport and authentication flags. No server was started or attached. The CLI session commands provide no evidence that this desktop authorizes shared control. Antigravity advertises ACP over stdio, local conversations, project selection and remote control. ACP cannot load desktop-saved sessions. This version's top-level help did not advertise Sidecar `agentapi`. Whether a separate desktop Sidecar can address an original conversation remains open.

## Desktop results and P4 acceptance

Use `native_app` only after the operation succeeds in Pane and the original desktop reflects it. Record verified external completion as `official_entry` or `remote_desktop`. Use `failed` for a tested failure and `unverified` for missing evidence. A launch button alone earns no completion status.

| Capability | Codex 0.179.0 | Antigravity 1.6.4 | Missing evidence and P4 test |
| --- | --- | --- | --- |
| `list_sessions` | unverified | unverified | Find desktop history in two projects, including two conversations with identical names. Check IDs and owning instances. CLI history and ACP cannot establish desktop ownership. |
| `live_progress` | unverified | unverified | Compare desktop output and all four states during work, reply, approval and completion. Mark disconnected state stale. |
| `continue_session` | unverified | unverified | Resume an idle test conversation and separately steer an active turn. Confirm one message and reply in the original desktop thread. Exercise a simultaneous desktop turn change. |
| `notifications` | unverified | unverified | Produce all three event types from each desktop and measure [phone delivery and catch-up](09-notifications.md). Count official notifications separately. |
| `approval` | unverified | unverified | Show the exact request and race a freshly verified phone decision against desktop handling. Confirm one resolution and suppression of old prompts. |
| `create_task` | unverified | unverified | Explicitly choose a workspace and create one distinct test conversation there. Check that all old threads remain intact. |
| `interrupt` | unverified | unverified | Run two tasks. Interrupt only the selected main task, then continue in its original conversation. |
| `send_attachment` | unverified | unverified | Have the intended conversation read actual image and document contents after upload. |

Use disposable sessions only after authorization for the desktop and phone trial. For Codex, identify the supported App Server that owns the original thread. Verify the thread and `turn/steer` with its `expectedTurnId` on that server. For Antigravity, separately check Sidecar `agentapi` access, original desktop ID lookup, conditional `send-message` and explicit `new-conversation`. Recheck on account, installation or version changes.

## Write boundary and fallback

`Adapter.Write` takes the authenticated device, an operation binding and the selected session. The dispatcher must reauthorize every call. The guard compares agent, instance, exact absolute workspace, immutable session ID and turn against a trusted live source. Project and display name are hints only. This prototype refuses a continuation without a confirmed turn, including an idle session with no turn. Only explicit creation targets a workspace without a session.

After authorization, binding validation and capability checks, the adapter looks for the device's existing key before inspecting the live turn. The [operation ledger](08-idempotency-and-recovery.md) verifies the effective arguments and deadlines even on retry. A new key requires live inspection, a reservation before submission and an atomic check of the original target at submission. An approval also requires fresh user verification and a claim on the six-field reference. No such live backend is installed. No private database edits, autonomous launch or substitute conversation are available.

`TestReceiptBeforeLiveTurn` advanced the simulated desktop turn after a successful submission and after an ambiguous one. Each retry returned its original `succeeded` or `uncertain` receipt with one inspection and one submission total. Changed content produced `idempotency_conflict`, an expired retry produced `expired`, and a fresh key aimed at the stale turn was refused. An uncertain receipt still requires reconciliation.

The tests pass the serialized matrix through the scheduler's embedded schema validator. A controlled desktop and real SQLite ledger exercise wrong IDs, paths and turns, Codex steering, stale approvals, ACP refusal, explicit creation, duplicate keys and ambiguous submission. They send no host prompts.

On refusal the UI receives a reason, project, session name, an official guide and a remote desktop alternative. Keep these labels out of logs. After an explicit user choice, guide the user to [Codex remote connections](https://learn.chatgpt.com/docs/remote-connections) or [Antigravity remote control](https://antigravity.google/docs/remote-control/), or the [original desktop](10-lid-and-login.md). In P4 check availability and same-session navigation on the paired phone before crediting either external route.
