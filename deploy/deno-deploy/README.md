# pane-signal · Deno Deploy

[一键部署 / Deploy on Deno](https://console.deno.com/new?clone=https%3A%2F%2Fgithub.com%2FDogeOne%2FPane&path=deploy)

## 中文

[Deno 官方公告](https://docs.deno.com/deploy/)说明 Deno Deploy 将在 2027 年 4 月停止服务。请在此之前迁移至 [Cloudflare Workers](../cloudflare-worker/) 或自己的 Deno 运行环境。使用托管服务前请确认账号仍可创建应用并查看[免费额度](https://deno.com/deploy/pricing)。

1. 点击上方部署链接，登录并确认将仓库的 `deploy/` 目录复制到自己的 GitHub 账号。选择一个区域并确认部署。`deno.json` 指定动态应用入口 `deno-deploy/main.ts`。无需安装或构建命令。
2. 也可在 [Playground](https://docs.deno.com/deploy/reference/playgrounds/) 中保留相同目录结构，加入 `relay.mjs`、`deno.json` 和 `deno-deploy/main.ts`，点击 **Deploy**。
3. 打开应用的 `/healthz` 确认返回 `{"ok":true}`。在 Pane「外网直连」中填写应用的 HTTPS 源地址，去掉路径。核对可选 STUN 地址后点击「保存」，按需开启外网直连并「检测网络」。在局域网连接一次已配对的手机以同步。

每个实例独立使用内存信箱和 `Pane-Relay-Boot`，每个通道最多 16 条密文。默认 60 秒过期，环境变量 `TTL_SECONDS` 可设为 10–120 秒。重启或缩容可提前清空信箱。分配到不同实例的设备无法会合，启动标识仅帮助重置游标。需要跨实例可靠会合时，请使用上面的 Cloudflare 模板。

服务商可见来源 IP、通道标识、时间等元数据。不要记录请求正文、缓存响应或上传配对密钥。文件和音视频始终直传。关闭外网直连时，Pane 不访问信令和 STUN 服务。

## English

[Deno has announced](https://docs.deno.com/deploy/) that Deploy will shut down in April 2027. Migrate to [Cloudflare Workers](../cloudflare-worker/) or your own Deno runtime before then. Check that your account can create apps and review the [free allowance](https://deno.com/deploy/pricing).

1. Follow **Deploy on Deno** above, sign in and confirm cloning the repository’s `deploy/` directory to your GitHub account. Choose one region and deploy. The included `deno.json` selects the dynamic entry point `deno-deploy/main.ts`. Leave install and build commands empty.
2. Alternatively, add `relay.mjs`, `deno.json` and `deno-deploy/main.ts` to a [Playground](https://docs.deno.com/deploy/reference/playgrounds/) with the same paths. Select **Deploy**.
3. Verify that `/healthz` returns `{"ok":true}`. Enter the app’s HTTPS origin without a path under **Remote Access**. Review any optional STUN addresses, select **Save**, enable Remote Access when ready and select **Test network**. Connect the paired phone over LAN once to sync.

Each instance has an independent in-memory mailbox and `Pane-Relay-Boot`. Each channel holds up to 16 encrypted messages for 60 seconds by default. Set `TTL_SECONDS` to 10–120 seconds. Restarts or scale-down can clear messages earlier. Peers on separate instances cannot rendezvous. The boot ID only resets the cursor. Use the Cloudflare template above for consistent routing across instances.

The provider sees IPs, opaque channel IDs and timing. Avoid body logging and caching. Never upload pairing keys. Files and media always travel directly. Pane contacts neither signaling nor STUN services while Remote Access is off.

## 本地运行 / Local run

```sh
cd deploy/deno-deploy
deno run --allow-net --allow-env=TTL_SECONDS main.ts
```
