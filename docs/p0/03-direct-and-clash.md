# P0-03 · Direct-path verification and Clash

**Windows paused transmission on this host.** On 2026-12-27 the Windows amd64 probe reported `proxy_risk`. No application traffic was sent. The test used a documentation-only destination for a local route lookup, with no real phone or authenticated WAN pair. It made no network configuration changes.

```json
{"state":"unverified_paused","reason":"proxy_risk","stage":"path","nextStep":"check_proxy_and_redirects"}
```

Reproduce from `daemon` with Go 1.27.5, `CGO_ENABLED=0` and the isolated T04 scratch environment.

```powershell
go test -count=1 -v ./internal/netguard/...
```

## Evidence and limits

The probe matches the socket's local address to the adapter selected by [GetBestInterfaceEx](https://learn.microsoft.com/en-us/windows/win32/api/netioapi/nf-netioapi-getbestinterfaceex). It checks adapter type, hardware and operational flags, names and descriptions for tunnel indicators, including Wintun, TUN, VPN and Clash. LAN also requires a matching local subnet and an eligible LAN permission. The probe checks HTTP, HTTPS and all-proxy environment variables, `NO_PROXY` and Windows user and machine Internet Settings including `ProxyEnable`, `AutoConfigURL` and `AutoDetect`. An exclusion string cannot certify a flow.

The read-only [WFP enumeration](https://learn.microsoft.com/en-us/windows/win32/api/fwpmu/nf-fwpmu-fwpmfilterenum0) checks both address families' ALE connect and bind redirection layers. An inaccessible snapshot leaves redirect evidence incomplete. A visible redirection filter blocks the path conservatively. Even an empty snapshot requires independent, trusted per-flow evidence through `WindowsProbe.Unredirected`. P0 has no positive real-device flow attestation. The aggregate risk result cannot identify a specific proxy product or prove that traffic passed through one.

Both peers must establish all four evidence flags. The authenticated transport supplies current peer identity, route endpoints, configuration and the actual selected ICE pair. The guard publishes a cancelable permit only after verification. Applications must bind I/O to the permit, subscribe through `WatchWindows` before validation, and call `Changed` on VPN policy and selected-pair events. Interface, route and address notifications invalidate the permit. A change during verification invalidates the pending result. The next attempt must authenticate the peer and recheck the path. A diagnostic snapshot grants no permission.

## Automated decisions

The following controlled inputs passed. Positive cases used injected evidence. Each emitted connection was also checked against the shared envelope schema.

| Input | Observed decision |
| --- | --- |
| App exclusion, both endpoints proven, verified local subnet and LAN permission | `lan`, allowed |
| TUN direct rule alone, an ordinary adapter alone, or missing interface, route, proxy or redirect proof | `unverified_paused`, `insufficient_evidence` |
| Explicit proxy or WFP risk, UPnP, PCP or port mapping | `unverified_paused`, `proxy_risk` |
| TURN configured, local relay or remote relay | `unverified_paused`, `relay` |
| Verified IPv6 or IPv4 pair with allowed host, server-reflexive or peer-reflexive candidates | `ipv6_direct` or `ipv4_direct`, allowed |
| Missing or stale pair, unverified configuration, wrong address family, private address without local subnet evidence | `unverified_paused`, `insufficient_evidence` |
| LAN privilege revoked | `unverified_paused`, `permission` |
| Network or pair change during a send or during verification | Permit canceled, `network_changed`, stale verification discarded |
| Missing or failed identity callback on resume | Remained paused until fresh identity and path proof |
| Disconnected | `offline`, `unreachable` |

The [RFC 8421](https://www.rfc-editor.org/rfc/rfc8421.html) ordering test retained the ranking inside each family and alternated IPv6 and IPv4 starting with IPv6. The negative diagnostics test injected full IPv4 and IPv6 addresses, a private path and filename, chat text, keys, tokens, SDP and signaling text. None appeared in the serialized connection, diagnostic snapshot or log line.

## 待真机/人工环境验证

Physical trials for the following combinations are outstanding. No success rate or reconnection time is available yet.

- Test LAN Wi-Fi with WAN disconnected and remote Wi-Fi with Clash off, on, app-excluded and TUN-direct. Verify actual split-routing evidence on **both** devices.
- Repeat over cellular and IPv6 WAN, IPv4 WAN and dual stack, including STUN reachability, restricted UDP and carrier NAT. Record attempts, successes, setup and recovery times and sanitized reasons.
- Toggle Clash, switch Wi-Fi to cellular, and force pair changes mid-transfer. Confirm the old permit stops immediately, that identity and route checks finish before any new send, and that no relay or automatic port mapping occurs.
