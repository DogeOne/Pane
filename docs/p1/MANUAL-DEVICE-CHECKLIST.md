# Physical device acceptance · 真机测试清单

[Gate decision](../p0/SUMMARY.md) · [Windows setup](../../daemon/README.md) · [Android setup](../../android/README.md) · [Local LAN evidence](07-offline-lan.md)

**All boxes start open.** Use a Windows 11 PC and a physical Android 17 phone (API 37). Sections 1–5 and 7 cover the LAN trial. Mark later-phase controls **blocked** when the build has no matching UI or transport. A refusal can pass a negative test while the positive trial remains open.

For each case record date, tester, commit, artifact SHA-256, Windows build, phone/OS, driver, network class, attempts, observed result and a sanitized evidence reference. Use **pass / fail / blocked / untested**. Never capture a live QR, SAS, keys, addresses, user paths, session text or personal notifications. Use disposable devices or test profiles, sample files you control and authorized test sessions. Keep local access to the PC for recovery.

## 1 · Start offline and prove the file boundary

- [ ] While online, run `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-all.ps1` from the repository root. Save `build/SHA256SUMS.txt`. Install `build/pane-debug.apk` on the test phone, for example with `D:\Android\Sdk\platform-tools\adb.exe install -r .\build\pane-debug.apk` on a single authorized device. Disconnect USB before LAN measurements.
- [ ] Put both peers on the same private subnet with client isolation off. Unplug the router WAN cable, disable cellular fallback and verify both peers have lost Internet access. Keep Wi-Fi, local routing and multicast running. Cold-start both apps with WAN still disconnected.
- [ ] Create a private NTFS test folder at `D:\PaneTrial` with a short movie, a tail-indexed MP4, a subfolder and a separate, unshared sibling. Use two Windows terminals under the same account.

```powershell
# Terminal A, repository root
.\build\paned.exe --ffmpeg-dir 'D:\Agent\Tools\ffmpeg\bin'
```

```powershell
# Terminal B
.\build\panectl.exe status
.\build\panectl.exe share add trial 'D:\PaneTrial' --browse --stat --preview
.\build\panectl.exe share list
```

- [ ] Run sections 2–4 with WAN disconnected. After pairing, connect to the business listener, browse into the subfolder, refresh, play, seek, stop and reopen. Confirm the sibling and PC data directory never appear. Check the PC position after reconnect and daemon restart. Remove `trial` during playback with `.\build\panectl.exe share remove trial`. Reads must stop, old grants must fail and re-adding the share must not revive them.
- [ ] With an authorized v1 test client, try an overlapping restricted share, an alias and a junction. Reject unauthorized reads. Attempt `recoverable_delete` only on a disposable copy with explicit test permissions. Expect `recycle_unavailable` and unchanged bytes. Never substitute permanent deletion. Record separate second-volume, mount, removable-storage, quota and interrupted-publication tests on isolated storage when available. Verify hashes and destination identity before reconciling a receipt.
- [ ] Recheck [T07 follow-ups](../../TASKS.md) with a second test device or client. Change only mtime around a blocked transfer and measure the 250 ms poll window. Cancel an idle download and check `Close` counts and final writer access (M1). Submit the same ID without authorization from the second client and check denial and continued delivery to the owner (M2).

## 2 · Android 17 LAN permission and service picker

