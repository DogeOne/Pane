# P0-02 · Pane Windows pairing, signaling and revocation

**Passed on Windows amd64, build 26200, on 2026-12-27.** The T02.5 run passed 44 top-level tests and 26 subtests. All five tested packages passed ten shuffled runs. The checks used Go 1.27.5, `CGO_ENABLED=0`, the current Windows user's real DPAPI and file-backed SQLite databases in isolated test directories.

The LAN test uses an in-process Go phone and PC over loopback TCP with TLS 1.3 and HTTP/2. It uses a numeric local address, no proxy, DNS, STUN or rendezvous service. The test run used `GOPROXY=off` with locally cached dependencies. The tests did not change the machine's network configuration. Physical Android QR scanning, two-device testing with the WAN unplugged, user interaction and actual WebRTC/ICE transport remain unverified. The DTLS test supplies real ephemeral certificate DER directly to the verifier.

## What the tests established

| Boundary | Observed result |
| --- | --- |
| Local key protection | The identity survived reopening. Altered, truncated and extended blobs and incorrect DPAPI purposes failed closed. Replacing one device's encrypted secret with another's failed. Corrupt host identity material prevented startup. |
| SQLite bytes | The pairing test read the live database, its WAL and the closed, checkpointed database. It searched for the Ed25519 private key, seed and 32-byte pair secret in raw bytes, lowercase hex, base64url and standard base64. Zero matches. Both public SPKIs were present in the checkpointed file as positive controls. |
| Offline QR and proofs | Expired, unknown, altered and reused invitations failed. Exactly one of 16 concurrent consumers succeeded. Wrong QR digest, changed keys, swapped signing roles, invalid proofs and expired challenges failed. Both displays matched. A peer-sent confirmation, another TLS identity's copy of a response, a wrong lane and an unknown version failed. |
| Local approval | The device was absent during the host approval callback. Refused, mismatched, expired or repeated confirmations failed. Both endpoints obtained the same secret after approval. Different peers and changed transcripts produced different keys. |
| A1 discovery | The resolver accepted only `t-1`, `t`, `t+1` and rejected `t-2`, `t+2`. Rollover removed the oldest bucket. Tests reached the per-channel and per-device limits and verified device isolation. Every match had `grantsAuthorization=false`. |
| Untrusted signaling | Altered signatures or content, unexpected sender, recipient or role, malformed JSON, expired, inverted, long or future lifetimes, and relay candidates failed. Mismatched session IDs, description hashes, nonces, candidate sender pins and candidates preceding the answer failed. |
| Fingerprints | The signed list covered every SDP fingerprint. Only the effective pins for active media could admit a DTLS certificate. Missing, extra, duplicate declarations, unsupported hashes, malformed SDP pins and mismatches failed. The verifier accepted the remote P-256 DER at both ends and rejected the wrong DER, wrong role, incomplete exchange, revoked peer and expired session. |
| Replay | Both endpoints closed and reopened SQLite. Each previously accepted offer, answer and candidate returned the durable replay error. Only one concurrent insertion won across two handles. The ledger retained entries through skew and pruned expired rows. |
| Business TLS | Missing, unknown or mismatched client credentials, a changed host pin, TLS 1.2 and HTTP/1.1 produced zero HTTP responses and zero business handler calls. A changed host returned `ErrHostKeyChanged`. Leaf renewal preserved the identity pin. |
| Live revocation | Three active transfers across two sockets, including two HTTP/2 streams on one socket, were canceled. No further response body bytes arrived. A third idle socket closed. Previously resolved channels, existing clients and fresh connections with old credentials all failed. A second device remained connected. |

## Round 1 security regressions

