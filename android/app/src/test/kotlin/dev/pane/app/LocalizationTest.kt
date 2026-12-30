package dev.pane.app

import android.content.Context
import android.content.res.Configuration
import dev.pane.app.api.Quality
import dev.pane.app.auth.OperationType
import dev.pane.app.auth.promptTitle
import dev.pane.app.lan.LanPermission
import dev.pane.app.netguard.DirectPathState
import dev.pane.app.ui.*
import org.junit.Assert.*
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.RuntimeEnvironment
import org.robolectric.annotation.Config
import org.robolectric.annotation.ConscryptMode
import java.util.Locale

@RunWith(RobolectricTestRunner::class)
@Config(sdk = [35])
@ConscryptMode(ConscryptMode.Mode.OFF)
class LocalizationTest {
    private fun localized(locale: Locale): Context = RuntimeEnvironment.getApplication()
        .createConfigurationContext(Configuration().apply { setLocale(locale) })

    private val chinese = Regex("[一-鿿]")
    private val invariant = setOf(
        R.string.app_name, R.string.business_example, R.string.pairing_example, R.string.home_p2p,
        R.string.quality_full_hd, R.string.quality_hd, R.string.quality_sd, R.string.remote_preset
    )

    private fun checkText(context: Context, id: Int, expectChinese: Boolean) {
        val text = when (id) {
            R.string.frame_choice, R.string.quality_choice, R.string.speed_choice, R.string.audio_choice,
            R.string.subtitle_choice, R.string.subtitle_burn -> context.getString(id, "2×")
            R.string.request_failed -> UiMessage(id, 503).resolve(context)
            R.string.last_sync -> context.getString(id, context.getString(R.string.never_synced))
            R.string.nearby_pc -> context.getString(id, 1, "abcd12")
            R.string.brightness, R.string.sleep_minutes, R.string.minutes_left -> context.getString(id, 75)
            R.string.volume -> context.getString(id, 3, 10)
            R.string.trash_details -> context.getString(id, "10 MB", "12/28")
            R.string.hashing, R.string.committing, R.string.verifying -> context.getString(id, "2 MB")
            R.string.transfer_progress -> context.getString(id, 20, "2 MB", "10 MB")
            R.string.batch_progress -> context.getString(id, 2, 3, "test.txt")
            R.string.transfer_results, R.string.transfer_notification -> context.getString(id, 1, 2, 3)
            R.string.endpoint_failed -> context.getString(id, "192.168.1.4:51113")
            R.string.remote_ready, R.string.paths_attempted -> context.getString(id, "IPv6")
            R.string.batch_result -> UiMessage(id, batch = BatchResult(1, 2, 0)).resolve(context)
            R.string.selected_count, R.string.upload_review, R.string.remote_monitor,
            R.string.diagnostics_stun -> context.getString(id, 1)
            R.string.remote_preset -> context.getString(id, 720, 30)
            R.string.nat_signal_status -> context.getString(id, "IPv6", "OK")
            R.string.update_available, R.string.update_version -> context.getString(id, "v1.2.0")
            R.string.endpoint_rtt -> context.getString(id, 25L)
            else -> UiMessage(id).resolve(context)
        }
        val name = context.resources.getResourceEntryName(id)
        assertTrue(name, text.isNotBlank())
        assertEquals("$name = $text", expectChinese && id !in invariant, chinese.containsMatchIn(text))
    }

    private fun checkCatalog(locale: Locale, expectChinese: Boolean) {
        val context = localized(locale)
        val mapped = Screen.entries.map { it.title } + Connection.entries.map { it.labelRes } +
            LanPermission.entries.map { it.guidanceRes } + DirectPathState.entries.map { it.diagnosticRes } +
            Quality.entries.map { it.labelRes } + OperationType.entries.map { it.promptTitle }
        mapped.forEach { checkText(context, it, expectChinese) }

        // The app R class contains only our resources. Cover new banners, prompts and buttons automatically.
        R.string::class.java.fields.filter { it.type == Int::class.javaPrimitiveType }.forEach {
            checkText(context, it.getInt(null), expectChinese)
        }
    }

