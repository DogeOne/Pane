# Self-hosting Pane signaling

Use `pane-signal` when a paired phone needs to find a PC whose public address changes. The service is a memory-only mailbox for short-lived encrypted messages. Pair the devices on the LAN first. Remote access and signaling are both off by default.

## Deploy one binary

From `daemon/`, use the project's Go toolchain. The relay imports only Go standard library packages and its own mailbox handler. It needs no database, account, configuration file or C runtime.

On Linux, build and install it as an unprivileged service.

```sh
CGO_ENABLED=0 go build -mod=readonly -o pane-signal ./cmd/pane-signal
sudo install -m 0755 pane-signal /usr/local/bin/pane-signal
```

Save the following as `/etc/systemd/system/pane-signal.service`.

```ini
[Unit]
Description=Pane encrypted signaling mailbox
After=network.target

[Service]
DynamicUser=yes
ExecStart=/usr/local/bin/pane-signal --listen 127.0.0.1:8080
Restart=on-failure
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now pane-signal
curl -fsS http://127.0.0.1:8080/healthz
```

On Windows, run these PowerShell commands. For unattended operation, use Task Scheduler with an **At startup** trigger, the absolute executable path, and the same arguments under a dedicated standard account.

```powershell
$env:CGO_ENABLED = '0'
go build -mod=readonly -o pane-signal.exe ./cmd/pane-signal
.\pane-signal.exe --listen 127.0.0.1:8080
```

From another terminal run `curl.exe -fsS http://127.0.0.1:8080/healthz`. Expect `{"ok":true}`. Keep the HTTP listener on loopback.

## Terminate HTTPS at the proxy

Point a DNS name you control at the relay host. Replace `signal.example.org` with that name. Use a publicly trusted certificate. Expose **TCP 443** at the relay and allow **TCP 80** if your ACME challenge or HTTP redirect requires it. Keep port 8080 private. Use a single backend instance because mailboxes live in process memory.

A minimal Caddyfile works with automatic HTTPS.

```caddyfile
signal.example.org {
    reverse_proxy 127.0.0.1:8080
}
```

For Nginx with an existing certificate, put the rate zone inside `http` and the server alongside your other virtual hosts.

```nginx
limit_req_zone $binary_remote_addr zone=pane:10m rate=20r/s;
server {
    listen 443 ssl;
    server_name signal.example.org;
    ssl_certificate /etc/letsencrypt/live/signal.example.org/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/signal.example.org/privkey.pem;
    access_log off;
    client_max_body_size 16k;
    location / {
        limit_req zone=pane burst=100 nodelay;
        limit_req_status 429;
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_read_timeout 35s;
        proxy_buffering off;
        proxy_cache off;
    }
}
```

Check `curl -fsS https://signal.example.org/healthz`. Allow long polls of 25 seconds plus network delay. Disable URI, request body and response logging at every proxy. The relay charges the TCP source IP and ignores forwarding headers. A local proxy shares that allowance across clients, so also limit by client IP at the edge.

## Connect a PC and phone

Open **Remote Access** on the PC. Paste the HTTPS origin, optionally specify up to four comma-separated STUN servers, save and enable remote access. The desktop shows NAT type and the last signaling result. The equivalent commands work with either `remote` or `wan`.

```powershell
panectl remote enable --signal-url https://signal.example.org --stun stun:one.example.org:3478,two.example.org:3478
panectl remote status
panectl remote set --endpoint home.example.org:44771
panectl remote set --clear-signal-url --stun=
panectl remote disable
```

Replace both example STUN names with real UDP STUN services you trust, or omit `--stun`. The relay itself provides no STUN service. Accepted relay URLs are HTTPS origins without credentials, paths, queries or fragments. Local testing also accepts `http://127.0.0.1:8080` and `http://[::1]:8080`. Each device's loopback points to itself. Redirects are rejected.

On a compatible paired phone, sync diagnostics over the LAN or enter the same HTTPS origin. With WAN enabled, `GET /v1/diagnostics` includes configured `remoteAccess.signalUrl` and `stunServers`. A successful post or poll sets `signalConnected`. This does not establish that a phone is online or that its direct path works. Disabling remote access hides the settings from diagnostics and disconnects remote sessions. Clearing just the URL stops signaling and WebRTC while preserving ordinary direct access.

- **PC and phone** need outbound HTTPS to the relay. STUN needs outbound UDP to the configured port, commonly 3478. ICE also needs direct UDP between the peers on negotiated ephemeral ports. Permit it only for the appropriate application and network profile.
- **Direct TCP** uses the PC's mTLS listener, normally 44771. Expose only that port if direct inbound TCP is desired. Never expose the LAN pairing or local administration listener. STUN discovers a UDP mapping. The announcement uses the observed IPv4 address with the TCP listener port as a hint. If your router translates TCP ports, configure the external address and port explicitly.
- **NAT diagnostics** report `ipv6_direct` for global IPv6, `cone` for consistent mappings across two distinct STUN destinations, `symmetric` for differing mapped ports, and `unknown` when there is insufficient evidence. Symmetric NAT or blocked UDP can prevent a direct connection. Use a reachable IPv6 address, a custom TCP endpoint or an explicitly permitted private overlay. Pane never configures TURN, UPnP or PCP.

## Data exposure and limits

The devices derive a rotating HMAC channel ID every 300 seconds from their pairing key. They sign each rendezvous message with Ed25519 over RFC 8785 canonical content, then seal the full message with AES-256-GCM and a fresh nonce. WebRTC offers, answers and candidates use the same encrypted mailbox. Peers check the paired identity, expiry and durable replay ledger. The actual DTLS certificate and selected direct ICE pair are checked before business traffic.

The relay sees opaque channel IDs, envelope versions, nonces and ciphertext. It has no pairing keys and cannot read identity keys, announced endpoints, SDP, candidates, files or media inside the protocol. Network operators can still see traffic metadata including source IPs, timing, sizes and repeated use of a channel. A malicious relay can drop, delay or replay messages. STUN operators see each probe's source address. Business traffic travels directly between the devices.

| Flag | Default | Effect |
|---|---|---|
| `--listen` | `127.0.0.1:8080` | HTTP bind address |
| `--max-channels` | 2048 | Evict expired or oldest mailboxes at capacity |
| `--max-per-channel` | 16 | Drop oldest messages first |
| `--ttl` | `60s` | Clamped to 10–120 seconds |
| `--max-body-bytes` | 16384 | Maximum encrypted POST size, hard ceiling 16384 |

The built-in buckets allow 20 requests/s per source IP with burst 100 and 8 requests/s per channel with burst 48. An exhausted bucket returns HTTP 429. A restart empties all mailboxes. The PC announces on startup, settings or local address changes, a verified query and roughly every 45 seconds. Keep clocks synchronized and use a TTL longer than the publication interval.

For an offline Android interoperability check, run `go test -count=1 -v -run '^TestBoxVector$' ./internal/signaling` on Windows from `daemon/`. The test prints a deterministic channel, Ed25519 SPKI, signed query and boxed JSON using bytes `00..1f` for the test seed and pairing key, `00..0b` for the GCM nonce and A1 bucket 6000000. Never reuse these values in production.
