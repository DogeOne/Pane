# P0-02 · Windows pairing, signaling and revocation

**Passed on Windows amd64, build 26200, on 2026-12-27.** The required command passed 19 tests. The full daemon suite includes three additional storage tests. The checks used Go 1.27.5, `CGO_ENABLED=0`, the current Windows user's real DPAPI and file-backed SQLite databases in isolated test directories.

The LAN test uses an in-process Go phone and PC over loopback TCP with TLS 1.3 and HTTP/2. It uses a numeric local address, no proxy, DNS, STUN or rendezvous service. The test run used `GOPROXY=off` after dependency download. The tests did not change the machine's network configuration. Physical Android QR scanning, two-device testing with the WAN unplugged, user interaction and actual WebRTC/ICE transport remain unverified. The DTLS test supplies real ephemeral certificate DER directly to the verifier.

## What the tests established

| Boundary | Observed result |
| --- | --- |
| Local key protection | The identity survived reopening. Altered, truncated and extended blobs and incorrect DPAPI purposes failed closed. Replacing one device's encrypted secret with another's failed. Corrupt host identity material prevented startup. |
| SQLite bytes | The pairing test read the live database, its WAL and the closed, checkpointed database. It searched for the Ed25519 private key, seed and 32-byte pair secret in raw bytes, lowercase hex, base64url and standard base64. Zero matches. Both public SPKIs were present in the checkpointed file as positive controls. |
| Offline QR and proofs | Expired, unknown, altered and reused invitations failed. Exactly one of 16 concurrent consumers succeeded. Wrong QR digest, changed keys, swapped signing roles, invalid proofs and expired challenges failed. Both displays matched. A peer-sent confirmation, another TLS identity's copy of a response, a wrong lane and an unknown version failed. |
| Local approval | The device was absent during the host approval callback. Refused, mismatched, expired or repeated confirmations failed. Both endpoints obtained the same secret after approval. Different peers and changed transcripts produced different keys. |
| A1 discovery | The resolver accepted only `t-1`, `t`, `t+1` and rejected `t-2`, `t+2`. Rollover removed the oldest bucket. Tests reached the per-channel and per-device limits and verified device isolation. Every match had `grantsAuthorization=false`. |
| Untrusted signaling | Altered signatures or content, unexpected sender, recipient or role, malformed JSON, expired, inverted, long or future lifetimes, and relay candidates failed. Mismatched session IDs, description hashes, nonces, candidate sender pins and candidates preceding the answer failed. |
| Fingerprints | Session and media fingerprints were checked as one set. Missing, extra, duplicate declarations, unsupported hashes, malformed SDP pins and mismatches failed. The verifier accepted the remote P-256 DER at both ends and rejected the wrong DER, wrong role, incomplete exchange, revoked peer and expired session. |
| Replay | Both endpoints closed and reopened SQLite. Each previously accepted offer, answer and candidate returned the durable replay error. Only one concurrent insertion won across two handles. The ledger retained entries through skew and pruned expired rows. |
| Business TLS | Missing, unknown or mismatched client credentials, a changed host pin, TLS 1.2 and HTTP/1.1 produced zero HTTP responses and zero business handler calls. A changed host returned `ErrHostKeyChanged`. Leaf renewal preserved the identity pin. |
| Live revocation | Three active transfers across two sockets, including two HTTP/2 streams on one socket, were canceled. No further response body bytes arrived. A third idle socket closed. Previously resolved channels, existing clients and fresh connections with old credentials all failed. A second device remained connected. |

## v1 interoperability decisions