    @Test fun simplifiedChineseCoversEveryScreenAndMessage() {
        checkCatalog(Locale.SIMPLIFIED_CHINESE, true)
        with(localized(Locale.SIMPLIFIED_CHINESE)) {
            assertEquals("解锁 Pane", getString(R.string.unlock))
            assertEquals("局域网已验证", getString(Connection.VERIFIED.labelRes))
            assertTrue(getString(LanPermission.PROMPT_REQUIRED.guidanceRes).contains("局域网"))
            assertTrue(getString(R.string.compare_code).contains("完全一致"))
            assertEquals("共享目录", getString(Screen.SHARES.title))
            assertEquals("可浏览和播放", getString(R.string.browse_play))
            assertEquals("播放", getString(R.string.play))
            assertEquals("亮度 75%", getString(R.string.brightness, 75))
            assertEquals("原画", getString(Quality.ORIGINAL.labelRes))
        }
    }

    @Test fun englishCoversEveryScreenAndMessage() {
        checkCatalog(Locale.US, false)
        with(localized(Locale.US)) {
            assertEquals("Unlock Pane", getString(R.string.unlock))
            assertEquals("LAN verified", getString(Connection.VERIFIED.labelRes))
            assertTrue(getString(LanPermission.PROMPT_REQUIRED.guidanceRes).contains("local network"))
            assertTrue(getString(R.string.compare_code).contains("all six digits"))
            assertEquals("Shares", getString(Screen.SHARES.title))
            assertEquals("Browse and play", getString(R.string.browse_play))
            assertEquals("Play", getString(R.string.play))
            assertEquals("Volume 3 / 10", getString(R.string.volume, 3, 10))
            assertEquals("Original", getString(Quality.ORIGINAL.labelRes))
        }
    }

    @Test fun simplifiedChineseFallbacksCoverTheCatalog() {
        for (tag in listOf("zh", "zh-Hans-CN", "zh-SG")) {
            checkCatalog(Locale.forLanguageTag(tag), true)
        }
    }

    @Test fun allTranslatedStringNamesAndFormatArgumentsMatchWithoutResourceFallback() {
        fun catalog(directory: String): Map<String, List<String>> {
            val xml = java.io.File("src/main/res/$directory/strings.xml")
            val strings = javax.xml.parsers.DocumentBuilderFactory.newInstance()
                .newDocumentBuilder().parse(xml).getElementsByTagName("string")
            val arguments = Regex("""%(?:[0-9]+[$])?[dsf]""")
            return (0 until strings.length).map { strings.item(it) as org.w3c.dom.Element }
                .filterNot { it.getAttribute("translatable") == "false" }.associate {
                    it.getAttribute("name") to arguments.findAll(it.textContent).map { match -> match.value }.sorted().toList()
                }
        }
        val english = catalog("values")
        assertEquals(listOf("%1\$d", "%2\$d"), english["remote_preset"])
        assertEquals(listOf("%1\$d"), english["remote_monitor"])
        for (language in listOf("values-zh", "values-zh-rCN")) assertEquals(language, english, catalog(language))
        val zh = localized(Locale.SIMPLIFIED_CHINESE)
        assertEquals("切换外网连接", zh.getString(R.string.remote_switch))
        assertEquals("IPv6 外网直连", zh.getString(DirectPathState.VERIFIED_WAN_IPV6.diagnosticRes))
        assertEquals("Overlay Direct", localized(Locale.US).getString(DirectPathState.VERIFIED_OVERLAY.diagnosticRes))
    }

    @Test fun lanRecoveryAndAddressEditingUseTheActiveLanguage() {
        val en = localized(Locale.US)
        assertEquals("Edit LAN address", en.getString(R.string.edit_lan_address))
        assertEquals("Save & Connect", en.getString(R.string.save_and_connect))
        for (tag in listOf("zh", "zh-CN")) {
            val zh = localized(Locale.forLanguageTag(tag))
            assertEquals("修改局域网地址", zh.getString(R.string.edit_lan_address))
            assertEquals("保存并连接", zh.getString(R.string.save_and_connect))
            assertEquals("仅保存", zh.getString(R.string.save_only))
            assertTrue(zh.getString(R.string.lan_address_hint).contains("192.168.8.103:44771"))
            assertTrue(zh.getString(R.string.locating_computer).contains("局域网"))
        }
    }

    @Test fun browserViewerAndPlayerUseTranslatedLabelsAndArguments() {
        val zh = localized(Locale.SIMPLIFIED_CHINESE)
        val en = localized(Locale.US)
        assertEquals("修改日期", zh.getString(R.string.sort_modified))
        assertEquals("24 items", en.resources.getQuantityString(R.plurals.item_count, 24, 24))
        assertEquals("已加载 24 项", zh.resources.getQuantityString(R.plurals.loaded_items, 24, 24))
        assertEquals("1 item", en.resources.getQuantityString(R.plurals.item_count, 1, 1))
        assertEquals("Grid view", en.getString(R.string.grid_view))
        assertEquals("下一张图片", zh.getString(R.string.image_next))
        assertEquals("Seek in video", en.getString(R.string.scrub))
        assertEquals("2× 快进中", zh.getString(R.string.speed_boost))
        assertEquals("Playback speed, 1.5×", en.getString(R.string.speed_choice, "1.5×"))
        assertEquals("解除锁定", zh.getString(R.string.unlock_controls))
    }

