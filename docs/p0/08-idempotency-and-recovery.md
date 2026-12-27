# P0-08 · Operation receipts and crash recovery

**One submission won the desktop/phone approval race. A submitted operation without a durable receipt reopened as `uncertain` (结果待核对).** No recovery test replayed an external effect. Windows amd64, Go 1.27.5 and pure-Go SQLite `modernc.org/sqlite v1.64.0`, 2026-12-27.

From `daemon` in the isolated T04 scratch environment with `CGO_ENABLED=0`, run

```powershell
go test -count=1 -v ./internal/idempotency/... ./internal/transfer/...
go test -count=5 -shuffle=on ./internal/idempotency/... ./internal/transfer/...
```

## Automated evidence

| Test | Observation |
| --- | --- |
| `TestBeforeSubmitAndLostReceipt` | Canceled before submission left no row and invoked no effect. A live effect observed its committed `pending` row. A concurrent retry saw `pending`. Ignoring the first successful receipt and retrying returned the same `succeeded` record. A definitive failure stayed `failed`. Cross-device lookup and execution returned `device_mismatch`. |
| `TestCrashUncertainAuthoritativeRecovery` | The child process committed the reservation, wrote an external submission marker, then exited with code 43 without closing SQLite or saving a result. A second live opener had been denied. Reopening after exit returned `uncertain` on retry. An unproven callback left that state unchanged. Explicit positive proof resolved it to `succeeded`. |
| `TestConflictAndExpiry` | Changed arguments with an old digest, changed arguments with a recomputed digest and changed operation all returned `idempotency_conflict`. One nanosecond beyond the deadline, lookup and retry returned `expired`. Even the largest permitted replacement TTL could not revive an expired key. First-seen expired keys were retained. |
| `TestDesktopPhoneSingleClaim` | Simultaneous phone approval and desktop denial against the same live version yielded one effect and one `already_claimed`. The two requests used separate device identities. |
| `TestStaleApprovalAndChangedRef` | Desktop-resolved, superseded, expired, changed turn, unverified user and unavailable authority all returned `stale_approval`. Reusing a successful key with a new approval reference conflicted. |
| `TestBindingWire` | Checked all 12 operation values, required and forbidden references, ID syntax, lowercase SHA-256, UTC timestamp and integer bounds. |
| Transfer tests | Duplicate `upload_commit` returned its receipt without a second publication. Modified bindings, bad lengths or hashes, changed overwrite targets and revoked shares failed. Denied confirmation and revocation during confirmation preserved the original bytes. |

## Integration and recovery rules

The authenticated device comes from the transport. The dispatcher must still authorize every operation and lookup. The key is unique within a device. The ledger hashes the actual effective `{opType,target,arguments}` in RFC 8785 canonical form. For approvals the target contains all six fields. Upload commit uses the destination share path as target, with upload ID, whole-file hash, decimal size and collision policy in arguments. Issue time and TTL come from the first accepted binding. The ledger preserves operation keys, including expired tombstones, across restart. P0 has no automatic key pruning.

A dedicated, current-user-only directory holds SQLite, WAL, SHM and the opener lock. Connections use immediate transactions, foreign keys and full synchronization. One transaction commits the reservation and any claim. An adapter must re-query the authoritative version, require fresh user verification and condition external submission on that live version. The claim key includes agent instance, session, turn, approval ID and version. The exact expiry is also checked and stored. Changing an expiry cannot grant a second claim for the same version. Real external agents without conditional approval support must remain read-only.

After a lost receipt, use the original device and key. Pending or uncertain operations cannot automatically resubmit. An adapter may resolve uncertainty only from a proven terminal result. SQLite cannot determine whether another application accepted an external call. The tests use a controlled authority and a real process exit with a file marker. Desktop vendor APIs and real phone biometrics remain to be validated.

## File delivery boundaries

Upload sessions survive a transport reconnect while the daemon owns their private staging handles. Resume rehashes the saved contiguous prefix. After process loss start a new staging session and reconcile any old commit first. P0 does not reopen abandoned temporary files by path. Normal close, cancellation by the session owner, and policy invalidation release unpublished staging. A hard process exit can leave a private, unindexed staging file for later housekeeping.

Keep-both publishes by a same-directory, create-only handle rename after verifying the entire staged file. Confirmed overwrite uses [CreateFileTransactedW](https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-createfiletransactedw) on the existing object with an exclusive handle, checks its identity and version before writing, verifies the transaction's bytes and requires fresh confirmation before committing. Unsupported volumes fail closed. Microsoft warns that Transactional NTFS may become unavailable. No unsafe delete-and-rename fallback is enabled. An indeterminate transaction commit yields `uncertain`. The daemon returns a whole-source digest for download completion. The receiving client must independently verify all reassembled bytes before publication.

## T04 verification transcript

The prescribed PowerShell verification exited 0. Vet and both builds were silent. The verbose pass ran 27 top-level tests and 34 subtests, followed by five shuffled repetitions of the four packages and a fresh run of the full daemon suite.

