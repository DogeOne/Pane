# P0-06 · Pane file boundaries and recoverable deletion

**P0-06 disables live share deletion.** An otherwise authorized file or directory returns `recycle_unavailable` before Shell submission. Windows Shell reopens a name, and a live directory can gain new children after inspection. Neither the file identity nor the entire directory membership can be bound atomically through execution. There is no permanent-delete fallback.

**Whole-directory copy, move and rename return `access_denied`.** Another process running as the same user can add unchecked children to a live directory, including a staging directory. The public operations refuse before staging. Creating a directory and copying, uploading, renaming or moving a single verified file remain supported.

The **isolated Shell round trip succeeded** for a file and a directory containing a nested file on D:. Both restores matched the original SHA-256. Each test verified zero matching bin entries afterward. An independent scan of the current user's D: bin also found zero test items.

On Windows amd64 build 26200, 2026-12-27, Go 1.27.5 with `CGO_ENABLED=0` passed 39 top-level tests and 31 subtests across the two packages, five shuffled repetitions, the full daemon suite, vet and build.

## Observations on this machine

D: was a local fixed NTFS volume. The current user had `NukeOnDelete=0` and `MaxCapacity=40582` MB in the volume's Explorer BitBucket key. The checks read registry settings without changing them. The tests created real junctions, a file symlink, hard links, a named stream, a distinct short name and an isolated directory with a restrictive ACL. No volume mount configuration or machine privilege was changed.