    @Test fun retainedMessagesFollowTheLocaleAndWireQualityDoesNot() {
        val error = UiMessage(R.string.request_failed, 503)
        val en = localized(Locale.US)
        val zh = localized(Locale.SIMPLIFIED_CHINESE)
        assertEquals("The PC couldn’t complete this request (HTTP 503).", error.resolve(en))
        assertEquals("电脑无法完成此请求（HTTP 503）。", error.resolve(zh))
        assertEquals(listOf("original", "auto", "1080p", "720p", "480p"), Quality.entries.map { it.label })
        assertEquals(listOf("原画", "自动", "1080p", "720p", "480p"), Quality.entries.map { zh.getString(it.labelRes) })
        assertEquals("Auto", en.getString(Quality.AUTO.labelRes))
    }

    @Test fun fileActionsAndTransfersAreLocalized() {
        val en = localized(Locale.US)
        for (tag in listOf("zh", "zh-CN", "zh-Hans-CN")) {
            val zh = localized(Locale.forLanguageTag(tag))
            assertEquals(listOf("共享目录", "收藏", "回收站"), HostTab.entries.map { zh.getString(it.label) })
            assertEquals("下载到手机", zh.getString(R.string.download_file))
            assertEquals("确认移入回收站", zh.getString(OperationType.DELETE_FILE.promptTitle))
            assertTrue(zh.getString(R.string.trash_notice).contains("Pane Desktop"))
            assertEquals("20% · 已传输 2 MB，共 10 MB", zh.getString(R.string.transfer_progress, 20, "2 MB", "10 MB"))
        }
        assertEquals("20% · 2 MB of 10 MB", en.getString(R.string.transfer_progress, 20, "2 MB", "10 MB"))
        assertEquals("Move to Trash", en.getString(R.string.move_trash))
        assertTrue(en.getString(R.string.trash_notice).contains("Pane Desktop"))
    }

    @Test fun directOpenTransfersAndReconnectUseLocalizedActionsAndEndpoint() {
        val en = localized(Locale.US)
        assertEquals("Auto-connect to last computer", en.getString(R.string.auto_connect))
        assertEquals("App lock", en.getString(R.string.app_lock))
        assertEquals("Block screenshots", en.getString(R.string.block_screenshots))
        assertEquals("Copy path", en.getString(R.string.copy_path))
        assertEquals("Retry failed", en.getString(R.string.transfer_retry))
        assertTrue(en.getString(R.string.transfer_notification, 1, 3, 70).contains("70%"))
        for (tag in listOf("zh", "zh-CN", "zh-Hans-CN")) {
            val zh = localized(Locale.forLanguageTag(tag))
            assertEquals("自动连接上次电脑", zh.getString(R.string.auto_connect))
            assertEquals("应用锁", zh.getString(R.string.app_lock))
            assertEquals("防截屏保护", zh.getString(R.string.block_screenshots))
            assertEquals("复制路径", zh.getString(R.string.copy_path))
            assertEquals("重试失败项", zh.getString(R.string.transfer_retry))
            assertEquals("用其他应用临时打开", zh.getString(R.string.open_temporary))
            assertTrue(zh.getString(R.string.stream_install).contains("不占用下载目录"))
            assertTrue(zh.getString(R.string.endpoint_failed, "192.168.1.4:51113").contains("192.168.1.4:51113"))
        }
    }

    @Test fun folderActionsAndTimelineModesAreLocalized() {
        val en = localized(Locale.US)
        val zh = localized(Locale.CHINESE)
        val cn = localized(Locale.SIMPLIFIED_CHINESE)
        listOf(R.string.open_folder, R.string.search_in_folder, R.string.copy_name, R.string.copy_path,
            R.string.item_details, R.string.full_path, R.string.share_permissions, R.string.invalid_folder_move,
            R.string.centered_timeline, R.string.full_bar).forEach { id ->
            checkText(en, id, false)
            checkText(zh, id, true)
            assertEquals(zh.getString(id), cn.getString(id))
        }
    }

