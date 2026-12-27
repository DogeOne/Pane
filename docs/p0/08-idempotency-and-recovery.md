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
| `TestExclusiveTTLDeadline` | Execution one nanosecond before the deadline succeeded. At exactly `issuedAt + ttlSeconds` the ledger rejected lookup, retry and a new key with `expired`. A longer TTL did not revive the new key. |
| `TestDesktopPhoneSingleClaim` | Simultaneous phone approval and desktop denial against the same live version yielded one effect and one `already_claimed`. The two requests used separate device identities. |
| `TestStaleApprovalAndChangedRef` | Desktop-resolved, superseded, expired, changed turn, unverified user and unavailable authority all returned `stale_approval`. Reusing a successful key with a new approval reference conflicted. |
| `TestApprovalExpiresDuringRegistration` | A stepped clock advanced two seconds after the authority check. The one-second approval expired with 58 seconds of binding lifetime left. Before commit the transaction rolled back. Before dispatch the committed but unsent operation became `failed`. Both paths returned `stale_approval`, released the claim and invoked no effect. |
| `TestBindingWire` | Checked all 12 operation values, required and forbidden references, ID syntax, lowercase SHA-256, UTC timestamp and integer bounds. |
| Transfer tests | Duplicate `upload_commit` returned its receipt without a second publication. Modified bindings, bad lengths or hashes, changed overwrite targets and revoked shares failed. Denied confirmation and revocation during confirmation preserved the original bytes. |
| `TestBlockedOverwriteCancellation` | Share removal, device revocation and caller cancellation each interrupted a confirmation waiting on its context within 100 ms. Even a late affirmative answer rolled back. A fresh ledger lookup returned `failed` and the original bytes were intact. |
| `TestConcurrentKeepBoth`, `TestCreateOnlyRenameCollision` and `TestKeepBothMaxComponent` | All 12 concurrent commits on one ledger succeeded under unique names. A forced kernel collision preserved the winning object. Suffixing respected the 255 UTF-16 code-unit limit without splitting a surrogate pair. |

## Integration and recovery rules

The authenticated device comes from the transport. The dispatcher must still authorize every operation and lookup. The key is unique within a device. The ledger hashes the actual effective `{opType,target,arguments}` in RFC 8785 canonical form. For approvals the target contains all six fields. Upload commit uses the destination share path as target, with upload ID, whole-file hash, decimal size and collision policy in arguments. Issue time and TTL come from the first accepted binding. The ledger preserves operation keys, including expired tombstones, across restart. P0 has no automatic key pruning.

A dedicated, current-user-only directory holds SQLite, WAL, SHM and the opener lock. Connections use immediate transactions, foreign keys and full synchronization. One transaction commits the reservation and any claim. An adapter must re-query the authoritative version, require fresh user verification and condition external submission on that live version. The claim key includes agent instance, session, turn, approval ID and version. The exact expiry is also checked and stored. Changing an expiry cannot grant a second claim for the same version. Real external agents without conditional approval support must remain read-only.

The ledger checks both deadlines before commit and again immediately before dispatch. Only a provably unsent operation may release its approval claim. After a lost receipt, use the original device and key. Pending or uncertain operations cannot automatically resubmit. An adapter may resolve uncertainty only from a proven terminal result. SQLite cannot determine whether another application accepted an external call. The tests use a controlled authority and a real process exit with a file marker. Desktop vendor APIs and real phone biometrics remain to be validated.

## File delivery boundaries

Upload sessions survive a transport reconnect while the daemon owns their private staging handles. Resume rehashes the saved contiguous prefix. After process loss start a new staging session and reconcile any old commit first. P0 does not reopen abandoned temporary files by path. Normal close, cancellation by the session owner, and policy invalidation release unpublished staging. A hard process exit can leave a private, unindexed staging file for later housekeeping.

