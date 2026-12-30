# pane-signal · Cloudflare Workers

## 中文 · 两分钟部署

需要 Cloudflare 账号、Node.js 和仓库中的整个 `deploy/` 目录。运行时无第三方依赖。保留上一级的 `relay.mjs`，Wrangler 会将它打包进 Worker。

1. 从仓库根目录运行下列命令，在浏览器中登录并确认部署。首次使用时按提示设置 workers.dev 子域名。
2. 打开部署地址下的 `/healthz`，应看到 `{"ok":true}`。
3. 在 Pane 桌面端的「外网直连」中仅填写 HTTPS 源地址，例如 `https://pane-signal.example.workers.dev`。按需填入并核对 STUN 服务器，点击「保存」，再按需开启外网直连并「检测网络」。手机在同一局域网连接一次即可同步设置。

```sh
cd deploy/cloudflare-worker
npx wrangler@4 login
npx wrangler@4 deploy
```

[Workers 免费计划](https://developers.cloudflare.com/durable-objects/platform/pricing/)有请求量、运行时长和写入额度限制。请保留 `new_sqlite_classes` 迁移。每个通道使用独立的 Durable Object，另一个按来源 IP 分配的对象限制跨通道请求。持续长轮询会消耗运行时长，请关注额度。

中继仅在内存中保留每通道最近 16 条加密信令。默认 60 秒过期，`wrangler.toml` 中的 `TTL_SECONDS` 限制在 10–120 秒。仅清理闹钟使用持久化存储。实例回收会提前清空信箱并更换 `Pane-Relay-Boot`。服务商可见 IP、通道标识和时间等元数据。请勿启用请求正文日志或缓存。无需上传配对密钥，文件和音视频始终直传。外网直连关闭时，Pane 不访问这些服务。

## English · Two-minute deployment

Use a Cloudflare account, Node.js and the complete `deploy/` directory. Wrangler bundles the shared `../relay.mjs` file. The Worker has no runtime dependencies.

1. Run the commands above from the repository root. Sign in and confirm deployment. Choose a workers.dev subdomain if prompted.
2. Open `/healthz` on the deployed URL and check for `{"ok":true}`.
3. In **Remote Access** on the PC, enter only the HTTPS origin, for example `https://pane-signal.example.workers.dev`. Review any optional STUN addresses and select **Save**. Enable Remote Access when ready, select **Test network**, then connect the paired phone once over LAN to sync.

The [Workers Free plan](https://developers.cloudflare.com/durable-objects/platform/pricing/) has request, duration and storage write limits. Keep the `new_sqlite_classes` migration. Each channel has a Durable Object. A separate object per source IP limits requests across channels. Monitor usage, especially the duration of continuous long polls.

Only the latest 16 encrypted messages per channel stay in memory. Expiry defaults to 60 seconds. Set `TTL_SECONDS` in `wrangler.toml` within 10–120 seconds. Only the cleanup alarm uses persistent storage. Eviction can clear the mailbox early and rotates `Pane-Relay-Boot`. The provider sees IPs, opaque channel IDs and timing. Keep request-body logging and caching off. Never upload pairing keys. Files and media always travel directly. Pane contacts neither service while Remote Access is off.

## 本地验证 / Local verification

```sh
node test_worker.mjs
```

Node.js 18+ · 在内存中测试两个模板，无需账号或网络。 Both templates run in memory without an account or network connection.