    @Test fun reconnectAndRemoteDesktopUseTheActiveLocaleAndHostTabsExcludeAgents() {
        assertEquals(listOf(HostTab.SHARES, HostTab.FAVORITES, HostTab.TRASH), HostTab.entries)
        val en = localized(Locale.US)
        assertEquals("Reconnect", en.getString(R.string.reconnect))
        assertEquals("Reconnecting…", en.getString(R.string.reconnecting))
        assertEquals("Retry", en.getString(R.string.retry))
        assertEquals("Refresh", en.getString(R.string.refresh))
        assertEquals("Remote desktop", en.getString(R.string.remote_desktop))
        assertEquals("Open Moonlight", en.getString(R.string.remote_open))
        assertTrue(en.getString(R.string.remote_load_failed).contains("Refresh"))
        for (tag in listOf("zh", "zh-CN", "zh-Hans-CN")) {
            val zh = localized(Locale.forLanguageTag(tag))
            assertEquals("重新连接", zh.getString(R.string.reconnect))
            assertEquals("正在重新连接…", zh.getString(R.string.reconnecting))
            assertEquals("重试", zh.getString(R.string.retry))
            assertEquals("刷新", zh.getString(R.string.refresh))
            assertEquals("远程桌面", zh.getString(R.string.remote_desktop))
            assertEquals("打开 Moonlight", zh.getString(R.string.remote_open))
            assertTrue(zh.getString(R.string.remote_load_failed).contains("刷新"))
        }
    }

    @Test fun nativeDesktopControlsUseTheActiveCatalog() {
        val en = localized(Locale.US)
        assertEquals("Pane Native Remote Desktop", en.getString(Screen.REMOTE_DESKTOP.title))
        assertEquals("Enabled and ready", en.getString(R.string.remote_enabled))
        assertEquals("Disabled on PC — enable in Pane Desktop", en.getString(R.string.remote_disabled))
        assertEquals("PC desktop is locked or unavailable", en.getString(R.string.remote_locked))
        assertEquals("Unsupported by this PC version", en.getString(R.string.remote_unsupported))
        assertEquals("Monitor 2", en.getString(R.string.remote_monitor, 2))
        for (tag in listOf("zh", "zh-CN")) {
            val zh = localized(Locale.forLanguageTag(tag))
            assertEquals("Pane 原生远程桌面", zh.getString(Screen.REMOTE_DESKTOP.title))
            assertEquals("已开启，可直接控制", zh.getString(R.string.remote_enabled))
            assertEquals("电脑端未开启远程控制，请在桌面端开启", zh.getString(R.string.remote_disabled))
            assertEquals("电脑处于锁屏或不可操作桌面", zh.getString(R.string.remote_locked))
            assertEquals("当前电脑版本不支持", zh.getString(R.string.remote_unsupported))
            assertEquals("显示器 2", zh.getString(R.string.remote_monitor, 2))
            assertEquals("1080p · 60fps", zh.getString(R.string.remote_preset, 1080, 60))
            assertEquals("仅观看模式", zh.getString(R.string.remote_view_only))
            assertEquals("触控板", zh.getString(R.string.remote_trackpad))
        }
    }

    @Test fun signalingAndNatDiagnosticsAreLocalized() {
        val en = localized(Locale.US)
        assertEquals("Signaling server URL (optional)", en.getString(R.string.signal_url_label))
        assertEquals("IPv6 direct", en.getString(R.string.nat_ipv6_direct))
        assertEquals("Symmetric NAT", en.getString(R.string.nat_symmetric))
        assertEquals("Signal connected", en.getString(R.string.signal_connected))
        assertTrue(en.getString(R.string.symmetric_nat_hint).contains("Tailscale/WireGuard"))
        for (tag in listOf("zh", "zh-CN", "zh-Hans-CN")) {
            val zh = localized(Locale.forLanguageTag(tag))
            assertEquals("信令服务地址（选填）", zh.getString(R.string.signal_url_label))
            assertEquals("公网 IPv6 直连", zh.getString(R.string.nat_ipv6_direct))
            assertEquals("圆锥型 NAT", zh.getString(R.string.nat_cone))
            assertEquals("对称型 NAT", zh.getString(R.string.nat_symmetric))
            assertEquals("信令已连接", zh.getString(R.string.signal_connected))
            assertEquals("未配置", zh.getString(R.string.signal_not_configured))
            assertTrue(zh.getString(R.string.signaling_fetching).contains("信令"))
            assertTrue(zh.getString(R.string.symmetric_nat_hint).contains("Tailscale/WireGuard"))
        }
    }
}