The supplied `IFileOperation` IID ending in `c9f6` returned `E_NOINTERFACE` (`0x80004002`). The [Windows SDK declaration](https://github.com/microsoft/win32metadata/blob/main/generation/WinSDK/RecompiledIdlHeaders/um/ShObjIdl_core.h#L17401) and local COM registration use `{947aab5f-0a5c-4c13-b4d6-4bf7836fc9f8}`. This implementation uses that IID with CLSID `{3ad05575-8857-4850-9277-11b85bdb8e09}`.

On this build, denying delete sharing on the target until the pre-delete callback caused a Shell sharing violation (`0x80270028`). Adding `FILE_SHARE_DELETE` allowed the original file to be renamed while its identity handle was still open. Even a handle that excludes delete sharing did not prevent new children in a directory. A final scan, rollback copy and receipt can detect or mitigate some failures after the fact. None authorizes an unchecked replacement or a late child.

The isolated fixtures alone admit delete sharing for `IFileOperation`. On both successful operations, the callbacks saw `0x282`, including the recycle bit `0x80`, and `hrDelete=0x270008` with a non-null destination item. Shell's successful HRESULT can be nonzero. The only issuer available to the Shell integration tests is `WithIsolatedRecycleTarget` in a Go `_test.go` file. Production callers have no opt-in for this exception.

Per §03 item 4, a follow-up candidate is an application-managed recycle area on the same volume. A design would need to move an authorized object there by verified handle, isolate it against replacements, and prove restoration and crash recovery before enabling deletion. This option remains unevaluated.

## Round 2 regressions

### I4 · Continuous reads

`TestRangeGrantExcludesUpdatesBetweenCalls` read five bytes at offset zero, attempted an update with no range call in flight, then repeated the read with the same ID. Windows refused each writer with `ERROR_SHARING_VIOLATION`. Both reads returned `start` from the same handle. Each test then released the ID, successfully performed the same update and closed the writer. The released ID returned `file_id_expired` and zero bytes. A fresh ID read `later`.

| Control update after release | Wire tuple stayed equal | NTFS ChangeTime stayed equal |
| --- | --- | --- |
| Writable mapped view with `CreateFileMapping`, `MapViewOfFile`, `FlushViewOfFile` and unmap | Yes | Yes |
| Same-length write with `FileBasicInfo` restored | Yes | Yes |
| Same-length write with only `LastWriteTime` restored | Yes | No |

These controls show why metadata alone cannot establish continuity between ranges. [FlushViewOfFile](https://learn.microsoft.com/en-us/windows/win32/api/memoryapi/nf-memoryapi-flushviewoffile) can leave the last modification time unchanged. `TestExistingWritableMappingRefusesPin` kept a writable view after closing its file handle. Windows refused a read session until that view was gone, consistent with [CreateFileW sharing rules](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-createfilew).

- `TestConcurrentRangesShareOnePin` started 12 reads on one browse ID and observed one session. A wrong device and wrong version were rejected. `TestRangeGrantScopedToDeviceAndPermission` exercised search IDs, independent devices, revocation and separate preview/download rights.
- `TestRangeGrantTeardown` checked explicit release, reader close, range and stream cancellation, lookup expiry, idle timer expiry, device revocation, share removal, overlapping policy and shutdown. Every retired handle failed a subsequent handle stat, its ID stayed invalid and another writer could open the file.
- `TestRangeGrantPoolEviction` opened 65 grants against a 64-session limit. The oldest ID expired. Closing the registry invalidated all remaining IDs and released their handles.

### I2 · Directory publication

`TestDirectoryCopyCreatesNoStagingTree` exercised both path and opaque ID sources. A Windows change notification watching file and directory names under the destination parent observed no staging object or published destination. The original child stayed unchanged. A single-file copy to the same destination, move and rename succeeded. `TestSingleFileStagingExcludesWriters` requested read, write and delete access separately during staging, allowing all sharing in the second open. Only read access succeeded. `TestCrossVolumeMoveCommit` exercised verified single-file publication and source disposal on the approved D: scratch volume.

### M1 · Destination permissions

`TestDeniedParentHidesDestinationShareBoundary` exercised mkdir, upload and file copy through the enclosing share and directly through the restricted share. For each operation, an absent sibling, an ordinary directory and `child` above the separately registered `child/leaf` all returned `access_denied`. After removing the denied parent policy, the authorized caller received `invalid_path` for the protected ancestor. The destination check now evaluates the canonical parent's effective permissions before inspecting the proposed leaf or consulting nested share boundaries.

## Round 1 regressions

| Finding | Regression and observed result |
| --- | --- |
| C1 · Shell binding | `TestLiveShareRecycleNeverCallsShell` exercised file and directory targets by relative path and opaque ID. The callback ran zero times, `recycle.Delete` returned no receipt and the original identity, mtime and bytes were unchanged. `TestShellRoundTrip` and `TestPreDeleteRecheckCancelsRealShell` continued to exercise the real COM adapter on isolated fixtures. |
| I1 · Directory moves | `TestDirectoryMoveRefusesLateChild` added a file after an empty traversal while the verified handle remained open. The original path and ID still passed validation. The final rename refused the directory, the late child stayed in place and no destination appeared. Live directory moves and renames return `access_denied`, including empty directories. The public API also refuses cross-volume directory moves to avoid partial source removal. |
| I2 · Read-only descendants | `TestReadOnlyDescendantRefusesParentMutation` checked copy, move, rename and recycle preparation against a read-only grandchild. All returned `access_denied`. `TestLateReadOnlyAttributeBlocksCommit` changed a child’s attribute after staging a private recovery copy. The final source check blocked publication. The public directory operations now refuse before staging. |
| I3 · Concurrent quota | `TestConcurrentQuotaReservation` held one 600 KiB operation against an injected 1 MiB budget. The second 600 KiB operation returned `recycle_unavailable` without entering submission. It succeeded after release and again after cancellation. `TestRecycleCandidateCountsNestedFiles` checked the recursive 1,228,800-byte total and longest path. `TestRefuseBeforeShell/DirectoryOverQuota` refused that aggregate size. |
| I4 · Reader continuity | `TestPinnedReadRejectsRestoredMtime` observed a sharing violation while the reader was open. After reader close and a same-length write with restored mtime, the closed ID returned `file_id_expired`. A second, never-opened ID with a different stored ChangeTime returned `version_mismatch`. Neither returned bytes. `TestPathReplacementAndVersion` also checked rename exclusion and replacement after close. |
| M1 · Nested permissions | `TestDeniedSubtreeHidesTypes` checked the denied share directly and through its enclosing share by long name and 8.3 alias. Missing names, a hard link, a junction, a junction descendant, stream syntax and a DOS device all yielded `access_denied` for stat, search hits, preview, move, mkdir and recycle. Authorized callers still received the specific rejection codes. |

## What the tests established

| Boundary | Check and observed result |
| --- | --- |
| Host paths and components | Traversal, absolute and device paths, backslashes, empty segments, controls, invalid UTF-8, wildcard characters and trailing spaces or dots returned `invalid_path`. DOS devices with mixed case, extensions or superscript digits returned `reserved_dos_device`. Named streams returned `ads`. |
| Roots and descendants | A real junction at the root, above the root or below it, and a file symlink returned `reparse_point`. A second test converted a registered empty root to a junction in place with `FSCTL_SET_REPARSE_POINT`. Stat and browse refused it and the registry hid it. The test removed the reparse data afterward. A multi-link file returned `multi_hardlink`. Blocked children leaked no entries, previews or search hits. |
| Short names and overlap | The long spelling, lower case, a real 8.3 alias and an enclosing whole-drive share all respected the restricted nested share. Both path and token references to a share root failed mutation. A destination cannot overwrite an existing object or relocate an ancestor of a registered share. |
| Permission and ACL checks | Read-only shares refused upload, organization and recycling. Preview and download were independently checked. Both directions of cross-share operations were tested. Windows refused creates and moves into a listable directory whose test-only DACL denied adding files and subdirectories. Existing read-only bytes stayed intact. |
| Revocation and tokens | Wrong-device and expired tokens returned `file_id_expired`. Adding an overlapping policy and removing a covering share stopped active readers. Removal closed their handles, invalidated tokens, suppressed search hits, browse and listing, and stopped a pending upload. Reusing a share name did not revive its tokens. |
| A4 and versions | A verified reader streamed to an actual pipe and rejected path-based consumers with `external_reopen_unsafe`. Tests checked range overflow, a short tail read, context cancellation, decimal-string version fields and change detection across requests. |
| Publication and movement | Verified upload, mkdir, single-file copy, rename and move passed. Digest and length mismatches returned `digest_mismatch` with no published file or staging residue. Failed cross-volume verification kept the file source. Verified publication preceded source disposal. |
| Recoverability policy | Injected disabled, over-quota file and recursive directory, zero quota, full bin, removable, remote, RAM, unknown drive, non-NTFS and probe failure cases all stopped before Shell submission. A real overlength path also stopped. Each returned `recycle_unavailable` with identical file ID, modification time and bytes. |
| Shell cancellation and recovery | Missing recycle flags and copy-delete flags produced `E_ABORT`. An injected policy change in a real `PreDeleteItem` cancelled the operation with the original intact. Failed HRESULTs and missing bin items were rejected. A path swap before authorization was refused. Simulated loss of the original name after authorization exercised independent file and directory rollback. |
| Real Shell round trips | Each test used a unique random extension. It checked that the original path disappeared, exactly one matching `$I` and `$R` pair appeared, wrong-device and wrong-destination restore attempts failed, and the authorized restore reproduced the digest. It checked for zero matching bin entries and no staging residue. Go removed the restored fixtures with their temporary directories. A separate D: test-extension scan also returned zero. No bin-wide cleanup ran. |

## Integration and limits

- Create a `files.NewRegistry` per host policy, register absolute local drive or folder paths administratively, and close it on shutdown. Supply the authenticated device ID separately. Map validated wire inputs to `files.Path` or `files.ID`. Use `files.Reject` for the wire error. A raw `FileVersion.FileID` never grants access. Tokens expire after two minutes. The registry and receipts are in memory.
- Each request walks the registered root again and compares it with an anchored `os.Root`. Single-component [relative opens](https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/wdm/nf-wdm-zwcreatefile) check the normalized GUID path, direct parent, volume, file ID, attributes and link count. Permissions intersect across covering roots. Each canonical parent must allow the requested operation before another component can be opened. Revalidate cached results with `SearchHit` or `Stat` before showing them. The live traversal is a baseline for T04 indexing.
- The first authorized `ReadRange` or `OpenVerifiedReader` for a regular-file ID attaches one `FILE_SHARE_READ` handle. Metadata and listing requests leave files unlocked, so identical metadata cannot prove byte continuity before that first read. Every later range revalidates the share root, canonical parents, operation and version, then reads directly from the retained handle. Checks before and after I/O cover identity, normalized name, link count, reparse status, private NTFS ChangeTime and the four wire fields (`volumeSerial`, `fileId`, `size`, `mtimeUnixNano`).
- `Registry.Release(device, fileID)` and `VerifiedReader.Close()` end the whole ID grant, including other streams for the same ID. Use `Release` when range playback ends. A completed range detaches its request context. Cancellation during a range or of an attached stream terminates the session. IDs expire at the original two-minute deadline, including while idle. Each registry limits concurrent sessions to 64, including direct path streams, and evicts the oldest first. A retired ID requires a fresh grant.
- Call `RevokeDevice` when pairing ends and refuse future requests from that device in the authentication layer. Share removal, new covering policy and registry shutdown cancel affected reads and close handles. The registry drains I/O outside its policy lock. Use `OpenVerifiedReader` for a pipe or process stdin, observe `Done()`, cancel the consuming process and close the reader on every exit. [Rename semantics](https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/ntifs/ns-ntifs-_file_rename_information) can allow a pathname and an open handle to diverge. All external path reopens are currently refused.
- Organization requires `organize` on both endpoints plus Windows access. Upload is create-only. The server reserves the `.pane-tmp-` component prefix. Single-file staging excludes writers and deletion, hashes the input and reads back the flushed destination for SHA-256 verification. Publication renames the same verified file handle without overwrite. Cross-volume file moves dispose of the original only after verified publication. A later error may leave an extra verified copy requiring reconciliation. Directory staging remains confined to isolated Shell recovery tests.
- Treat `recycle.Delete` as unavailable even with fresh confirmation and a ledger reservation. The isolated Shell adapter uses one locked STA, [single-item operation flags](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/nf-shobjidl_core-ifileoperation-setoperationflags) and a per-item progress sink. The gate checks the bound volume GUID, fixed NTFS, local policies, explicit per-volume settings, free quota including current occupancy, and the longest UTF-16 path including descendants. Unknown settings fail closed. In this process a nonblocking reservation keyed by user SID and normalized volume GUID covers the final quota probe through Shell completion. A competing operation on that bin is refused. A deferred release covers success, cancellation and error without holding the share registry lock during COM. Other processes can still change bin occupancy.
- The [transfer flag](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/ne-shobjidl_core-_transfer_source_flags) is conditional. Before isolated submission the adapter requires access to the user's real bin and room for an owner-only, SHA-256-verified sibling recovery copy. This costs a full additional copy and open handles proportional to tree size. Inaccessible or encrypted inputs, ambiguous streams and insufficient storage can therefore block deletion. [PreDeleteItem](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/nf-shobjidl_core-ifileoperationprogresssink-predeleteitem) rechecks the policy, authorization and tree. [PostDeleteItem](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/nf-shobjidl_core-ifileoperationprogresssink-postdeleteitem) checks the new item against the retained handle, original tree, current user's bin and matching original-path metadata. No failure invokes a permanent-delete fallback.
- `recycle.Restore` accepts the in-memory receipt, original device and original authorized destination with both `organize` and `recycle`. It verifies the pair and descendants again, renames without replacement, then retires only the matched metadata. Only recognized v1/v2 metadata is accepted. Shell execution is external and cannot be made atomic with a policy change. If an armed operation lacks positive confirmation, the guard checks for the original or attempts a no-overwrite byte recovery. On a collision, process crash or uncertain authorization, a private recovery copy can remain for local reconciliation. This emergency copy preserves file contents, without promising the original ACLs, timestamps or file ID. Never automatically replay an uncertain delete.
- Only D: was approved for scratch writes. A physical second-volume move, live removable or network media, an actual volume mount, real registry disablement or quota exhaustion, power loss and FFmpeg playback remain unverified. A junction exercises the mount-point reparse tag. Hardware and policy exceptions should be retested in a disposable environment before widening support.

## Reproduction

From the worktree root, set `$approvedTmp` to the approved isolated scratch parent. The session-specific path is omitted. The test directory, Go work files and build cache all used this parent. The following PowerShell commands ran with the portable toolchain. The verification process exited 0. Vet and build produced no output.

```powershell
$scratch = Join-Path $approvedTmp 't03-r2'
New-Item -ItemType Directory -Force -Path $scratch | Out-Null
$env:TEMP = $scratch
$env:TMP = $scratch
$env:GOTMPDIR = $scratch
$env:GOCACHE = Join-Path $scratch 'gocache'
$env:Path = 'D:\Agent\Tools\go\bin;' + $env:Path
$env:CGO_ENABLED = '0'
Set-Location daemon
go vet ./...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go test -count=1 -v ./internal/files/... ./internal/recycle/...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go test -count=5 -shuffle=on ./internal/files/... ./internal/recycle/...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go test -count=1 ./...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go build ./...
```

### Exact output

```text
=== RUN   TestInvalidTargets
--- PASS: TestInvalidTargets (0.04s)
=== RUN   TestJunctionLinksAndStreams
    boundary_windows_test.go:68: file symlink available
--- PASS: TestJunctionLinksAndStreams (0.09s)
=== RUN   TestReparseAfterRegistration
--- PASS: TestReparseAfterRegistration (0.04s)
=== RUN   TestAliasOverlapAndWholeDrive
    boundary_windows_test.go:156: distinct 8.3 alias available=true
--- PASS: TestAliasOverlapAndWholeDrive (0.07s)
=== RUN   TestTokenAndShareRevocation
--- PASS: TestTokenAndShareRevocation (0.03s)
=== RUN   TestPathReplacementAndVersion
--- PASS: TestPathReplacementAndVersion (0.02s)
=== RUN   TestWireVersionAndRejections
--- PASS: TestWireVersionAndRejections (0.01s)
=== RUN   TestOrganizeAndPublish
--- PASS: TestOrganizeAndPublish (0.06s)
=== RUN   TestRootMutationGuards
--- PASS: TestRootMutationGuards (0.01s)
=== RUN   TestReadOnlyAndEndpointPermissions
--- PASS: TestReadOnlyAndEndpointPermissions (0.07s)
=== RUN   TestWindowsDestinationACL
--- PASS: TestWindowsDestinationACL (0.01s)
=== RUN   TestRevocationDuringUpload
--- PASS: TestRevocationDuringUpload (0.01s)
=== RUN   TestCrossVolumeMoveCommit
--- PASS: TestCrossVolumeMoveCommit (0.01s)
=== RUN   TestDirectoryCopyCreatesNoStagingTree
--- PASS: TestDirectoryCopyCreatesNoStagingTree (0.03s)
=== RUN   TestDeniedParentHidesDestinationShareBoundary
--- PASS: TestDeniedParentHidesDestinationShareBoundary (0.07s)
=== RUN   TestSingleFileStagingExcludesWriters
--- PASS: TestSingleFileStagingExcludesWriters (0.01s)
=== RUN   TestUnconfirmedRecycleRollback
=== RUN   TestUnconfirmedRecycleRollback/file
=== RUN   TestUnconfirmedRecycleRollback/folder
--- PASS: TestUnconfirmedRecycleRollback (0.04s)
    --- PASS: TestUnconfirmedRecycleRollback/file (0.02s)
    --- PASS: TestUnconfirmedRecycleRollback/folder (0.02s)
=== RUN   TestRecycleRechecksIdentity
--- PASS: TestRecycleRechecksIdentity (0.01s)
=== RUN   TestA4VerifiedStreamAndRange
--- PASS: TestA4VerifiedStreamAndRange (0.01s)
=== RUN   TestPinnedReadRejectsRestoredMtime
--- PASS: TestPinnedReadRejectsRestoredMtime (0.02s)
=== RUN   TestDeniedSubtreeHidesTypes
--- PASS: TestDeniedSubtreeHidesTypes (0.38s)
=== RUN   TestDirectoryMoveRefusesLateChild
--- PASS: TestDirectoryMoveRefusesLateChild (0.01s)
=== RUN   TestReadOnlyDescendantRefusesParentMutation
--- PASS: TestReadOnlyDescendantRefusesParentMutation (0.02s)
=== RUN   TestRecycleCandidateCountsNestedFiles
--- PASS: TestRecycleCandidateCountsNestedFiles (0.01s)
=== RUN   TestLateReadOnlyAttributeBlocksCommit
--- PASS: TestLateReadOnlyAttributeBlocksCommit (0.01s)
=== RUN   TestRangeGrantExcludesUpdatesBetweenCalls
=== RUN   TestRangeGrantExcludesUpdatesBetweenCalls/MappedView
    session_windows_test.go:145: writer blocked between ranges, released ID expired, fresh bytes=later, same wire tuple=true, same ChangeTime=true
=== RUN   TestRangeGrantExcludesUpdatesBetweenCalls/PreserveBasicInfo
    session_windows_test.go:145: writer blocked between ranges, released ID expired, fresh bytes=later, same wire tuple=true, same ChangeTime=true
=== RUN   TestRangeGrantExcludesUpdatesBetweenCalls/RestoreLastWriteTime
    session_windows_test.go:145: writer blocked between ranges, released ID expired, fresh bytes=later, same wire tuple=true, same ChangeTime=false
--- PASS: TestRangeGrantExcludesUpdatesBetweenCalls (0.04s)
    --- PASS: TestRangeGrantExcludesUpdatesBetweenCalls/MappedView (0.01s)
    --- PASS: TestRangeGrantExcludesUpdatesBetweenCalls/PreserveBasicInfo (0.01s)
    --- PASS: TestRangeGrantExcludesUpdatesBetweenCalls/RestoreLastWriteTime (0.01s)
=== RUN   TestExistingWritableMappingRefusesPin
--- PASS: TestExistingWritableMappingRefusesPin (0.01s)
=== RUN   TestRangeGrantTeardown
=== RUN   TestRangeGrantTeardown/Release
=== RUN   TestRangeGrantTeardown/ReaderClose
=== RUN   TestRangeGrantTeardown/CancelRange
=== RUN   TestRangeGrantTeardown/CancelStream
=== RUN   TestRangeGrantTeardown/Expiry
=== RUN   TestRangeGrantTeardown/IdleTimer
=== RUN   TestRangeGrantTeardown/RevokeDevice
=== RUN   TestRangeGrantTeardown/Remove
=== RUN   TestRangeGrantTeardown/Overlap
=== RUN   TestRangeGrantTeardown/RegistryClose
--- PASS: TestRangeGrantTeardown (0.37s)
    --- PASS: TestRangeGrantTeardown/Release (0.01s)
    --- PASS: TestRangeGrantTeardown/ReaderClose (0.01s)
    --- PASS: TestRangeGrantTeardown/CancelRange (0.01s)
    --- PASS: TestRangeGrantTeardown/CancelStream (0.01s)
    --- PASS: TestRangeGrantTeardown/Expiry (0.01s)
    --- PASS: TestRangeGrantTeardown/IdleTimer (0.26s)
    --- PASS: TestRangeGrantTeardown/RevokeDevice (0.01s)
    --- PASS: TestRangeGrantTeardown/Remove (0.01s)
    --- PASS: TestRangeGrantTeardown/Overlap (0.01s)
    --- PASS: TestRangeGrantTeardown/RegistryClose (0.01s)
=== RUN   TestRangeGrantPoolEviction
--- PASS: TestRangeGrantPoolEviction (0.19s)
=== RUN   TestConcurrentRangesShareOnePin
--- PASS: TestConcurrentRangesShareOnePin (0.02s)
=== RUN   TestRangeGrantScopedToDeviceAndPermission
--- PASS: TestRangeGrantScopedToDeviceAndPermission (0.02s)
=== RUN   TestShellRoundTrip
=== RUN   TestShellRoundTrip/File
    isolated_shell_windows_test.go:92: PreDeleteItem flags=0x282, PostDeleteItem flags=0x282 hrDelete=0x270008 confirmed=true
    isolated_shell_windows_test.go:127: verified original absent, restored SHA-256 26ee60a527646c05260842bdc8bb86aa8aa9ef55fa8880f9611df8ae9229aa1c, test bin residue=0
=== RUN   TestShellRoundTrip/Directory
    isolated_shell_windows_test.go:92: PreDeleteItem flags=0x282, PostDeleteItem flags=0x282 hrDelete=0x270008 confirmed=true
    isolated_shell_windows_test.go:127: verified original absent, restored SHA-256 26ee60a527646c05260842bdc8bb86aa8aa9ef55fa8880f9611df8ae9229aa1c, test bin residue=0
--- PASS: TestShellRoundTrip (0.26s)
    --- PASS: TestShellRoundTrip/File (0.14s)
    --- PASS: TestShellRoundTrip/Directory (0.12s)
=== RUN   TestPreDeleteRecheckCancelsRealShell
    isolated_shell_windows_test.go:167: PreDeleteItem flags=0x282, policy change cancelled, original unchanged
--- PASS: TestPreDeleteRecheckCancelsRealShell (0.06s)
PASS
ok  	pane/daemon/internal/files	2.080s
=== RUN   TestRefuseBeforeShell
=== RUN   TestRefuseBeforeShell/NukeOnDelete
=== RUN   TestRefuseBeforeShell/OverQuota
=== RUN   TestRefuseBeforeShell/DirectoryOverQuota
=== RUN   TestRefuseBeforeShell/ZeroQuota
=== RUN   TestRefuseBeforeShell/BinFull
=== RUN   TestRefuseBeforeShell/Removable
=== RUN   TestRefuseBeforeShell/Network
=== RUN   TestRefuseBeforeShell/RAM
=== RUN   TestRefuseBeforeShell/Unknown
=== RUN   TestRefuseBeforeShell/NonNTFS
=== RUN   TestRefuseBeforeShell/LongPath
=== RUN   TestRefuseBeforeShell/ProbeFailure
--- PASS: TestRefuseBeforeShell (0.08s)
    --- PASS: TestRefuseBeforeShell/NukeOnDelete (0.01s)
    --- PASS: TestRefuseBeforeShell/OverQuota (0.01s)
    --- PASS: TestRefuseBeforeShell/DirectoryOverQuota (0.01s)
    --- PASS: TestRefuseBeforeShell/ZeroQuota (0.01s)
    --- PASS: TestRefuseBeforeShell/BinFull (0.01s)
    --- PASS: TestRefuseBeforeShell/Removable (0.01s)
    --- PASS: TestRefuseBeforeShell/Network (0.01s)
    --- PASS: TestRefuseBeforeShell/RAM (0.01s)
    --- PASS: TestRefuseBeforeShell/Unknown (0.01s)
    --- PASS: TestRefuseBeforeShell/NonNTFS (0.01s)
    --- PASS: TestRefuseBeforeShell/LongPath (0.01s)
    --- PASS: TestRefuseBeforeShell/ProbeFailure (0.01s)
=== RUN   TestPreDeleteNonRecycleAbort
--- PASS: TestPreDeleteNonRecycleAbort (0.01s)
=== RUN   TestConcurrentQuotaReservation
    policy_windows_test.go:166: 1 MiB budget, competing 600 KiB target refused while held, admitted after release
--- PASS: TestConcurrentQuotaReservation (0.00s)
=== RUN   TestPostDeleteRequiresBinItem
--- PASS: TestPostDeleteRequiresBinItem (0.00s)
=== RUN   TestAuthorizationBeforeShell
--- PASS: TestAuthorizationBeforeShell (0.01s)
=== RUN   TestLiveShareRecycleNeverCallsShell
=== RUN   TestLiveShareRecycleNeverCallsShell/file
    shell_windows_test.go:99: Shell submissions=0, original identity, timestamp and bytes unchanged
=== RUN   TestLiveShareRecycleNeverCallsShell/folder
    shell_windows_test.go:99: Shell submissions=0, original identity, timestamp and bytes unchanged
--- PASS: TestLiveShareRecycleNeverCallsShell (0.03s)
    --- PASS: TestLiveShareRecycleNeverCallsShell/file (0.02s)
    --- PASS: TestLiveShareRecycleNeverCallsShell/folder (0.02s)
PASS
ok  	pane/daemon/internal/recycle	0.906s
ok  	pane/daemon/internal/files	9.876s
ok  	pane/daemon/internal/recycle	0.695s
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	0.059s
ok  	pane/daemon/internal/files	2.155s
ok  	pane/daemon/internal/pairing	0.193s
ok  	pane/daemon/internal/recycle	0.198s
ok  	pane/daemon/internal/signaling	1.249s
ok  	pane/daemon/internal/store	0.462s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transport/mtls	0.346s
```

The separate residue check enumerated only the current SID’s D: bin entries matching the tests’ random extension format (`$I` or `$R` with `.p` followed by 12 base32 characters). It reported the following result.

```text
D: test-pattern bin entries = 0
```