- [ ] On first launch unlock Pane and deny `ACCESS_LOCAL_NETWORK`. Try discovery and a numeric pairing IP, then a saved business IP. Check for guidance and zero unauthorized NSD or socket traffic. Repeat denial until the system stops prompting. Confirm the settings route works without a prompt loop.
- [ ] With broad access unavailable, open the system picker (`FLAG_SHOW_PICKER`). Cancel once, then select a PC. Permit only that service, its advertised ports and its current network. A different PC, arbitrary IP or port must stay blocked. Picker selection alone cannot establish identity.
- [ ] Repeat selection while stopping the advertiser **before its first update** (T08 edge case), then after the first update. Also change the address, port or network and interrupt the subscription. Record timing. Stale grants must be cleared and access must require reselection.
- [ ] Grant broad LAN access in system settings. Confirm `_pane._tcp.local.` discovery. Repeat with `paned --disable-mdns` and a numeric host hint via `panectl pair --lan-hint IP:44772`. Use the real LAN IP in place of `IP`. Verify manual pairing on TCP 44772 and business access on TCP 44771.
- [ ] Revoke the permission in Settings while browsing and again mid-stream. Observe cancellation or process restart, loss of old access and clear guidance. Grant it again and require fresh path and identity verification before resuming.

## 3 · Camera, SAS and immediate PC revocation

- [ ] Run `.\build\panectl.exe pair --ttl 5m`. Deny camera access once and verify the manual invitation flow remains available under the same LAN permission. Grant camera access and scan a fresh QR directly from the PC. Check that scanning works with WAN unplugged.
- [ ] Compare **all six digits**. Reject one trial at the PC, let another expire and retry an already consumed invitation. None may enroll a phone. On a fresh match enter `y` on the PC and verify the new device with `.\build\panectl.exe devices`. Never approve a mismatch.
- [ ] During original playback and again during transcode, run `.\build\panectl.exe revoke DEVICE_ID` using the listed test ID. Check immediate socket closure, termination of active sends and loss of access on reconnect. Check that a second paired device remains usable. Record time to last new byte and to playback stop separately.
- [ ] A closed connection can also mean an outage. Check the PC list directly. To pair again after PC revocation use **Rotate phone identity** on a test profile, then a fresh QR. Rotation discards **all** local pairings and progress. Revoke the retired identity on other PCs separately.

## 4 · Hardware identity and biometric gate

- [ ] With a strong biometric enrolled, cold-launch, cancel `BiometricPrompt`, fail authentication and succeed. No host data should be visible before success. Background for less than and then longer than the default 30 seconds, lock/unlock and restart. Check state and relocking.
- [ ] In an authorized diagnostic build inspect the AES wrapping key's `KeyInfo` security level. Record software, TEE or StrongBox without exporting key material. Verify that the same sealed identity reconnects after reboot. On a disposable profile test a missing wrapping key or corrupted seal and require refusal.
- [ ] With the operation harness, trigger delete, approval, remote control and lowering protection independently. Each must require fresh strong authentication. Cancel a prompt, change a target or digest, wait past 15 seconds, reuse a consumed token and background during confirmation. None may act. One fresh token may authorize only its matching operation, subject to server policy.

## 5 · Clash, VPN and network changes (A2)

- [ ] From a verified LAN stream, toggle Clash on the PC and VPN on the phone separately. Test off, TUN, app exclusion, direct rule, system proxy, PAC and private DNS. Switch Wi-Fi networks and Wi-Fi to cellular during a read. Repeat during pairing and a transfer.
- [ ] Check cancellation **before** revalidation. Missing route, interface, identity, proxy or redirection evidence must keep transmission paused. Record sanitized reasons and time to stop. A VPN-free interface or bypass rule alone is insufficient. Never disable the guard to complete the test.
- [ ] Restore the original direct network. Verify current permission, both endpoints and pins before new bytes. Record recovery time and any explicit reconnect. Restore all prior network settings.

## 6 · Remote IPv6 and IPv4 (separate transport gate)

- [ ] Restore WAN. Use a build with authenticated WebRTC on both peers and independent networks. If unavailable, mark blocked. Do not expose the LAN listeners to the Internet. Test IPv6, IPv4, dual stack and cellular NAT separately, including restricted UDP and unreachable STUN.
- [ ] Verify signed descriptions, DTLS pins and the actual selected ICE pair on both ends before sending. Record only address family and candidate types (`host`, `srflx`, `prflx`). Force a network or pair change. Reject a relay, unverifiable path or stale permit. No TURN, UPnP or PCP.
- [ ] Repeat with the Clash matrix. Record successes/attempts, setup and recovery time, throughput, cancellation and control p95. Compare with the [loopback baseline](../p0/04-playback-and-concurrency.md) separately.