Keep-both publishes by a same-directory, create-only handle rename after verifying the entire staged file. Confirmed overwrite uses [CreateFileTransactedW](https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-createfiletransactedw) on the existing object with an exclusive handle, checks its identity and version before writing, verifies the transaction's bytes and requires fresh confirmation before committing. Unsupported volumes fail closed. Microsoft warns that Transactional NTFS may become unavailable. No unsafe delete-and-rename fallback is enabled. An indeterminate transaction commit yields `uncertain`. The daemon returns a whole-source digest for download completion. The receiving client must independently verify all reassembled bytes before publication.

## T04 verification transcript

The round 1 PowerShell verification exited 0. Both `go vet ./...` and `go build ./...` were silent. The verbose pass ran 37 top-level tests and 62 subtests. Five shuffled repetitions of the four packages and a fresh full daemon test run also passed. The full suite includes `internal/files` and its forced collision regression. The [direct-path evidence](03-direct-and-clash.md) and [loopback benchmark](04-playback-and-concurrency.md) describe the host measurements.

<details>
<summary>Exact console output</summary>

```text
=== RUN   TestBeforeSubmitAndLostReceipt
--- PASS: TestBeforeSubmitAndLostReceipt (0.03s)
=== RUN   TestCrashUncertainAuthoritativeRecovery
--- PASS: TestCrashUncertainAuthoritativeRecovery (0.11s)
=== RUN   TestConflictAndExpiry
--- PASS: TestConflictAndExpiry (0.02s)
=== RUN   TestDesktopPhoneSingleClaim
--- PASS: TestDesktopPhoneSingleClaim (0.02s)
=== RUN   TestStaleApprovalAndChangedRef
--- PASS: TestStaleApprovalAndChangedRef (0.02s)
=== RUN   TestApprovalExpiresDuringRegistration
=== RUN   TestApprovalExpiresDuringRegistration/before_commit
=== RUN   TestApprovalExpiresDuringRegistration/before_dispatch
--- PASS: TestApprovalExpiresDuringRegistration (0.04s)
    --- PASS: TestApprovalExpiresDuringRegistration/before_commit (0.02s)
    --- PASS: TestApprovalExpiresDuringRegistration/before_dispatch (0.02s)
=== RUN   TestExclusiveTTLDeadline
--- PASS: TestExclusiveTTLDeadline (0.02s)
=== RUN   TestBindingWire
--- PASS: TestBindingWire (0.00s)
PASS
ok  	pane/daemon/internal/idempotency	0.346s
=== RUN   TestLiveAndFTS5Watch
    search_windows_test.go:46: live search, 1026 entries: 199.9423ms
    search_windows_test.go:53: initial FTS5 scan: 285.9325ms
    search_windows_test.go:56: indexed search including reauthorization: 1.9983ms
--- PASS: TestLiveAndFTS5Watch (1.88s)
=== RUN   TestSearchRechecksStaleHits
--- PASS: TestSearchRechecksStaleHits (0.08s)
=== RUN   TestOverflowAndMissedEventsRescan
--- PASS: TestOverflowAndMissedEventsRescan (0.32s)
=== RUN   TestResumablePrivateUploadKeepBoth
--- PASS: TestResumablePrivateUploadKeepBoth (0.05s)
=== RUN   TestConcurrentKeepBoth
--- PASS: TestConcurrentKeepBoth (0.16s)
=== RUN   TestKeepBothMaxComponent
=== RUN   TestKeepBothMaxComponent/ascii
=== RUN   TestKeepBothMaxComponent/surrogate
=== RUN   TestKeepBothMaxComponent/long_extension
--- PASS: TestKeepBothMaxComponent (0.13s)
    --- PASS: TestKeepBothMaxComponent/ascii (0.04s)
    --- PASS: TestKeepBothMaxComponent/surrogate (0.04s)
    --- PASS: TestKeepBothMaxComponent/long_extension (0.05s)
=== RUN   TestConfirmedOverwrite
--- PASS: TestConfirmedOverwrite (0.06s)
=== RUN   TestOverwriteRollbackDuringConfirmation
--- PASS: TestOverwriteRollbackDuringConfirmation (0.10s)
=== RUN   TestBlockedOverwriteCancellation
=== RUN   TestBlockedOverwriteCancellation/remove_share
=== RUN   TestBlockedOverwriteCancellation/revoke_device
=== RUN   TestBlockedOverwriteCancellation/cancel_caller
--- PASS: TestBlockedOverwriteCancellation (0.13s)
    --- PASS: TestBlockedOverwriteCancellation/remove_share (0.05s)
    --- PASS: TestBlockedOverwriteCancellation/revoke_device (0.04s)
    --- PASS: TestBlockedOverwriteCancellation/cancel_caller (0.04s)
=== RUN   TestEmptyUpload
--- PASS: TestEmptyUpload (0.03s)
=== RUN   TestUploadRevocationAndIntegrity
=== RUN   TestUploadRevocationAndIntegrity/remove_readd
=== RUN   TestUploadRevocationAndIntegrity/incomplete
=== RUN   TestUploadRevocationAndIntegrity/wrong_whole
=== RUN   TestUploadRevocationAndIntegrity/changed_destination
=== RUN   TestUploadRevocationAndIntegrity/unverified_prefix
=== RUN   TestUploadRevocationAndIntegrity/forged_binding
--- PASS: TestUploadRevocationAndIntegrity (0.21s)
    --- PASS: TestUploadRevocationAndIntegrity/remove_readd (0.04s)
    --- PASS: TestUploadRevocationAndIntegrity/incomplete (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/wrong_whole (0.03s)
    --- PASS: TestUploadRevocationAndIntegrity/changed_destination (0.04s)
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
--- PASS: TestDownloadMutationAndRevocation (0.11s)
    --- PASS: TestDownloadMutationAndRevocation/replace (0.04s)
    --- PASS: TestDownloadMutationAndRevocation/wrong_version (0.02s)
    --- PASS: TestDownloadMutationAndRevocation/remove (0.01s)
    --- PASS: TestDownloadMutationAndRevocation/overlap (0.02s)
    --- PASS: TestDownloadMutationAndRevocation/mtime (0.02s)
PASS
ok  	pane/daemon/internal/transfer	3.360s
=== RUN   TestPartialTransferBudgetPreservesControl
--- PASS: TestPartialTransferBudgetPreservesControl (0.04s)
=== RUN   TestRFC8831FullFrameOutOfOrder
    scheduler_test.go:84: negotiated=512 count=474 peak=512
    scheduler_test.go:84: negotiated=16384 count=8 peak=16384
    scheduler_test.go:84: negotiated=65536 count=8 peak=16384
--- PASS: TestRFC8831FullFrameOutOfOrder (0.04s)
=== RUN   TestStrictPriorityAndWatermarks
--- PASS: TestStrictPriorityAndWatermarks (0.00s)
=== RUN   TestBidirectionalCancellation
--- PASS: TestBidirectionalCancellation (0.00s)
=== RUN   TestCancelKeepsUnidentifiedAssemblies
=== RUN   TestCancelKeepsUnidentifiedAssemblies/frame_one_first
=== RUN   TestCancelKeepsUnidentifiedAssemblies/split_request_id
--- PASS: TestCancelKeepsUnidentifiedAssemblies (0.00s)
    --- PASS: TestCancelKeepsUnidentifiedAssemblies/frame_one_first (0.00s)
    --- PASS: TestCancelKeepsUnidentifiedAssemblies/split_request_id (0.00s)
=== RUN   TestRejectedOutboundCancelIsAtomic
--- PASS: TestRejectedOutboundCancelIsAtomic (0.00s)
=== RUN   TestStrictFrameValidationAndBounds
--- PASS: TestStrictFrameValidationAndBounds (0.00s)
=== RUN   TestEnvelopeValidationAndHTTP2
--- PASS: TestEnvelopeValidationAndHTTP2 (0.00s)
PASS
ok  	pane/daemon/internal/scheduler	0.167s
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
    --- PASS: TestA2DecisionMatrix/app_exclusion_proven (0.06s)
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
=== RUN   TestLocalICEPermissionRevalidation
=== RUN   TestLocalICEPermissionRevalidation/on_link_ipv4
=== RUN   TestLocalICEPermissionRevalidation/private_ipv4
=== RUN   TestLocalICEPermissionRevalidation/subnet_ipv6
=== RUN   TestLocalICEPermissionRevalidation/private_ipv6
=== RUN   TestLocalICEPermissionRevalidation/link_local
=== RUN   TestLocalICEPermissionRevalidation/host_route_outside_subnet
--- PASS: TestLocalICEPermissionRevalidation (0.01s)
    --- PASS: TestLocalICEPermissionRevalidation/on_link_ipv4 (0.00s)
    --- PASS: TestLocalICEPermissionRevalidation/private_ipv4 (0.00s)
    --- PASS: TestLocalICEPermissionRevalidation/subnet_ipv6 (0.00s)
    --- PASS: TestLocalICEPermissionRevalidation/private_ipv6 (0.00s)
    --- PASS: TestLocalICEPermissionRevalidation/link_local (0.00s)
    --- PASS: TestLocalICEPermissionRevalidation/host_route_outside_subnet (0.00s)
=== RUN   TestWindowsRouteEvidence
--- PASS: TestWindowsRouteEvidence (0.00s)
=== RUN   TestWinHTTPProxyEvidence
=== RUN   TestWinHTTPProxyEvidence/direct
=== RUN   TestWinHTTPProxyEvidence/empty_proxy
=== RUN   TestWinHTTPProxyEvidence/machine_named
=== RUN   TestWinHTTPProxyEvidence/machine_proxy_despite_no_proxy
=== RUN   TestWinHTTPProxyEvidence/unknown_access_type
=== RUN   TestWinHTTPProxyEvidence/user_auto_detect
=== RUN   TestWinHTTPProxyEvidence/user_pac
=== RUN   TestWinHTTPProxyEvidence/user_proxy
=== RUN   TestWinHTTPProxyEvidence/user_failed
=== RUN   TestWinHTTPProxyEvidence/machine_failed
=== RUN   TestWinHTTPProxyEvidence/failed_user_still_checks_machine
=== RUN   TestWinHTTPProxyEvidence/orphan_bypass
--- PASS: TestWinHTTPProxyEvidence (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/direct (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/empty_proxy (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/machine_named (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/machine_proxy_despite_no_proxy (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/unknown_access_type (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/user_auto_detect (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/user_pac (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/user_proxy (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/user_failed (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/machine_failed (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/failed_user_still_checks_machine (0.00s)
    --- PASS: TestWinHTTPProxyEvidence/orphan_bypass (0.00s)
=== RUN   TestDiagnosticRedaction
--- PASS: TestDiagnosticRedaction (0.00s)
=== RUN   TestInterleaveAndProxyIndicators
--- PASS: TestInterleaveAndProxyIndicators (0.00s)
=== RUN   TestWindowsProbeSanitized
    guard_windows_test.go:350: {"state":"unverified_paused","reason":"proxy_risk","stage":"path","nextStep":"check_proxy_and_redirects"}
--- PASS: TestWindowsProbeSanitized (0.06s)
PASS
ok  	pane/daemon/internal/netguard	0.209s
ok  	pane/daemon/internal/idempotency	1.383s
ok  	pane/daemon/internal/transfer	16.187s
ok  	pane/daemon/internal/scheduler	0.376s
ok  	pane/daemon/internal/netguard	0.417s
?   	pane/daemon/cmd/pane-bench	[no test files]
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	1.702s
ok  	pane/daemon/internal/files	4.877s
ok  	pane/daemon/internal/idempotency	1.665s
ok  	pane/daemon/internal/netguard	1.501s
ok  	pane/daemon/internal/pairing	1.718s
ok  	pane/daemon/internal/recycle	1.582s
ok  	pane/daemon/internal/scheduler	1.654s
ok  	pane/daemon/internal/signaling	3.366s
ok  	pane/daemon/internal/store	2.057s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transfer	4.880s
ok  	pane/daemon/internal/transport/mtls	0.683s
```

</details>
