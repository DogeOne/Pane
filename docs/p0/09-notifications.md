# P0-09 · Direct notifications and reconnect

**A disconnected phone gets no immediate Pane alert.** The PC retains a bounded per-device history. A verified direct connection is required to deliver it. There is no push provider, signaling delivery, relay queue or wakeup request.

## Local evidence

Windows amd64, 2026-12-27, Go 1.27.5, `CGO_ENABLED=0` and `modernc.org/sqlite v1.64.0`. From `daemon` with isolated `TEMP`, `TMP` and `GOTMPDIR`, run

```powershell
go test -count=1 -v ./internal/events/...
go test -count=5 -shuffle=on ./internal/events/...
```

| Test | Observed result |
| --- | --- |
| `TestOnlineDisconnectAndDirectReplay` | A simulated authenticated LAN path passed the real route guard. The in-process sink received one online completion. Reusing the key delivered nothing further. A route change stopped delivery of a reply while SQLite retained it. Reconnection after sequence 1 returned sequence 2 with `delayed=true`. A wrong device and a foreign event failed. Desktop handling between query and send suppressed an approval. A live approval passed. Going offline canceled in-flight delivery. |
| `TestWireAndDirectOnly` and `TestCatchUpWire` | The scheduler validated control envelopes against the embedded [event schema](../../shared/protocol/agent-events.schema.json) and sibling approval target. The ledger, JSON encoder, decoder and SQLite checks rejected push and relay attempts. Missing, extra or invalid approval references, wrong kinds, duplicate keys and unsafe cursors failed validation. |
| `TestConcurrentDeduplication` | 32 callers publishing one key obtained the same ID and sequence 1. Exactly one caller created the event. The next distinct key received sequence 2. |
| `TestPublishDirectCommitOrder` | While the approval check for 1 was blocked, completion 2 committed. The sink received 1 then 2 on success, only 2 after suppression or a failed first send, and neither after route revocation. |
| `TestCloseDrainsBeforeReopen` | In five cases, shutdown canceled live and replay callbacks, rejected new deliveries and kept the same database locked until a deliberately slow callback returned. Reusing the guard and sink after reopening yielded `[2]` for a canceled approval check and `[1, 2]` for a send already underway. A second live call queued behind the blocked approval exited on cancellation. After reopening, only sequence 3 reached that sink. |
| `TestDedupePayloadConflict` | Separate copies of an identical approval returned the same receipt. Reusing its key for version 2, changed expiry, session, agent or event type returned `ErrConflict`. The next distinct key received sequence 2. |
| `TestDirectDeviceMismatchBeforePublish` | An incorrect device could neither publish a new key nor retrieve an existing approval. The ledger retained one unchanged record. Offline storage still worked for an absent or matching device ID. |
| `TestPrunedCursorBoundary` | With 3 and 4 retained, cursors 0 and 1 reported a gap. Cursor 2 received both rows with no gap. After all rows expired, cursor 4 still reported no gap. |
| `TestOpenPrunesBeforeDirectReplay` | Tightening either the count to one or the age to one minute removed sequence 1 on reopen. Before catch-up, direct replay could send only sequence 2. |
| `TestWALRetentionAndRestart` | A two-record limit kept 3 and 4. After reopen, a duplicate returned the original record. Older cursors saw `historyIncomplete=true`. At the one-minute age limit all rows expired. A second reopen still reported latest 4 and a gap from 0. The next event received 5. WAL was active and a second live opener or different device was refused. |
| `TestAgePruningWithoutNewEvents` and `TestLimitsAndOverflow` | Catch-up pruned even without a publish. Invalid bounds failed. Sequence 9007199254740991 was valid and the next allocation failed without wrapping. |
| `TestApprovalFiltering` | Of eight approvals only the exact pending version survived. Desktop-handled, newer version, failed or unknown lookup, changed turn, expired and expiring-during-query requests were suppressed. No checker yielded no approval. An ordinary completion survived. A publish during the check appeared in the next snapshot. |

The sink verifies daemon behavior. No physical notification, network latency or Android power measurement was taken.

## Integration rules

- Open a separate database for each paired device in a dedicated private directory. `store.OpenLedgerDB` enforces the current user's ACL, exclusive opener, immediate transactions, WAL and full synchronization. Choose positive `MaxAge` and `MaxCount`. Both apply transactionally on open, publish and catch-up. Schedule `Prune` during idle time. Use a distinct opaque source key per agent and event version. Within the retained window, only an identical payload can reuse a key.
- `PublishDirect` rejects a nonempty mismatched device ID before any lookup or commit. A missing ID allows disconnected storage. Live calls take turns in per-device commit order. The next call proceeds after delivery, suppression, cancellation or failure. No transaction stays open during approval checks or I/O. Online and replay sends use the authenticated device's live `netguard` permit. Bind I/O to its cancellation context. Each notification carries `delivery=direct_only`, `thirdPartyPush=false` and `signalingRelay=false`. On send failure reconnect and fetch from the last acknowledged sequence.
- Call `Ledger.Close` outside delivery callbacks. It stops new live and replay calls, cancels queue waits and in-flight work, and waits for every admitted delivery to exit before closing SQLite and releasing the opener lock. A callback that ignores cancellation delays shutdown. Return from `Send` only after its I/O has finished.
- Persist the last processed cursor on the phone. Deduplicate by both event ID and key and process in sequence order. After reauthentication send `{"kind":"catch_up","sinceSeq":1}` for a last acknowledgement of 1. `CatchUp` returns a consistent ascending snapshot strictly after the cursor. `latestSeq` includes suppressed rows. `delayed` marks each returned item.
- Prefix pruning persists `pruned_through_seq` and `oldest_retained_seq` in the same transaction. `historyIncomplete` is true only when `sinceSeq` falls below the deletion boundary or exceeds the latest issued sequence. Equality at the boundary covers all deleted events, even with an empty history. On a gap, fetch live state and warn that some history may be missing.
- The [v1 contract](../../shared/protocol/README.md) allows only `kind` and `sinceSeq` on the request. Send individual `notification` messages on the authenticated control lane. `Batch` and `Item` carry local result metadata. V1 has no batch response message. The phone can correlate delayed items by request ID. A negotiated response extension is needed to convey the explicit gap and latest-cursor metadata across the wire. Until then refresh state on reconnect and avoid advancing past unconfirmed work.
- Re-query the owning agent outside the SQLite transaction. Require a pending match on instance, session, turn, approval ID, version and expiry. Check expiry again at the end of the batch, recheck before sending and require another live check at display. A notification never grants authority. A decision requires [fresh verification and an atomic claim](08-idempotency-and-recovery.md).

## Android P4 · 待真机验证

For both agents trigger completion, reply-needed and approval-needed in every row. Record timestamps, immediate and delayed deliveries, duplicates, missed items, battery cost and official-client alerts separately. Keep Internet access during the direct-link outage and verify zero third-party push and zero signaling notification traffic.

| State | Physical check |
| --- | --- |
| Foreground | Grant permission, confirm a single local notification per event and compare the display time to `occurredAt`. |
| Short background and locked while connected | Measure survival. Show only “有任务更新” while locked and require unlock for details. |
| Doze, prolonged background or process death | Leave normal power policy enabled. Expect silence while disconnected. Reconnect, deduplicate, mark delays and suppress handled or stale approvals. |
| Permission off or revoked | Show an in-app explanation and no system notification. Check permission restoration. |
| Network change and retention gap | Pause, verify the new path and identity, replay from the persisted cursor and refresh live state with a history warning after pruning. |