| Finding | Regression tests | Observed result |
| --- | --- | --- |
| Effective DTLS fingerprints | `TestDTLSMediaOverrideAndSignedCoverage`, `TestDTLSRequiresCommonEffectivePinsAcrossMedia` | A single data section overrode session pin A with B. Omitting either pin from the signed description failed. DER A failed and DER B passed. Inconsistent effective sets across active sections failed. |
| Authenticated peer records | `TestEveryPeerLookupAuthenticatesSealedBinding`, `TestSignalRejectsTamperedBinding`, `TestTamperedBindingBlocksNewHandshakesAndExistingStreams` | Replacing a key and its matching hash or damaging the seal blocked lookup by ID and SPKI, secret retrieval, tracking, nonce insertion, incoming and outgoing signaling, and DTLS admission. Fresh TLS connections received no HTTP/2 settings. Requests on existing connections also failed before business handlers ran. Renaming a device broke its binding. |
| Independent limits | `TestChannelFloodIsolationAndCacheInvalidation`, `TestUnknownInviteFloodDoesNotBlockValidQR` | Device B still resolved after 300 attempts on A and 512 malformed or unknown channel IDs in one window. The index contained six entries for two devices and three after revoking A. After 100 invalid tokens, two valid invitations each succeeded once. |
| Corrupt peer isolation | `TestCorruptChannelPeerIsolated` | A damaged seal produced a per-device diagnostic on rebuild. A healthy peer still resolved. Damaging that peer's seal after caching blocked its next lookup. A closed database returned a store error. |
| SDP structure | `TestMalformedSDPDoesNotConsumeNegotiation` | All 26 malformed offers, including a lone fingerprint and a trailing empty media line, failed without consuming the nonce. A malformed answer also failed. Corrected LF and CRLF descriptions with the same nonces succeeded. |
| ICE media selection | `TestCandidateMustNameNegotiatedMIDAndIndex`, `TestCandidateCannotTargetRejectedMedia`, `TestCandidateCannotInventMissingMID` | Both directions rejected unknown, mismatched and out-of-range targets. An unnamed section could not acquire a MID from a candidate. A rejected section could neither receive a candidate nor supply a DTLS pin. Correct candidates for the second active section passed. |