The [authentication schema](../../shared/protocol/auth-pairing-signaling.schema.json), [envelope](../../shared/protocol/envelope.schema.json) and [protocol rules](../../shared/protocol/README.md) are unchanged. `TestV1WireFields` compares serialized field names with their checked-in definitions. The protocol checks reject unknown or duplicate names, invalid Unicode, malformed unpadded base64url and typed round-trip changes. Use [RFC 8785](https://www.rfc-editor.org/rfc/rfc8785.html) UTF-8 canonical JSON for signatures and digests. Preserve UTC timestamp strings ending in `Z`. Digest text is lowercase SHA-256 hex.

1. Pin the host Ed25519 DER SubjectPublicKeyInfo hash from the QR before sending the token. The invite has a 32-byte random token and a two-minute lifetime. The PC limits challenge attempts to 32 per minute. Unused invitations and pending exchanges are memory-only.
2. Use the dedicated pairing listener with TLS 1.3, the phone identity certificate and HTTP/2. POST the `invite` in a v1 control envelope to `/pair/challenge` with `Connect-Phone-Id` and `Connect-Phone-Nonce`. The server reads the phone SPKI from TLS. The reply carries the `challenge` and a `Connect-Host-Signature` header. Each nonce encodes a fresh 32-byte X25519 public value. Each identity key field encodes the complete DER SPKI.
3. Sign the bytes of `connect/v1/pairing/host` or `connect/v1/pairing/phone`, one zero byte, then the canonical challenge with Ed25519. POST the full `response` in a control envelope to `/pair/response`. Hash its canonical payload including both signatures. Interpret digest bytes 0–3 as unsigned big-endian, reduce modulo 1,000,000 and zero-pad to six digits. Only the PC's local callback can approve. The reply carries `sas_confirmation`.
4. Derive 32 bytes via HKDF-SHA256 using the ephemeral X25519 shared secret, the raw 32-byte response digest as salt and ASCII `connect/v1/per_device_pairing_key` as info. The PC seals private material before SQL binding. The [current-user DPAPI wrapper](https://learn.microsoft.com/en-us/windows/win32/api/dpapi/nf-dpapi-cryptprotectdata) binds purpose and identities through entropy. An extra HMAC over the opaque blob uses a random key inside DPAPI to cover [corruption that Windows may otherwise accept](https://learn.microsoft.com/en-us/windows/win32/api/dpapi/nf-dpapi-cryptunprotectdata).
5. Compute `bucket = floor(unixSeconds / epochSeconds)`. HMAC-SHA256 under the pair secret covers five ASCII strings joined by one zero byte between fields, without a trailing separator. The order is `connect/v1/channel`, host ID, phone ID, decimal epoch seconds, decimal bucket. Encode the full MAC as unpadded base64url. For key bytes 0 through 31, IDs `pc` and `phone`, interval `60` and bucket `30000000`, expect `BugrdCZ0doAVslGhf73BvqktHQB9BLcVy1w49oj38yE`. In ten seconds the resolver allows 12 matches per channel, 24 per device and 256 total attempts.
6. Sign the complete canonical `content` with the sender's Ed25519 key. Hash the entire canonical `signed_signal` when linking descriptions. Maximum message lifetime is two minutes, with up to ten seconds of future issuance skew. Reject at expiry and retain sender nonces for another ten seconds. Losing volatile session state requires a new exchange. Apply the [RFC 8827 §5.1.1 fingerprint coverage rule](https://www.rfc-editor.org/rfc/rfc8827.html#section-5.1.1). Call `VerifyHandshakeDTLSFingerprint` for each remote transport before data. The later direct-route check is a separate admission requirement.

## Integration boundary

`connectd -db <file> -device-id <stable-id>` initializes or reopens a protected identity and prints its public pin. The smoke test returned the same 64-character pin on two runs. T07 owns listener startup, UI and discovery. Use one shared `store.Store` for pairing, signaling and all business listeners. Keep the pairing listener separate from business handlers. The latter run only after [TLS verification](https://pkg.go.dev/crypto/tls#Config) and a fresh active-device check.

Route local revocation through the running daemon's `RevokeDevice`. The database update removes the sealed secret and retains a revoked ID and key tombstone. The same process synchronously cancels registered work and closes raw sockets. New enrollment requires a fresh ID and key. Future long-running work outside HTTP request contexts must register with `Store.Track` and release registration when finished. External operations already submitted need separate reconciliation.

## Reproduction and captured output

Go 1.27 supplies the standard library RFC 8785 canonicalizer. The module pins `modernc.org/sqlite v1.64.0` and `golang.org/x/sys v0.51.0`. On this machine the initial module fetch used the existing Windows proxy in the child process after a direct timeout. `go mod verify` printed `all modules verified`. The run used worktree-local Go caches. No global Go or proxy settings were changed. The Windows race detector was outside this zero-CGO run.

From the repository root, run the T02 command below from `cmd.exe`. In Windows PowerShell 5.1, put `--%` immediately after the outer `powershell` to pass the dollar signs through unchanged. Vet and build were silent. The command exited 0.

```bat
powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:Path='D:\Agent\Tools\go\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./internal/crypto/... ./internal/pairing/... ./internal/signaling/... ./internal/transport/mtls/...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./cmd/connectd"
```

```text
=== RUN   TestLeafRenewalKeepsIdentity
--- PASS: TestLeafRenewalKeepsIdentity (0.00s)
=== RUN   TestFreshPairingExchangeBindsVerifiedTranscript
--- PASS: TestFreshPairingExchangeBindsVerifiedTranscript (0.00s)
=== RUN   TestDPAPICurrentUserPurposeAndTamper
--- PASS: TestDPAPICurrentUserPurposeAndTamper (0.01s)
=== RUN   TestIdentityAndEphemeralCertificateSeparation
--- PASS: TestIdentityAndEphemeralCertificateSeparation (0.00s)
=== RUN   TestRFC8785AndStrictWire
--- PASS: TestRFC8785AndStrictWire (0.00s)
PASS
ok  	connect/daemon/internal/crypto	0.053s
=== RUN   TestOfflineLANPairingAndRawSQLiteScan
    pairing_test.go:163: loopback TLS 1.3 / HTTP/2, both SAS displays and 32-byte shared key matched
    pairing_test.go:199: SQLite and WAL scanned, public SPKIs present after checkpoint, zero plaintext private key, seed or pairing secret matches
--- PASS: TestOfflineLANPairingAndRawSQLiteScan (0.03s)
=== RUN   TestExpiredUnknownReusedAndConcurrentQR
--- PASS: TestExpiredUnknownReusedAndConcurrentQR (0.01s)
=== RUN   TestMutualProofDigestRoleAndExpiry
--- PASS: TestMutualProofDigestRoleAndExpiry (0.01s)
=== RUN   TestExplicitLocalConfirmationAndIndependentSecrets
--- PASS: TestExplicitLocalConfirmationAndIndependentSecrets (0.02s)
=== RUN   TestV1WireFields
--- PASS: TestV1WireFields (0.00s)
PASS
ok  	connect/daemon/internal/pairing	1.976s
=== RUN   TestChannelVectorSkewRotationAndRevocation
    channel_test.go:38: t-2 rejected, t-1/t/t+1 accepted without authorization, t+2 rejected
--- PASS: TestChannelVectorSkewRotationAndRevocation (0.03s)
=== RUN   TestDeviceAndChannelRateLimits
--- PASS: TestDeviceAndChannelRateLimits (0.03s)
=== RUN   TestOfferAnswerCandidateReplayAcrossRestart
    service_test.go:175: both SQLite stores reopened and all three replays rejected by persisted sender/nonce
--- PASS: TestOfferAnswerCandidateReplayAcrossRestart (0.04s)
=== RUN   TestSignedContentIdentityLifetimeAndWire
--- PASS: TestSignedContentIdentityLifetimeAndWire (0.03s)
=== RUN   TestExactSDPFingerprintSetEverySection
--- PASS: TestExactSDPFingerprintSetEverySection (0.03s)
=== RUN   TestBindingsCandidateOrderingAndHandshakeDTLS
--- PASS: TestBindingsCandidateOrderingAndHandshakeDTLS (0.04s)
=== RUN   TestConcurrentSignalReplay
--- PASS: TestConcurrentSignalReplay (0.03s)
PASS
ok  	connect/daemon/internal/signaling	0.275s
=== RUN   TestHandshakeRejectsUnknownMissingMismatchedAndChangedHostKey
    mtls_test.go:181: 0 HTTP responses and 0 handler calls for unknown, missing or wrong key, changed host pin, TLS 1.2 and HTTP/1.1
--- PASS: TestHandshakeRejectsUnknownMissingMismatchedAndChangedHostKey (0.04s)
=== RUN   TestImmediateRevocationStopsStreamsSocketsAndChannels
    mtls_test.go:281: 3 streams canceled on 2 connections, idle socket closed, 3 channels and old credentials rejected, second device still active
--- PASS: TestImmediateRevocationStopsStreamsSocketsAndChannels (0.04s)
PASS
ok  	connect/daemon/internal/transport/mtls	1.030s
```

From `daemon/` with the same Go PATH and `CGO_ENABLED=0`, `go test -count=1 ./...` exited 0.

```text
?   	connect/daemon/cmd/connectd	[no test files]
ok  	connect/daemon/internal/crypto	0.058s
ok  	connect/daemon/internal/pairing	0.152s
ok  	connect/daemon/internal/signaling	0.290s
ok  	connect/daemon/internal/store	0.119s
ok  	connect/daemon/internal/transport/mtls	0.147s
```

The additional store run, `go test -count=1 -v ./internal/store/...`, exited 0.

```text
=== RUN   TestBindingsAndStorageIntegrity
--- PASS: TestBindingsAndStorageIntegrity (0.02s)
=== RUN   TestAtomicReplayPruningAndRevocation
--- PASS: TestAtomicReplayPruningAndRevocation (0.02s)
=== RUN   TestRegistrationRacingRevocation
--- PASS: TestRegistrationRacingRevocation (0.02s)
PASS
ok  	connect/daemon/internal/store	0.106s
```

The repeat run, `go test -count=10 -shuffle=on -timeout=120s ./...`, also exited 0.

```text
?   	connect/daemon/cmd/connectd	[no test files]
ok  	connect/daemon/internal/crypto	0.110s
ok  	connect/daemon/internal/pairing	0.870s
ok  	connect/daemon/internal/signaling	2.320s
ok  	connect/daemon/internal/store	0.710s
ok  	connect/daemon/internal/transport/mtls	0.763s
```