<details>
<summary>Exact console output</summary>

```text
=== RUN   TestBeforeSubmitAndLostReceipt
--- PASS: TestBeforeSubmitAndLostReceipt (0.04s)
=== RUN   TestCrashUncertainAuthoritativeRecovery
--- PASS: TestCrashUncertainAuthoritativeRecovery (0.11s)
=== RUN   TestConflictAndExpiry
--- PASS: TestConflictAndExpiry (0.03s)
=== RUN   TestDesktopPhoneSingleClaim
--- PASS: TestDesktopPhoneSingleClaim (0.02s)
=== RUN   TestStaleApprovalAndChangedRef
--- PASS: TestStaleApprovalAndChangedRef (0.02s)
=== RUN   TestBindingWire
--- PASS: TestBindingWire (0.00s)
PASS
ok  	pane/daemon/internal/idempotency	0.316s
=== RUN   TestLiveAndFTS5Watch
    search_windows_test.go:46: live search, 1026 entries: 180.8465ms
    search_windows_test.go:53: initial FTS5 scan: 274.1309ms
    search_windows_test.go:56: indexed search including reauthorization: 3.9145ms
--- PASS: TestLiveAndFTS5Watch (1.79s)
=== RUN   TestSearchRechecksStaleHits
--- PASS: TestSearchRechecksStaleHits (0.10s)
=== RUN   TestOverflowAndMissedEventsRescan
--- PASS: TestOverflowAndMissedEventsRescan (0.32s)
=== RUN   TestResumablePrivateUploadKeepBoth
--- PASS: TestResumablePrivateUploadKeepBoth (0.04s)
=== RUN   TestConfirmedOverwrite
--- PASS: TestConfirmedOverwrite (0.05s)
=== RUN   TestOverwriteRollbackDuringConfirmation
--- PASS: TestOverwriteRollbackDuringConfirmation (0.08s)
=== RUN   TestEmptyUpload
--- PASS: TestEmptyUpload (0.04s)
=== RUN   TestUploadRevocationAndIntegrity
=== RUN   TestUploadRevocationAndIntegrity/remove_readd
=== RUN   TestUploadRevocationAndIntegrity/incomplete
=== RUN   TestUploadRevocationAndIntegrity/wrong_whole
=== RUN   TestUploadRevocationAndIntegrity/changed_destination
=== RUN   TestUploadRevocationAndIntegrity/unverified_prefix
=== RUN   TestUploadRevocationAndIntegrity/forged_binding
--- PASS: TestUploadRevocationAndIntegrity (0.19s)
    --- PASS: TestUploadRevocationAndIntegrity/remove_readd (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/incomplete (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/wrong_whole (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/changed_destination (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/unverified_prefix (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/forged_binding (0.03s)
=== RUN   TestDownloadRangesResumeAndWholeFile
--- PASS: TestDownloadRangesResumeAndWholeFile (0.02s)
=== RUN   TestDownloadMutationAndRevocation
=== RUN   TestDownloadMutationAndRevocation/replace
=== RUN   TestDownloadMutationAndRevocation/wrong_version
=== RUN   TestDownloadMutationAndRevocation/remove
=== RUN   TestDownloadMutationAndRevocation/overlap
=== RUN   TestDownloadMutationAndRevocation/mtime
--- PASS: TestDownloadMutationAndRevocation (0.10s)
    --- PASS: TestDownloadMutationAndRevocation/replace (0.04s)
    --- PASS: TestDownloadMutationAndRevocation/wrong_version (0.01s)
    --- PASS: TestDownloadMutationAndRevocation/remove (0.01s)
    --- PASS: TestDownloadMutationAndRevocation/overlap (0.02s)
    --- PASS: TestDownloadMutationAndRevocation/mtime (0.01s)
PASS
ok  	pane/daemon/internal/transfer	2.807s
=== RUN   TestPartialTransferBudgetPreservesControl
--- PASS: TestPartialTransferBudgetPreservesControl (0.06s)
=== RUN   TestRFC8831FullFrameOutOfOrder
    scheduler_test.go:84: negotiated=512 count=474 peak=512
    scheduler_test.go:84: negotiated=16384 count=8 peak=16384
    scheduler_test.go:84: negotiated=65536 count=8 peak=16384
--- PASS: TestRFC8831FullFrameOutOfOrder (0.04s)
=== RUN   TestStrictPriorityAndWatermarks
--- PASS: TestStrictPriorityAndWatermarks (0.01s)
=== RUN   TestBidirectionalCancellation
--- PASS: TestBidirectionalCancellation (0.00s)
=== RUN   TestStrictFrameValidationAndBounds
--- PASS: TestStrictFrameValidationAndBounds (0.00s)
=== RUN   TestEnvelopeValidationAndHTTP2
--- PASS: TestEnvelopeValidationAndHTTP2 (0.00s)
PASS
ok  	pane/daemon/internal/scheduler	0.205s
=== RUN   TestA2DecisionMatrix
=== RUN   TestA2DecisionMatrix/app_exclusion_proven
=== RUN   TestA2DecisionMatrix/private_address_without_lan_proof
=== RUN   TestA2DecisionMatrix/ipv4_selected
=== RUN   TestA2DecisionMatrix/ipv6_selected
=== RUN   TestA2DecisionMatrix/tun_direct_rule_only
=== RUN   TestA2DecisionMatrix/non_wintun_only
=== RUN   TestA2DecisionMatrix/missing_interface
=== RUN   TestA2DecisionMatrix/missing_route
=== RUN   TestA2DecisionMatrix/unknown_proxy
=== RUN   TestA2DecisionMatrix/peer_redirect_unknown
=== RUN   TestA2DecisionMatrix/proxy
=== RUN   TestA2DecisionMatrix/wfp
=== RUN   TestA2DecisionMatrix/local_relay
=== RUN   TestA2DecisionMatrix/remote_relay
=== RUN   TestA2DecisionMatrix/configured_turn
=== RUN   TestA2DecisionMatrix/unknown_config
=== RUN   TestA2DecisionMatrix/upnp
=== RUN   TestA2DecisionMatrix/pcp
=== RUN   TestA2DecisionMatrix/mapped
=== RUN   TestA2DecisionMatrix/missing_pair
=== RUN   TestA2DecisionMatrix/stale_pair
=== RUN   TestA2DecisionMatrix/wrong_family
=== RUN   TestA2DecisionMatrix/lan_revoked
--- PASS: TestA2DecisionMatrix (0.06s)
    --- PASS: TestA2DecisionMatrix/app_exclusion_proven (0.05s)
    --- PASS: TestA2DecisionMatrix/private_address_without_lan_proof (0.00s)
    --- PASS: TestA2DecisionMatrix/ipv4_selected (0.00s)
    --- PASS: TestA2DecisionMatrix/ipv6_selected (0.00s)
    --- PASS: TestA2DecisionMatrix/tun_direct_rule_only (0.00s)
    --- PASS: TestA2DecisionMatrix/non_wintun_only (0.00s)
    --- PASS: TestA2DecisionMatrix/missing_interface (0.00s)
    --- PASS: TestA2DecisionMatrix/missing_route (0.00s)
    --- PASS: TestA2DecisionMatrix/unknown_proxy (0.00s)
    --- PASS: TestA2DecisionMatrix/peer_redirect_unknown (0.00s)
    --- PASS: TestA2DecisionMatrix/proxy (0.00s)
    --- PASS: TestA2DecisionMatrix/wfp (0.00s)
    --- PASS: TestA2DecisionMatrix/local_relay (0.00s)
    --- PASS: TestA2DecisionMatrix/remote_relay (0.00s)
    --- PASS: TestA2DecisionMatrix/configured_turn (0.00s)
    --- PASS: TestA2DecisionMatrix/unknown_config (0.00s)
    --- PASS: TestA2DecisionMatrix/upnp (0.00s)
    --- PASS: TestA2DecisionMatrix/pcp (0.00s)
    --- PASS: TestA2DecisionMatrix/mapped (0.00s)
    --- PASS: TestA2DecisionMatrix/missing_pair (0.00s)
    --- PASS: TestA2DecisionMatrix/stale_pair (0.00s)
    --- PASS: TestA2DecisionMatrix/wrong_family (0.00s)
    --- PASS: TestA2DecisionMatrix/lan_revoked (0.00s)
=== RUN   TestPauseRevokesInflightAndRequiresFreshIdentity
--- PASS: TestPauseRevokesInflightAndRequiresFreshIdentity (0.00s)
=== RUN   TestDiagnosticRedaction
--- PASS: TestDiagnosticRedaction (0.00s)
=== RUN   TestInterleaveAndProxyIndicators
--- PASS: TestInterleaveAndProxyIndicators (0.00s)
=== RUN   TestWindowsProbeSanitized
    guard_windows_test.go:213: {"state":"unverified_paused","reason":"proxy_risk","stage":"path","nextStep":"check_proxy_and_redirects"}
--- PASS: TestWindowsProbeSanitized (0.07s)
PASS
ok  	pane/daemon/internal/netguard	0.215s
ok  	pane/daemon/internal/idempotency	0.979s
ok  	pane/daemon/internal/transfer	13.492s
ok  	pane/daemon/internal/scheduler	0.333s
ok  	pane/daemon/internal/netguard	0.360s
?   	pane/daemon/cmd/pane-bench	[no test files]
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	1.514s
ok  	pane/daemon/internal/files	4.842s
ok  	pane/daemon/internal/idempotency	1.546s
ok  	pane/daemon/internal/netguard	1.425s
ok  	pane/daemon/internal/pairing	0.419s
ok  	pane/daemon/internal/recycle	0.380s
ok  	pane/daemon/internal/scheduler	0.199s
ok  	pane/daemon/internal/signaling	2.059s
ok  	pane/daemon/internal/store	0.784s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	3.153s
ok  	pane/daemon/internal/transport/mtls	0.675s
```

</details>