## 7 · Media3, RTX 3080 and one timeline (A3/A6)

- [ ] Use known time markers in a long 4K film, HDR/10-bit, irregular VFR and long GOP material, multiple audio tracks, complex ASS and bitmap PGS. Note codec, phone decoder, GPU, driver, first frame, seek latency, A/V drift, stalls, battery and memory. Confirm active NVENC via actual encoder diagnostics. Separate software fallback, HEVC probe and unsupported tracks.
- [ ] Play the original. Jump to the uncached last tenth of the tail-indexed MP4 and rapidly seek back and forth. Check byte ranges, tail offset, cancellation of superseded requests, correct frame and invalidation after a version change. Continue past two minutes to exercise grant renewal.
- [ ] Force original → 1080p → 720p → 480p → original. Compare the app slider, MediaSession and visible frame against the same source timestamp. Seek inside and outside the buffered window. Confirm reuse inside, a new session outside and preserved position on quality switches. Verify resume after pause, stop and restart.
- [ ] Inspect sequential fMP4 init then ordered fragments. Exercise audio-only and session HLS with a compatible test client. Fetch each listed HLS segment immediately. Stall the producer and verify there are no predicted entries. Use a track-selecting harness for ASS/PGS if the app requests `none`. Record text conversion, styling loss, burn-in or refusal separately.
- [ ] During a concurrent transfer test slider and ±10 s seeks, brightness/volume gestures, rotation, fullscreen, 0.5×–3×, PiP entry/exit, background audio, lock-screen controls, Bluetooth buttons and headset loss. PiP may have no slider. Close the task and check that playback, service, encoders and power leases end.

## 8 · Desktop sessions, notifications and power

- [ ] In `daemon` run `go run ./cmd/pane-agent-probe` for inventory. In separate authorized disposable **Codex** and **Antigravity** sessions, record all [eight capabilities per app](../p0/07-agent-adapters.md). Distinguish unverified, failed, official entry, remote desktop and demonstrated native support.
- [ ] Locate duplicate names across projects by ID, follow live state, continue the original conversation, interrupt only its active turn, create a separate task and verify receipt of sample attachment contents. Race desktop and phone approvals. Change the turn and expire a request. Require one valid resolution, no stale write and authoritative reconciliation after a lost receipt.
- [ ] Trigger completion, reply and approval events in foreground, locked, Doze, offline, process death and permission-denied states. Expect no push while offline. Reconnect, deduplicate by ID and key, check a retention gap and suppress resolved approvals. Hide details on the lock screen. Record official-client alerts separately.
- [ ] On AC and battery, compare idle to active playback and transfer. Stop one lease, then the last. Check Windows sleep requests return to baseline without forcing the screen on. Observe screen off, lid closed without an external display, Win+L, intentional sleep/wake and reboot before sign-in. The per-user daemon should be absent before login. Retest after local login.
- [ ] For each already authorized remote desktop option (Sunshine + Moonlight, Chrome Remote Desktop, Sunlogin), check reachability, changing frames, sound, pointer, Chinese input, Windows authentication and return to the **same** desktop and agent sessions. Record black/frozen output separately from PC availability. Keep credentials with the owner and leave login, drivers and lid policies unchanged.

## Close the trial

- [ ] Revoke test devices on each PC, remove the test share, stop `paned` with Ctrl+C and check for orphan FFmpeg/FFprobe processes. Restore WAN, cellular, permission and proxy settings. Retain only sanitized results.

| Case | Build and device | Expected / observed | Attempts and timing | Outcome and evidence | Tester / date |
| --- | --- | --- | --- | --- | --- |
|  |  |  |  | Untested |  |
