# Pane

Pane pairs a personal Android phone with a Windows PC. The planned first trial runs on an offline LAN. It uses NSD/mDNS or a manual address for discovery and pinned mutual TLS over HTTP/2 for business requests. Outside the LAN the design uses authenticated WebRTC DataChannels over verified direct paths. No TURN or automatic handoff to other apps. Agent conversations stay on the PC and notifications arrive only over a verified connection.

The Windows daemon can initialize a protected identity. The [pairing and revocation tests](docs/p0/02-pairing-and-revocation.md) exercise both peers on loopback. The [roadmap](TASKS.md) schedules LAN integration for T07 and the Android client for T08.

| Directory | Role |
| --- | --- |
| [daemon/](daemon/README.md) | Windows daemon `paned` and planned control utility `panectl` |
| [android/](android/README.md) | Planned Kotlin, Compose and Media3 client (`dev.pane.app`) |
| [shared/protocol/](shared/protocol/README.md) | v1 schemas and runtime invariants for both transports |
| [scripts/](scripts/) | Local environment probe and T01 verification |
| [docs/p0/](docs/p0/01-build-and-deps.md) | Evidence, dependency choices and open blockers |

## Astra review constraints

- **A1** Rotate discovery channels per independent device pairing key, tolerate adjacent buckets, grant zero rights by channel name and revoke immediately.
- **A2** Verify both routes and proxy risks plus the selected ICE pair for WebRTC. Pause when evidence is insufficient.
- **A3** Keep app and system playback controls on the original timeline through seeks and quality changes.
- **A4** Reuse validated Windows handles or pipes. Reject unsafe external path reopens.
- **A5** Gate both discovery and LAN sockets on Android 17+ permission state and handle runtime revocation.
- **A6** Separate original byte reads from sequential fMP4 transcoding. Session HLS fallback lists only ready segments.

## Verify T01

From the repository root on Windows PowerShell 5.1 run

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-t01.ps1
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/check-env.ps1 -Json
```

The first command checks the scaffold, schema structure, audit and probe accuracy. Exit 0 means those checks passed. Missing development tools remain visible in the second command's sanitized JSON and may block later tasks. Neither script installs dependencies or edits system settings.
