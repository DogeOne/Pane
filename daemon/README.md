# Pane for Windows

## Install or update

Download `Pane-Setup-v1.2.0-windows-amd64.exe` from [GitHub Releases](https://github.com/DogeOne/Pane/releases). Setup runs without elevation and defaults to `%LOCALAPPDATA%\Programs\Pane`. Run it again with the same destination to upgrade. The portable ZIP also contains `Pane.exe`, the command-line tools and the guides.

For unattended deployment, use `--install --silent --dir "D:\Apps\Pane" --no-shortcuts --no-launch`. Remove Pane through Windows **Settings → Apps → Installed apps**, or run `Pane-Uninstall.exe --uninstall --silent`. Pairings and settings stay in `%APPDATA%\Pane` unless you check the removal option or specify `--remove-data`.

The Windows amd64 commands include checked-in PE resources. From `daemon/`, regenerate the icon with `go run ./cmd/pane-resgen -generate-icon`. For example, refresh the desktop object with `go run ./cmd/pane-resgen -version 1.2.0 -desc "Pane Desktop" -internal pane-desktop -original Pane.exe -out cmd/pane-desktop/resource_windows_amd64.syso`. The [release script](../scripts/build-release.ps1) builds setup with the portable payload. A plain developer build of setup has no payload.

## Desktop application

Build from `daemon/` on Windows amd64 with Go 1.27 and the Microsoft Edge WebView2 Runtime installed. The GUI uses the pure-Go loader and COM bridge from `github.com/wailsapp/go-webview2` with direct Win32 calls. It loads the installed runtime without a C compiler, a separate loader DLL or a web server for the UI.

```powershell
$env:CGO_ENABLED = '0'
go build -trimpath -ldflags='-H=windowsgui' -o ../build/pane-desktop.exe ./cmd/pane-desktop
../build/pane-desktop.exe --version | Out-String
../build/pane-desktop.exe --help | Out-String
../build/pane-desktop.exe
```

The help and version flags write to stdout and exit without opening a window. Piping them in PowerShell captures output from the GUI executable. If the runtime is missing, install or repair Microsoft Edge WebView2 Runtime and reopen Pane.

Pane Desktop runs the daemon in the current Windows session. It shares the same protected `%APPDATA%\Pane` directory and pinned loopback admin API as `panectl`. Run `panectl status` or other commands while the panel is open. Stop any standalone `paned` using that directory before starting Desktop. Launching Desktop twice restores the existing panel. Closing the window hides it in the tray and keeps streams running. Right-click the tray icon for **Open Pane**, **Pair a Phone** or **Quit Pane**. The language follows the Windows display language at launch. Switch between 简体中文 and English in the sidebar to update the window and tray together.

| Option | Purpose |
| --- | --- |
| `--data-dir DIR` | Select a dedicated private directory. Use the same value with `panectl`. The WebView2 profile stays under `DIR\WebView2`. |
| `--mtls-addr IP:PORT` | Bind the business listener, default `:44771`. |
| `--pair-addr IP:PORT` | Bind the pairing listener, default `:44772`. |
| `--disable-mdns` | Skip multicast discovery. |
| `--ffmpeg-dir DIR` | Select a verified FFmpeg and FFprobe pair. Without this option Pane checks for both tools beside `pane-desktop.exe`, then in its `ffmpeg\bin` subdirectory, then on the current PATH. It leaves PATH unchanged. |
| `--start-minimized` | Launch in the notification area. |

1. **Overview** shows the live ports, private addresses, host fingerprint, device and share counts, and diagnostics. NVENC availability comes from a short hardware encode test. The address copy button copies the pairing endpoint.
2. **Pair Phone** generates a private, single-use QR and link valid for five minutes. Use the same LAN on both devices. Pane suggests a private address from a connected physical Wi-Fi or Ethernet adapter when available. If multiple adapters are present, choose the address reachable by the phone and enter it with the pairing port before generating the code. After the phone signs the challenge, check its ID and compare all six digits on both screens. Click **Confirm Pairing** only on a match. Otherwise click **Reject**. Cancel an unused invitation before generating another.
3. **Shared Folders** opens the Windows folder picker. Choose a local directory and a unique share ID. Browse, Info and Preview are selected by default. Grant Search, Download, Upload and Organize individually. Overlapping paths use the strictest permissions and recycling remains disabled. Removing a share leaves the files on disk.
4. **Paired Devices** shows public identity summaries and timestamps. Confirm **Revoke Now** to disconnect that device immediately. A revoked device needs a fresh identity to pair again.

The embedded page uses WebView2 messages and bundled assets offline. Admin authentication stays in Go. The normal tests exercise the controller over loopback without a display. To also check the installed runtime, native dialog options, tray and hidden bilingual UI, set `$env:PANE_DESKTOP_SMOKE = '1'` in an interactive Windows session and run `go test -count=1 -v ./internal/desktop ./cmd/pane-desktop`.

## Standalone daemon and CLI

[`paned`](cmd/paned/main.go) runs in the current Windows user's session. Build both commands with Go 1.27 on Windows amd64 and a separately verified FFmpeg and FFprobe pair. The CLI uses the pinned pure-Go `github.com/skip2/go-qrcode` module to render QR codes offline.

```powershell
$env:CGO_ENABLED = '0'
go build -trimpath -o ../build/paned.exe ./cmd/paned
go build -trimpath -o ../build/panectl.exe ./cmd/panectl
../build/paned.exe --ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'
```

Use a second terminal under the same account. The default data directory is `%APPDATA%\Pane`. To choose an empty, dedicated directory, pass the same `--data-dir DIR` to both commands before any subcommand. The directory contains private SQLite ledgers, the sealed host trust anchor, HLS workspaces and a per-start admin TLS pin and token. The server validates its owner and ACL and blocks file access to this tree, even through a share of the parent. A second daemon cannot open the same live operation ledger. Startup fails closed if a configured root is missing or has been replaced. Restore the expected root before restarting.

```powershell
../build/panectl.exe status
../build/panectl.exe share add movies 'D:\Movies' --browse --search --stat --preview
../build/panectl.exe share list
../build/panectl.exe pair --ttl 5m
../build/panectl.exe devices
../build/panectl.exe revoke phone_id
../build/panectl.exe share remove movies
```

Only named permissions are granted. Use `--download`, `--upload`, `--organize` and `--recycle` separately. The live recycle policy refuses deletion with `recycle_unavailable`. Uploads use `keep_both` because the LAN service has no host overwrite confirmation UI. Share configuration is signed and persisted with the root's Windows object identity. Removing a share or revoking a device erases its saved positions. Use Ctrl+C to stop the daemon.

## Client interoperability

The default LAN ports are TCP 44772 for pairing and 44771 for business requests. Use `--pair-addr` and `--mtls-addr` to change them. Local administration uses a separate, pinned loopback listener on an ephemeral port. The `_pane._tcp.local.` service advertises the business port, version, host ID, the first 16 hex digits of the SPKI digest and both ports. Discovery is best effort. Use `--disable-mdns` and supply `--lan-hint host:port` to the pair command for manual discovery. A hint identifies the pairing address.

1. Scan the canonical invite or decode the unpadded base64url value in `pane://pair?invite=...`. Keep the displayed QR and token private. Pin the **full** SHA-256 SPKI digest from the QR before sending the invite. Use TLS 1.3, ALPN `h2`, a client identity certificate and the [signed challenge exchange](../shared/protocol/README.md#v1-interoperability-decisions). The host returns its confirmation on `POST /pair/response` after the PC user compares the six digits and explicitly enters `y` or `yes`.
2. On each LAN request, send the client's observed numeric TCP endpoints in `Pane-Client-Endpoint` and `Pane-Server-Endpoint` as IP and port pairs. Send `Pane-LAN-Permission` as `granted`, `system_picker` or `not_required` only when applicable. Send `Pane-Direct-Evidence: interfaces,routes,no-proxy,no-redirect` only after all four independent client checks pass. The PC independently checks the connected socket, listener, subnet, on-link route, adapter, proxy and WFP evidence. Incomplete checks pause the path. A path change cancels active sends. Local integration tests bind both endpoints explicitly to loopback. A wildcard listener does not get that exception.
3. Connect to the business port using the approved certificate and the saved host pin. Keep a single HTTP/2 connection for a playback or staged upload. Disconnecting releases those resources. A fresh opaque file ID can be obtained by stat or browse. Renew short-lived grants before continuing a long playback. Discard previously buffered data on version mismatch or revocation.

The server sends `media_abort` for stale grants before delivery starts. If data is already in flight it resets the affected HTTP/2 stream. Discard incomplete bodies. Track the largest `Pane-Media-Cache-Epoch` response header value on each connection. When it advances, drop cached media from older epochs and revalidate before reuse, including after a pause. A diagnostics request can check the epoch while idle. An explicit range cancellation on the control lane leaves a valid grant reusable for the next seek.

For an upload commit or file mutation retry, keep the original binding and body and send a new envelope. A completed receipt survives reconnect and daemon restart until the original expiry. Retrieval rechecks the authenticated device, share grants, current permissions and payload digest. Removing and recreating a share invalidates the previous grant.

Use the [v1 schemas](../shared/protocol/README.md) and one validated envelope per HTTP body where a message exists. Send requests under `/v1/`. File methods, media pulls and catch-up are POST. The route names below map to schema `kind` values.

| Route | Request and response |
| --- | --- |
| `files/browse`, `files/search`, `files/stat` | Same-named control payload. Browse and search return a page of up to 256 entries with an optional live traversal cursor. Stat returns an entry. |
| `files/organize`, `files/recycle` | `organize` or `recoverable_delete`. Bind the destination as target and the source, if any, in arguments. For recycle bind the target and both mode and failClosed. |
| `files/upload/start`, `files/upload/chunk`, `files/upload/commit` | `upload` and `upload_chunk` return `upload_ready` on the transfer lane. Use the control lane and [CommitBody](internal/transfer/upload_windows.go) digest for `upload_commit`. |
| `files/download/chunk`, `files/download/finish` | `download` and `finish_download` return a hashed chunk and a verified whole-file digest. Chunks are at most 1 MiB decoded. |
| `media/original-range`, `media/tail-read` | `original_range`, `tail_read` return `original_bytes` or `media_abort`. |
| `media/start`, `media/fmp4-get`, `media/hls-get` | `start_playback` returns a sequence-zero init or a ready playlist. Pull via `fmp4_get` or `hls_get`. |
| `media/position`, `media/cancel` | Send `position` with the current original timeline. The server checks the playhead against its own window. Send `cancel` on the control lane with the target request ID. |
| `events/catch-up` | `catch_up` with `sinceSeq` returns one direct-only notification. Advance to its sequence and repeat. On HTTP 204 advance to `Pane-Latest-Seq`. Check `Pane-History-Incomplete` for gaps. |

HTTP resources without a matching request or aggregate response schema use plain JSON. GET `diagnostics` returns sanitized status and a capability matrix. GET `shares` returns an array of effective permissions. POST `media/probe` accepts `fileId` and `fileVersion`. POST `media/hls-playlist` and `media/stop` accept `sessionId`. PUT `playback/progress` accepts `shareId`, `relativePath`, `fileVersion`, `positionMs` and `durationMs`. GET the same path with URL-encoded `shareId` and `relativePath` to retrieve the live version's position and UTC `updatedAt`. The authenticated device is implicit.

The body limit is 64 KiB, or 1500 KiB for a base64url upload chunk. Unknown fields, duplicate members and wrong lanes are rejected. Schema errors return HTTP 400, oversized requests 413 and saturated workers 429. File denials and ledger conflicts carry sanitized v1 errors. Successful stop, cancel and position storage return HTTP 204.