The session-level handshake API requires one common effective fingerprint set across active transports. A transport uses its media-level fingerprints when present and otherwise inherits the session default. All pins, including overridden and rejected-section pins, still count toward signed coverage. See [RFC 8122 §5](https://www.rfc-editor.org/rfc/rfc8122.html#section-5) and [RFC 9429 §5.2.1](https://www.rfc-editor.org/rfc/rfc9429.html#section-5.2.1).

The parser checks required fields, order, connection information, media descriptions and attribute placement using the [RFC 8866 grammar](https://www.rfc-editor.org/rfc/rfc8866.html#section-9). Answers must preserve media order, type, protocol and MID. Both descriptions must agree on an active section at the candidate's exact zero-based index. Codec support and ICE connectivity remain the responsibility of the WebRTC stack. See [RFC 9429 §5.8.3](https://www.rfc-editor.org/rfc/rfc9429.html#section-5.8.3).

## Round 2 security and interoperability regressions

| Boundary | Regression tests | Observed result |
| --- | --- | --- |
| Host trust anchor | `TestAnchorAndStoreRestrictedToCurrentUser`, `TestStoreDoesNotTakeOverSharedDirectory`, `TestMissingOrUnprotectedAnchorFailsClosed`, `TestSwappingHostAndPeerRowsCannotReplaceAnchor` | Both a new directory and an existing empty directory received a protected, single-user DACL. The host pin survived restart. A missing, corrupt, hard-linked or unprotected anchor, a loosened directory DACL and a replacement host plus peer in SQLite all prevented reopening. A nonempty shared directory was left alone. |
| Approval signature and seal | `TestApprovalBindsCiphertextAndRequiresDPAPI`, `TestEveryPeerLookupAuthenticatesSealedBinding`, `TestBindingsAndStorageIntegrity` | Independent reconstruction verified the signing domain and all five fields. Re-sealing the original secret invalidated the old signature. A valid host signature over a seal with the wrong purpose still failed. Revocation cleared both the secret and approval. |
| Machine scope and invalid approval | `TestMachineScopedPeerRequiresHostApproval`, `TestEveryPeerLookupAuthenticatesSealedBinding`, `TestSignalRejectsTamperedBinding`, `TestTamperedBindingBlocksNewHandshakesAndExistingStreams` | Windows decrypted the machine-scoped fixture with the correct purpose. Substituting that seal, deleting approval or supplying a peer signature blocked lookups, tracking, nonce insertion, signaling, DTLS admission, fresh TLS handshakes and new requests on existing HTTP/2 connections. The same peer and signed offer succeeded after genuine pairing. |
| Optional SDP syntax | `TestOptionalSDPFieldsBeforeNonce` | Both signing and verification rejected `b=AS:bad`, `r=bad`, malformed media bandwidth, time zones, contact fields, URI escapes and legacy keys. Both SQLite ledgers remained unchanged. Corrected offers and answers with `b=AS:1024` and `r=7d 1h 0 25h` reused the original nonces. |
| BUNDLE | `TestBundleNegotiation/bundle-only-offer`, `TestBundleNegotiation/bundle-tag-answer`, `TestBundleGroupIntegrityAndTagSelection`, `TestAnswerCannotInventOrMergeBundles` | A grouped zero-port offer with `a=bundle-only` negotiated active audio. An answer with only the tag fingerprint passed, including when the tag was the second media line. Rejecting the suggested tag selected the next eligible MID. Unknown or repeated MIDs, invented, split or merged groups, conflicting pins and missing independent transport pins failed before nonce insertion. |

The parser checks optional field values against [RFC 8866 §9](https://www.rfc-editor.org/rfc/rfc8866.html#section-9). A repeat line needs a positive interval, a duration and at least one offset. Legacy `k=` values never supply transport keys.

The first MID of each negotiated group identifies the transport. The answer selects the first retained, nonzero-port section in the offer's group order. A zero-port offer without both group membership and `a=bundle-only` stays rejected. A zero-port answer always rejects that section. Bundle-only offers and bundled answer members can use the tag's effective fingerprints, including a media override of the session default. Candidate messages still carry the sender's complete signed set. See [RFC 9143 §§6–7](https://www.rfc-editor.org/rfc/rfc9143.html#section-7.1.3) and the [fingerprint transport rule in RFC 8859](https://www.rfc-editor.org/rfc/rfc8859.html#section-5.36).

## v1 interoperability decisions

Register the [authentication schema](../../shared/protocol/auth-pairing-signaling.schema.json) and [envelope](../../shared/protocol/envelope.schema.json) under their `https://pane.invalid/protocol/v1/` identifiers as described in the [protocol rules](../../shared/protocol/README.md). `TestV1WireFields` compares serialized field names with their checked-in definitions. The protocol checks reject unknown or duplicate names, invalid Unicode, malformed unpadded base64url and typed round-trip changes. Use [RFC 8785](https://www.rfc-editor.org/rfc/rfc8785.html) UTF-8 canonical JSON for signatures and digests. Preserve UTC timestamp strings ending in `Z`. Digest text is lowercase SHA-256 hex.

1. Pin the host Ed25519 DER SubjectPublicKeyInfo hash from the QR before sending the token. The invite has a 32-byte random token and a two-minute lifetime. The PC limits unknown, malformed and spent token attempts to 32 per minute. Each valid token has one independent attempt. Unused invitations and pending exchanges are memory-only.
2. Use the dedicated pairing listener with TLS 1.3, the phone identity certificate and HTTP/2. POST the `invite` in a v1 control envelope to `/pair/challenge` with `Pane-Phone-Id` and `Pane-Phone-Nonce`. The server reads the phone SPKI from TLS. The reply carries the `challenge` and a `Pane-Host-Signature` header. Each nonce encodes a fresh 32-byte X25519 public value. Each identity key field encodes the complete DER SPKI.
3. Sign the bytes of `pane/v1/pairing/host` or `pane/v1/pairing/phone`, one zero byte, then the canonical challenge with Ed25519. POST the full `response` in a control envelope to `/pair/response`. Hash its canonical payload including both signatures. Interpret digest bytes 0–3 as unsigned big-endian, reduce modulo 1,000,000 and zero-pad to six digits. Only the PC's local callback can approve. The reply carries `sas_confirmation`.
4. Derive 32 bytes via HKDF-SHA256 using the ephemeral X25519 shared secret, the raw 32-byte response digest as salt and ASCII `pane/v1/per_device_pairing_key` as info. The PC seals private material before SQL binding. The [current-user DPAPI wrapper](https://learn.microsoft.com/en-us/windows/win32/api/dpapi/nf-dpapi-cryptprotectdata) hashes the concatenation of `pane/v1/dpapi`, one zero byte and the purpose string with SHA-256 and uses the digest as additional entropy. An extra HMAC over the opaque blob uses a random key inside DPAPI to cover [corruption that Windows may otherwise accept](https://learn.microsoft.com/en-us/windows/win32/api/dpapi/nf-dpapi-cryptunprotectdata).
5. Compute `bucket = floor(unixSeconds / epochSeconds)`. HMAC-SHA256 under the pair secret covers five ASCII strings joined by one zero byte between fields, without a trailing separator. The order is `pane/v1/channel`, host ID, phone ID, decimal epoch seconds, decimal bucket. Encode the full MAC as unpadded base64url. For key bytes 0 through 31, IDs `pc` and `phone`, interval `60` and bucket `30000000`, expect `tY-6V3evMwzDUb1gyHvnJ29AFXVGNJJcpSzekZNhCqI`. Each ten-second window allows 12 matches per channel, 24 per device and a separate 256 misses. The index holds at most three channels per enrolled peer and refreshes on the next lookup after pairing, revocation or a bucket change. Misses on a current index require no SQLite or DPAPI access.
6. Sign the complete canonical `content` with the sender's Ed25519 key. Hash the entire canonical `signed_signal` when linking descriptions. Maximum message lifetime is two minutes, with up to ten seconds of future issuance skew. Reject at expiry and retain sender nonces for another ten seconds. Losing volatile session state requires a new exchange. Apply the [RFC 8827 §5.1.1 fingerprint coverage rule](https://www.rfc-editor.org/rfc/rfc8827.html#section-5.1.1). Call `VerifyHandshakeDTLSFingerprint` for each remote transport before data. The later direct-route check is a separate admission requirement.

## Integration boundary

`paned -db <file> -device-id <stable-id>` initializes or reopens a protected identity and prints its public pin. In the smoke test, `paned` created `pane.db.identity` beside `pane.db` and returned the same 64-character pin on two runs. T07 owns listener startup, UI and discovery. Use one shared `store.Store` for pairing, signaling and all business listeners. Keep the pairing listener separate from business handlers. The latter run only after [TLS verification](https://pkg.go.dev/crypto/tls#Config) and a fresh active-device check.

Use a dedicated directory for the database. On first use, the daemon creates the directory or secures an empty directory owned by the current user. The directory and the adjacent `<file>.identity` anchor each have a [protected DACL](https://learn.microsoft.com/en-us/windows/win32/secauthz/security-descriptor-string-format) with one full-access entry for the current user's SID. New database files inherit that entry. The anchor contains the current-user DPAPI seal of the host's public SPKI. On reopen, both the SQLite public key and the public key derived from the sealed private seed must match that anchor.

**Keep the database and its anchor together.** An existing identity without an anchor cannot be adopted from SQLite. Pane cannot open development stores sealed before the rename because the DPAPI domain changed. For those stores or a database created before anchors were introduced, keep the old files intact, initialize a new private store in a separate directory and pair again. The trust model assumes the Windows account remains trusted. Replaying previously valid signed rows or rolling back a valid database is outside this check.

After local approval, `Pair` signs the ASCII bytes of `pane/v1/store/approval`, a zero byte and an RFC 8785 JSON object with `hostDeviceId`, `hostSPKIHash`, `peerDeviceId`, `peerSPKIHash` and `sealedPairingSecretHash`. Each hash is lowercase SHA-256 hex. The last hash covers the complete stored seal. This signature is local to the database. Windows can also [decrypt data protected for the whole machine](https://learn.microsoft.com/en-us/windows/win32/api/dpapi/nf-dpapi-cryptprotectdata), so a successful unseal alone cannot establish approval.

Each trusted lookup reads the ID, SPKI, hash, seal and approval in one SQLite snapshot. The store verifies the SPKI hash and host signature, then unseals with a purpose containing both IDs and both identity fingerprints. It clears the temporary secret after checking the binding or deriving channels.

Route local revocation through the running daemon's `RevokeDevice`. The database update clears the sealed secret and approval and retains a revoked ID and key tombstone. The same process synchronously cancels registered work and closes raw sockets. New enrollment requires a fresh ID and key. Future long-running work outside HTTP request contexts must register with `Store.Track` and release registration when finished. External operations already submitted need separate reconciliation.

## Reproduction and captured output

Go 1.27 supplies the standard library RFC 8785 canonicalizer. The `pane/daemon` module pins `modernc.org/sqlite v1.64.0` and `golang.org/x/sys v0.51.0`. A separate `go mod verify` printed `all modules verified`. The Windows race detector requires a separate CGO-enabled setup.

For this run the parent shell pointed `TEMP`, `TMP`, `TMPDIR` and `GOTMPDIR` at a dedicated scratch directory outside system temp, and `GOCACHE` at its `go-cache` subdirectory. All modules were already available locally, so `GOPROXY=off` applied throughout. The shell also set `GOTOOLCHAIN=local`. All settings were process-local. The build left no executable in the worktree.

From the repository root, run the following in `cmd.exe` with the same environment. In Windows PowerShell 5.1, insert `--%` after the outer `powershell` to preserve the inner variable references. The command exited 0. Vet and build were silent.

```bat
powershell -NoProfile -ExecutionPolicy Bypass -Command "powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-t01.ps1; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; $env:Path='D:\Agent\Tools\go\bin;'+$env:Path; $env:CGO_ENABLED='0'; Set-Location daemon; go vet ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=1 -v ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go test -count=10 -shuffle=on ./...; if ($LASTEXITCODE -ne 0){exit $LASTEXITCODE}; go build ./..."
```

```text
PASS scaffold
PASS 6 schemas, A1-A6 and RFC 8831
PASS contract regression tests (invalid schema clones rejected)
PASS probe and binary health (Go missing, FFmpeg broken, FFprobe broken)
PASS P0-01 audit
?   	pane/daemon/cmd/paned	[no test files]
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
ok  	pane/daemon/internal/crypto	0.054s
=== RUN   TestOfflineLANPairingAndRawSQLiteScan
    pairing_test.go:163: loopback TLS 1.3 / HTTP/2, both SAS displays and 32-byte shared key matched
    pairing_test.go:199: SQLite and WAL scanned, public SPKIs present after checkpoint, zero plaintext private key, seed or pairing secret matches
--- PASS: TestOfflineLANPairingAndRawSQLiteScan (0.04s)
=== RUN   TestExpiredUnknownReusedAndConcurrentQR
--- PASS: TestExpiredUnknownReusedAndConcurrentQR (0.02s)
=== RUN   TestUnknownInviteFloodDoesNotBlockValidQR
--- PASS: TestUnknownInviteFloodDoesNotBlockValidQR (0.02s)
=== RUN   TestMutualProofDigestRoleAndExpiry
--- PASS: TestMutualProofDigestRoleAndExpiry (0.02s)
=== RUN   TestExplicitLocalConfirmationAndIndependentSecrets
--- PASS: TestExplicitLocalConfirmationAndIndependentSecrets (0.02s)
=== RUN   TestV1WireFields
--- PASS: TestV1WireFields (0.00s)
PASS
ok  	pane/daemon/internal/pairing	0.948s
=== RUN   TestChannelVectorSkewRotationAndRevocation
    channel_test.go:39: t-2 rejected, t-1/t/t+1 accepted without authorization, t+2 rejected
--- PASS: TestChannelVectorSkewRotationAndRevocation (0.04s)
=== RUN   TestDeviceAndChannelRateLimits
--- PASS: TestDeviceAndChannelRateLimits (0.04s)
=== RUN   TestChannelFloodIsolationAndCacheInvalidation
--- PASS: TestChannelFloodIsolationAndCacheInvalidation (0.04s)
=== RUN   TestCorruptChannelPeerIsolated
--- PASS: TestCorruptChannelPeerIsolated (0.04s)
=== RUN   TestDTLSMediaOverrideAndSignedCoverage
--- PASS: TestDTLSMediaOverrideAndSignedCoverage (0.04s)
=== RUN   TestDTLSRequiresCommonEffectivePinsAcrossMedia
--- PASS: TestDTLSRequiresCommonEffectivePinsAcrossMedia (0.04s)
=== RUN   TestMalformedSDPDoesNotConsumeNegotiation
--- PASS: TestMalformedSDPDoesNotConsumeNegotiation (0.05s)
=== RUN   TestOptionalSDPFieldsBeforeNonce
    sdp_test.go:143: b=AS:bad and r=bad left both ledgers unchanged, b=AS:1024 passed with the same offer and answer nonces
--- PASS: TestOptionalSDPFieldsBeforeNonce (0.06s)
=== RUN   TestBundleNegotiation
=== RUN   TestBundleNegotiation/bundle-only-offer
=== RUN   TestBundleNegotiation/bundle-tag-answer
=== RUN   TestBundleNegotiation/zero-port-answer
=== RUN   TestBundleNegotiation/zero-port-without-flag
=== RUN   TestBundleNegotiation/flag-outside-group
--- PASS: TestBundleNegotiation (0.18s)
    --- PASS: TestBundleNegotiation/bundle-only-offer (0.04s)
    --- PASS: TestBundleNegotiation/bundle-tag-answer (0.04s)
    --- PASS: TestBundleNegotiation/zero-port-answer (0.03s)
    --- PASS: TestBundleNegotiation/zero-port-without-flag (0.03s)
    --- PASS: TestBundleNegotiation/flag-outside-group (0.04s)
=== RUN   TestBundleGroupIntegrityAndTagSelection
--- PASS: TestBundleGroupIntegrityAndTagSelection (0.04s)
=== RUN   TestAnswerCannotInventOrMergeBundles
--- PASS: TestAnswerCannotInventOrMergeBundles (0.07s)
=== RUN   TestCandidateMustNameNegotiatedMIDAndIndex
--- PASS: TestCandidateMustNameNegotiatedMIDAndIndex (0.05s)
=== RUN   TestCandidateCannotTargetRejectedMedia
--- PASS: TestCandidateCannotTargetRejectedMedia (0.04s)
=== RUN   TestCandidateCannotInventMissingMID
--- PASS: TestCandidateCannotInventMissingMID (0.04s)
=== RUN   TestOfferAnswerCandidateReplayAcrossRestart
    service_test.go:183: both SQLite stores reopened and all three replays rejected by persisted sender/nonce
--- PASS: TestOfferAnswerCandidateReplayAcrossRestart (0.05s)
=== RUN   TestSignedContentIdentityLifetimeAndWire
--- PASS: TestSignedContentIdentityLifetimeAndWire (0.03s)
=== RUN   TestExactSDPFingerprintSetEverySection
--- PASS: TestExactSDPFingerprintSetEverySection (0.04s)
=== RUN   TestBindingsCandidateOrderingAndHandshakeDTLS
--- PASS: TestBindingsCandidateOrderingAndHandshakeDTLS (0.05s)
=== RUN   TestConcurrentSignalReplay
--- PASS: TestConcurrentSignalReplay (0.03s)
=== RUN   TestSignalRejectsTamperedBinding
=== RUN   TestSignalRejectsTamperedBinding/replace_SPKI_and_hash
=== RUN   TestSignalRejectsTamperedBinding/corrupt_seal
=== RUN   TestSignalRejectsTamperedBinding/machine_scope
=== RUN   TestSignalRejectsTamperedBinding/missing_approval
=== RUN   TestSignalRejectsTamperedBinding/invalid_approval
--- PASS: TestSignalRejectsTamperedBinding (0.20s)
    --- PASS: TestSignalRejectsTamperedBinding/replace_SPKI_and_hash (0.05s)
    --- PASS: TestSignalRejectsTamperedBinding/corrupt_seal (0.04s)
    --- PASS: TestSignalRejectsTamperedBinding/machine_scope (0.04s)
    --- PASS: TestSignalRejectsTamperedBinding/missing_approval (0.04s)
    --- PASS: TestSignalRejectsTamperedBinding/invalid_approval (0.04s)
PASS
ok  	pane/daemon/internal/signaling	2.001s
=== RUN   TestAnchorAndStoreRestrictedToCurrentUser
--- PASS: TestAnchorAndStoreRestrictedToCurrentUser (0.05s)
=== RUN   TestStoreDoesNotTakeOverSharedDirectory
--- PASS: TestStoreDoesNotTakeOverSharedDirectory (0.00s)
=== RUN   TestMissingOrUnprotectedAnchorFailsClosed
=== RUN   TestMissingOrUnprotectedAnchorFailsClosed/missing
=== RUN   TestMissingOrUnprotectedAnchorFailsClosed/corrupt
=== RUN   TestMissingOrUnprotectedAnchorFailsClosed/unprotected_file
=== RUN   TestMissingOrUnprotectedAnchorFailsClosed/unprotected_directory
=== RUN   TestMissingOrUnprotectedAnchorFailsClosed/hard_link
--- PASS: TestMissingOrUnprotectedAnchorFailsClosed (0.11s)
    --- PASS: TestMissingOrUnprotectedAnchorFailsClosed/missing (0.02s)
    --- PASS: TestMissingOrUnprotectedAnchorFailsClosed/corrupt (0.02s)
    --- PASS: TestMissingOrUnprotectedAnchorFailsClosed/unprotected_file (0.02s)
    --- PASS: TestMissingOrUnprotectedAnchorFailsClosed/unprotected_directory (0.02s)
    --- PASS: TestMissingOrUnprotectedAnchorFailsClosed/hard_link (0.02s)
=== RUN   TestSwappingHostAndPeerRowsCannotReplaceAnchor
--- PASS: TestSwappingHostAndPeerRowsCannotReplaceAnchor (0.02s)
=== RUN   TestApprovalBindsCiphertextAndRequiresDPAPI
--- PASS: TestApprovalBindsCiphertextAndRequiresDPAPI (0.02s)
=== RUN   TestBindingsAndStorageIntegrity
--- PASS: TestBindingsAndStorageIntegrity (0.02s)
=== RUN   TestEveryPeerLookupAuthenticatesSealedBinding
=== RUN   TestEveryPeerLookupAuthenticatesSealedBinding/replace_SPKI_and_hash
=== RUN   TestEveryPeerLookupAuthenticatesSealedBinding/corrupt_seal
=== RUN   TestEveryPeerLookupAuthenticatesSealedBinding/rename_device
=== RUN   TestEveryPeerLookupAuthenticatesSealedBinding/machine_scope
=== RUN   TestEveryPeerLookupAuthenticatesSealedBinding/missing_approval
=== RUN   TestEveryPeerLookupAuthenticatesSealedBinding/invalid_approval
--- PASS: TestEveryPeerLookupAuthenticatesSealedBinding (0.11s)
    --- PASS: TestEveryPeerLookupAuthenticatesSealedBinding/replace_SPKI_and_hash (0.02s)
    --- PASS: TestEveryPeerLookupAuthenticatesSealedBinding/corrupt_seal (0.02s)
    --- PASS: TestEveryPeerLookupAuthenticatesSealedBinding/rename_device (0.02s)
    --- PASS: TestEveryPeerLookupAuthenticatesSealedBinding/machine_scope (0.02s)
    --- PASS: TestEveryPeerLookupAuthenticatesSealedBinding/missing_approval (0.02s)
    --- PASS: TestEveryPeerLookupAuthenticatesSealedBinding/invalid_approval (0.02s)
=== RUN   TestAtomicReplayPruningAndRevocation
--- PASS: TestAtomicReplayPruningAndRevocation (0.03s)
=== RUN   TestRegistrationRacingRevocation
--- PASS: TestRegistrationRacingRevocation (0.02s)
PASS
ok  	pane/daemon/internal/store	1.160s
?   	pane/daemon/internal/store/storetest	[no test files]
=== RUN   TestMachineScopedPeerRequiresHostApproval
    approval_windows_test.go:65: machine-scoped envelope decrypted, unapproved peer denied by store, signaling and mTLS
--- PASS: TestMachineScopedPeerRequiresHostApproval (0.04s)
=== RUN   TestHandshakeRejectsUnknownMissingMismatchedAndChangedHostKey
    mtls_test.go:183: 0 HTTP responses and 0 handler calls for unknown, missing or wrong key, changed host pin, TLS 1.2 and HTTP/1.1
--- PASS: TestHandshakeRejectsUnknownMissingMismatchedAndChangedHostKey (0.04s)
=== RUN   TestTamperedBindingBlocksNewHandshakesAndExistingStreams
=== RUN   TestTamperedBindingBlocksNewHandshakesAndExistingStreams/replace_SPKI_and_hash
=== RUN   TestTamperedBindingBlocksNewHandshakesAndExistingStreams/corrupt_seal
=== RUN   TestTamperedBindingBlocksNewHandshakesAndExistingStreams/machine_scope
=== RUN   TestTamperedBindingBlocksNewHandshakesAndExistingStreams/missing_approval
=== RUN   TestTamperedBindingBlocksNewHandshakesAndExistingStreams/invalid_approval
--- PASS: TestTamperedBindingBlocksNewHandshakesAndExistingStreams (0.14s)
    --- PASS: TestTamperedBindingBlocksNewHandshakesAndExistingStreams/replace_SPKI_and_hash (0.03s)
    --- PASS: TestTamperedBindingBlocksNewHandshakesAndExistingStreams/corrupt_seal (0.03s)
    --- PASS: TestTamperedBindingBlocksNewHandshakesAndExistingStreams/machine_scope (0.03s)
    --- PASS: TestTamperedBindingBlocksNewHandshakesAndExistingStreams/missing_approval (0.03s)
    --- PASS: TestTamperedBindingBlocksNewHandshakesAndExistingStreams/invalid_approval (0.03s)
=== RUN   TestImmediateRevocationStopsStreamsSocketsAndChannels
    mtls_test.go:341: 3 streams canceled on 2 connections, idle socket closed, 3 channels and old credentials rejected, second device still active
--- PASS: TestImmediateRevocationStopsStreamsSocketsAndChannels (0.04s)
PASS
ok  	pane/daemon/internal/transport/mtls	1.073s
?   	pane/daemon/cmd/paned	[no test files]
ok  	pane/daemon/internal/crypto	0.115s
ok  	pane/daemon/internal/pairing	1.129s
ok  	pane/daemon/internal/signaling	12.063s
ok  	pane/daemon/internal/store	4.078s
?   	pane/daemon/internal/store/storetest	[no test files]
ok  	pane/daemon/internal/transport/mtls	2.623s
```
