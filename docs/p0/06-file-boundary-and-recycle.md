# P0-06 · Pane file boundaries and recoverable deletion

**Passed on Windows amd64 build 26200, 2026-12-27.** Go 1.27.5 ran with `CGO_ENABLED=0`. The two packages passed 23 top-level tests and 16 subtests. Both a regular file and a directory containing a nested file completed real D: Recycle Bin round trips. The SHA-256 of the restored bytes matched in both cases. The tests found **zero remaining test items**. Vet, the full daemon suite and the build passed.

## Observations on this machine

D: was a local fixed NTFS volume. The current user had `NukeOnDelete=0` and `MaxCapacity=40582` MB in the volume's Explorer BitBucket key. The checks read registry settings without changing them. The tests created real junctions, a file symlink, hard links, a named stream, a distinct short name and an isolated directory with a restrictive ACL. No volume mount configuration or machine privilege was changed.

The supplied `IFileOperation` IID ending in `c9f6` returned `E_NOINTERFACE` (`0x80004002`). The [Windows SDK declaration](https://github.com/microsoft/win32metadata/blob/main/generation/WinSDK/RecompiledIdlHeaders/um/ShObjIdl_core.h#L17401) and local COM registration use `{947aab5f-0a5c-4c13-b4d6-4bf7836fc9f8}`. This implementation uses that IID with CLSID `{3ad05575-8857-4850-9277-11b85bdb8e09}`.

On this build, denying delete sharing on the target until the pre-delete callback caused a Shell sharing violation (`0x80270028`). The target now retains a verified read and delete handle with read and delete sharing. Parent handles stay pinned. The callbacks saw `0x282`, including the recycle bit `0x80`. Both successful deletes returned `hrDelete=0x270008` and a non-null destination item. Shell's successful HRESULT can be nonzero.

## What the tests established

| Boundary | Check and observed result |
| --- | --- |
| Host paths and components | Traversal, absolute and device paths, backslashes, empty segments, controls, invalid UTF-8, wildcard characters and trailing spaces or dots returned `invalid_path`. DOS devices with mixed case, extensions or superscript digits returned `reserved_dos_device`. Named streams returned `ads`. |
| Roots and descendants | A real junction at the root, above the root or below it, and a file symlink returned `reparse_point`. A second test converted a registered empty root to a junction in place with `FSCTL_SET_REPARSE_POINT`. Stat and browse refused it and the registry hid it. The test removed the reparse data afterward. A multi-link file returned `multi_hardlink`. Blocked children leaked no entries, previews or search hits. |
| Short names and overlap | The long spelling, lower case, a real 8.3 alias and an enclosing whole-drive share all respected the restricted nested share. Both path and token references to a share root failed mutation. A destination cannot overwrite an existing object or relocate an ancestor of a registered share. |
| Permission and ACL checks | Read-only shares refused upload, organization and recycling. Preview and download were independently checked. Both directions of cross-share operations were tested. Windows refused creates and moves into a listable directory whose test-only DACL denied adding files and subdirectories. Existing read-only bytes stayed intact. |
| Revocation and tokens | Wrong-device and expired tokens returned `file_id_expired`. Adding an overlapping policy and removing a covering share stopped active readers. Removal closed their handles, invalidated tokens, suppressed search hits, browse and listing, and stopped a pending upload. Reusing a share name did not revive its tokens. |
| A4 and versions | A path replacement left the original handle pointing at the original bytes. The reader stopped with `version_mismatch`, and the old ID and version could not access the replacement. Tests checked range overflow, a short tail read, context cancellation, an actual pipe, decimal-string version fields, and `external_reopen_unsafe` for path-based consumers. |
| Publication and movement | Verified upload, mkdir, copy, rename and move passed. Digest and length mismatches returned `digest_mismatch` with no published file or staging residue. The cross-volume file and directory commit routines ran on isolated D: endpoints. Failed verification kept the source. Verified publication preceded source disposal. |
| Recoverability policy | Injected disabled, over-quota file and recursive directory, zero quota, full bin, removable, remote, RAM, unknown drive, non-NTFS and probe failure cases all stopped before Shell submission. A real overlength path also stopped. Each returned `recycle_unavailable` with identical file ID, modification time and bytes. |
| Shell cancellation and recovery | Missing recycle flags and copy-delete flags produced `E_ABORT`. An injected policy change in a real `PreDeleteItem` cancelled the operation with the original intact. Failed HRESULTs and missing bin items were rejected. A path swap before authorization was refused. Simulated loss of the original name after authorization exercised independent file and directory rollback. |
| Real Shell round trips | Each test used a unique random extension. It checked that the original path disappeared, exactly one matching `$I` and `$R` pair appeared, wrong-device and wrong-destination restore attempts failed, and the authorized restore reproduced the digest. It checked for zero matching bin entries and no staging residue. Go removed the restored fixtures with their temporary directories. A separate D: test-extension scan also returned zero. No bin-wide cleanup ran. |

## Integration and limits

- Create a `files.NewRegistry` per host policy, register absolute local drive or folder paths administratively, and close it on shutdown. Supply the authenticated device ID separately. Map validated wire inputs to `files.Path` or `files.ID`. Use `files.Reject` for the wire error. A raw `FileVersion.FileID` never grants access. Tokens expire after two minutes. The registry and receipts are in memory.
- Each request walks the registered root again and compares it with an anchored `os.Root`. Single-component [relative opens](https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/wdm/nf-wdm-zwcreatefile) check the normalized GUID path, direct parent, volume, file ID, attributes and link count. Permissions intersect across covering roots. Revalidate cached results with `SearchHit` or `Stat` before showing them. The live traversal is a baseline for T04 indexing.
- Supply `OpenVerifiedReader` to a pipe or as process stdin. Observe `Done()`, cancel the consuming process and close the reader on every exit. [CreateFileW sharing](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-createfilew) and [rename semantics](https://learn.microsoft.com/en-us/windows-hardware/drivers/ddi/ntifs/ns-ntifs-_file_rename_information) allow a pathname and an open handle to diverge. All external path reopens are currently refused.
- Organization requires `organize` on both endpoints plus Windows access. Upload is create-only. The server reserves the `.pane-tmp-` component prefix for unpublished files. Staged copies hash the input and independently read back the flushed destination. Cross-volume directory moves recheck the published files again before source disposal. Errors after publication may leave an extra verified copy and require reconciliation.
- Call `recycle.Delete` only after fresh confirmation and ledger reservation. The Shell adapter uses one locked STA, [single-item operation flags](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/nf-shobjidl_core-ifileoperation-setoperationflags) and a per-item progress sink. The gate checks the bound volume GUID, fixed NTFS, local policies, explicit per-volume settings, free quota including current occupancy, and the longest UTF-16 path including descendants. Unknown settings fail closed.
- The [transfer flag](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/ne-shobjidl_core-_transfer_source_flags) is conditional. Before submission the service requires access to the user's real bin and room for an owner-only, SHA-256-verified sibling recovery copy. This costs a full additional copy and open handles proportional to tree size. Inaccessible or encrypted inputs, ambiguous streams and insufficient storage can therefore block deletion. [PreDeleteItem](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/nf-shobjidl_core-ifileoperationprogresssink-predeleteitem) rechecks the policy, authorization and tree. [PostDeleteItem](https://learn.microsoft.com/en-us/windows/win32/api/shobjidl_core/nf-shobjidl_core-ifileoperationprogresssink-postdeleteitem) checks the new item against the retained handle, original tree, current user's bin and matching original-path metadata. No failure invokes a permanent-delete fallback.
- `recycle.Restore` accepts the in-memory receipt, original device and original authorized destination with both `organize` and `recycle`. It verifies the pair and descendants again, renames without replacement, then retires only the matched metadata. Only recognized v1/v2 metadata is accepted. Shell execution is external and cannot be made atomic with a policy change. If an armed operation lacks positive confirmation, the guard checks for the original or attempts a no-overwrite byte recovery. On a collision, process crash or uncertain authorization, a private recovery copy can remain for local reconciliation. This emergency copy preserves file contents, without promising the original ACLs, timestamps or file ID. Never automatically replay an uncertain delete.
- Only D: was approved for scratch writes. A physical second-volume move, live removable or network media, an actual volume mount, real registry disablement or quota exhaustion, power loss and FFmpeg playback remain unverified. A junction exercises the mount-point reparse tag. Hardware and policy exceptions should be retested in a disposable environment before widening support.

## Reproduction

From the worktree root, set `$approvedTmp` to the approved isolated scratch parent. The session-specific path is omitted. The test directory, Go work files and build cache all used this parent. The following PowerShell commands ran with the portable toolchain. The verification process exited 0. Vet and build produced no output.

```powershell
$scratch = Join-Path $approvedTmp 't03-test'
New-Item -ItemType Directory -Force -Path $scratch | Out-Null
$env:TEMP = $scratch
$env:TMP = $scratch
$env:GOCACHE = Join-Path $scratch 'gocache'
$env:Path = 'D:\Agent\Tools\go\bin;' + $env:Path
$env:CGO_ENABLED = '0'
Set-Location daemon
go vet ./...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go test -count=1 -v ./internal/files/... ./internal/recycle/...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go test -count=1 ./...
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go build ./...
```

### Exact output

```text
=== RUN   TestInvalidTargets
--- PASS: TestInvalidTargets (0.00s)
=== RUN   TestJunctionLinksAndStreams
    boundary_windows_test.go:68: file symlink available
--- PASS: TestJunctionLinksAndStreams (0.08s)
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
--- PASS: TestOrganizeAndPublish (0.07s)
=== RUN   TestRootMutationGuards
--- PASS: TestRootMutationGuards (0.01s)
=== RUN   TestReadOnlyAndEndpointPermissions
--- PASS: TestReadOnlyAndEndpointPermissions (0.08s)
=== RUN   TestWindowsDestinationACL
--- PASS: TestWindowsDestinationACL (0.01s)
=== RUN   TestRevocationDuringUpload
--- PASS: TestRevocationDuringUpload (0.01s)
=== RUN   TestCrossVolumeMoveCommit
--- PASS: TestCrossVolumeMoveCommit (0.01s)
=== RUN   TestUnconfirmedRecycleRollback
=== RUN   TestUnconfirmedRecycleRollback/file
=== RUN   TestUnconfirmedRecycleRollback/folder
--- PASS: TestUnconfirmedRecycleRollback (0.04s)
    --- PASS: TestUnconfirmedRecycleRollback/file (0.02s)
    --- PASS: TestUnconfirmedRecycleRollback/folder (0.02s)
=== RUN   TestRecycleRechecksIdentity
--- PASS: TestRecycleRechecksIdentity (0.01s)
=== RUN   TestCrossVolumeDirectoryCommit
--- PASS: TestCrossVolumeDirectoryCommit (0.02s)
=== RUN   TestA4VerifiedStreamAndRange
--- PASS: TestA4VerifiedStreamAndRange (0.01s)
PASS
ok  	pane/daemon/internal/files	0.565s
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
--- PASS: TestRefuseBeforeShell (0.12s)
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
=== RUN   TestPreDeleteRecheckCancelsRealShell
    policy_windows_test.go:141: PreDeleteItem flags=0x282, policy change cancelled, original unchanged
--- PASS: TestPreDeleteRecheckCancelsRealShell (0.12s)
=== RUN   TestPostDeleteRequiresBinItem
--- PASS: TestPostDeleteRequiresBinItem (0.00s)
=== RUN   TestAuthorizationBeforeShell
--- PASS: TestAuthorizationBeforeShell (0.01s)
=== RUN   TestShellRoundTrip
=== RUN   TestShellRoundTrip/File
    shell_windows_test.go:77: PreDeleteItem flags=0x282 authorized=true, PostDeleteItem flags=0x282 hrDelete=0x270008 confirmed=true
    shell_windows_test.go:121: verified original absent, restored SHA-256 26ee60a527646c05260842bdc8bb86aa8aa9ef55fa8880f9611df8ae9229aa1c, test bin residue=0
=== RUN   TestShellRoundTrip/Directory
    shell_windows_test.go:77: PreDeleteItem flags=0x282 authorized=true, PostDeleteItem flags=0x282 hrDelete=0x270008 confirmed=true
    shell_windows_test.go:121: verified original absent, restored SHA-256 26ee60a527646c05260842bdc8bb86aa8aa9ef55fa8880f9611df8ae9229aa1c, test bin residue=0
--- PASS: TestShellRoundTrip (0.19s)
    --- PASS: TestShellRoundTrip/File (0.07s)
    --- PASS: TestShellRoundTrip/Directory (0.12s)
PASS
ok  	pane/daemon/internal/recycle	0.488s
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	0.056s
ok  	pane/daemon/internal/files	0.696s
ok  	pane/daemon/internal/pairing	0.204s
ok  	pane/daemon/internal/recycle	0.578s
ok  	pane/daemon/internal/signaling	1.305s
ok  	pane/daemon/internal/store	0.500s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transport/mtls	0.365s
```
