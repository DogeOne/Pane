package dev.pane.app.data

import android.content.Context
import androidx.room.Room
import com.google.gson.JsonObject
import dev.pane.app.api.EventPage
import dev.pane.app.api.RemoteAccessInfo
import dev.pane.app.api.SharePath
import dev.pane.app.auth.*
import dev.pane.app.lan.Endpoint
import dev.pane.app.protocol.*
import dev.pane.app.security.*
import java.io.Closeable
import java.time.Instant
import java.util.concurrent.Callable

/** Process singleton. Call on an IO dispatcher. No decrypted pairing-secret cache. */
class PaneRepository internal constructor(
    private val db: PaneDatabase,
    private val protector: KeyProtector,
    private val now: () -> Long = { Instant.now().epochSecond }
) {
    companion object {
        private var instance: PaneRepository? = null
        @Synchronized fun open(context: Context): PaneRepository = instance ?: PaneRepository(
            Room.databaseBuilder(context.applicationContext, PaneDatabase::class.java, "pane.db").build(),
            AndroidKeyProtector.load()
        ).also { instance = it }
    }

    private val dao = db.state()
    private fun <T> transaction(block: () -> T): T = db.runInTransaction(Callable { block() })
    private val clients = mutableMapOf<String, MutableSet<Closeable>>()
    private var remotes: RemoteEndpointStore? = null
    @Synchronized internal fun attachRemoteStore(store: RemoteEndpointStore) { remotes = store }

    // Synchronize with revoke/rotate so a late diagnostics response cannot restore a retired address.
    @Synchronized internal fun learnRemote(host: String, client: Closeable, info: RemoteAccessInfo) {
        if (clients[host]?.contains(client) == true) remotes?.learn(host, info)
    }
    private val pairingClients = mutableSetOf<Closeable>()
    private val blocked = mutableSetOf<String>()
    private val revokedAt = mutableMapOf<String, Long>()
    private var revision = 0L
    private fun DeviceIdentity.sealedRecord() =
        IdentityEntity(phoneId = id, spki = spki, sealedIdentity = seal(protector))

    @get:Synchronized
    var identity = transaction {
        val record = dao.identity()
        if (record == null) {
            check(dao.hosts().isEmpty())
            DeviceIdentity.generate().also { dao.save(it.sealedRecord()) }
        } else DeviceIdentity.restore(record.phoneId, record.spki, record.sealedIdentity, protector)
    }
        private set

    /** A revoked ID and SPKI are permanently retired by paned. This change affects every host. */
    @Synchronized fun rotateIdentity(): DeviceIdentity {
        val next = DeviceIdentity.generate()
        val sealed = next.sealedRecord()
        // Prepare the seal first. No new connections or enrollments can race this transition.
        val open = clients.values.flatten() + pairingClients
        open.forEach { it.close() }
        clients.clear()
        pairingClients.clear()
        transaction {
            for (host in dao.hosts()) {
                remotes?.forget(host.hostId)
                dao.revoke(host.hostId)
                cleanup(host.hostId, null)
            }
            dao.save(sealed)
        }
        identity = next
        return next
    }

    private fun purpose(host: String, pin: String) = "pair/$host/$pin/" + identity.id + "/" + identity.pin

    // A pending PC confirmation from before a local revocation cannot re-enable the host.
    @Synchronized internal fun enrollment(): (String, String, String, String, ByteArray) -> Unit {
        val started = revision
        val phone = identity
        return { host, name, pin, hint, secret ->
            synchronized(this) {
                check(phone === identity && (revokedAt[host] ?: 0L) <= started)
                paired(host, name, pin, hint, secret)
            }
        }
    }

    @Synchronized internal fun trackPairing(phone: DeviceIdentity, client: Closeable): AutoCloseable {
        // Rotation may have completed while the TLS context was being constructed.
        if (phone !== identity) {
            client.close()
            error("Phone identity retired")
        }
        pairingClients.add(client)
        return AutoCloseable { synchronized(this) { pairingClients.remove(client) } }
    }

    @Synchronized internal fun paired(host: String, name: String, pin: String, hint: String?, secret: ByteArray) {
        require(host.matches(deviceIdFormat) && pin.matches(pinFormat) && secret.size == 32)
        check(dao.host(host)?.status != HostStatus.PAIRED)
        val sealed = protector.seal(purpose(host, pin), secret)
        dao.save(PairedHostEntity(host, name, pin, sealed, protector.alias, hint, HostStatus.PAIRED, now()))
        blocked.remove(host)
    }

    private fun <T> active(host: String, action: (PairedHostEntity, ByteArray) -> T): T {
        val row = checkNotNull(dao.host(host))
        check(host !in blocked && row.status == HostStatus.PAIRED && row.keyAlias == protector.alias)
        val secret = protector.open(purpose(host, row.hostSpkiSha256), checkNotNull(row.sealedPairingSecret))
        return try {
            check(secret.size == 32)
            action(row, secret)
        } finally { secret.fill(0) }
    }

    fun hosts() = dao.hosts()
    // Serialize with revoke(), which closes sockets before it updates Room.
    @Synchronized internal fun isPaired(host: String) =
        host !in blocked && dao.host(host)?.status == HostStatus.PAIRED

    @Synchronized fun channels(host: String, epochSeconds: Long = 60) = active(host) { _, key ->
        Channels.window(key, host, identity.id, now(), epochSeconds)
    }

    /** Always resolve against the live row, even if a caller retained an earlier channel ID. */
    @Synchronized fun acceptsChannel(host: String, id: String, epochSeconds: Long = 60): Boolean {
        if (!isPaired(host)) return false
        return channels(host, epochSeconds).any { it.channelId == id }
    }

    @Synchronized internal fun <T : Closeable> track(host: String, create: (String, () -> Unit) -> T): T =
        active(host) { row, _ ->
            val set = clients.getOrPut(host) { mutableSetOf() }
            lateinit var client: T
            client = create(row.hostSpkiSha256) { synchronized(this) { set.remove(client) } }
            set.add(client)
            client
        }

    @Synchronized fun revoke(host: String) {
        blocked.add(host)
        revokedAt[host] = ++revision
        clients.remove(host)?.toList()?.forEach { it.close() }
        remotes?.forget(host)
        transaction {
            dao.revoke(host)
            cleanup(host, null)
        }
    }

    private fun cleanup(host: String, share: String?) {
        dao.removeFavorites(host, share, null)
        dao.removeProgress(host, share)
        dao.clearCursor(host)
    }
    @Synchronized fun removeShare(host: String, share: String) = transaction { cleanup(host, share) }
    fun settings() = dao.settings() ?: AppSettingsEntity()
    fun settingsTarget(value: AppSettingsEntity) = Target(
        OperationType.REDUCE_SECURITY_LEVEL, "Pane security",
        (value.securityLevel.name + "/" + value.autoLockSeconds).encodeToByteArray().sha256().hex()
    )

    fun updateSettings(value: AppSettingsEntity, gate: AuthGate, token: OperationAuthToken? = null) = transaction {
        require(value.slot == 1 && value.autoLockSeconds in 0..86400)
        val old = settings()
        if (value.securityLevel < old.securityLevel || value.autoLockSeconds > old.autoLockSeconds) {
            check(token != null && gate.consume(token, settingsTarget(value)))
        }
        dao.save(value)
    }

    @Synchronized fun connected(host: String, peer: Endpoint? = null) = active(host) { _, _ ->
        dao.connected(host, now(), peer?.authority())
    }
    // Editing a destination is not a successful connection. Preserve the last-used ordering.
    @Synchronized internal fun saveLanAddress(host: String, peer: Endpoint) = active(host) { row, _ ->
        dao.save(row.copy(lanHint = peer.authority()))
    }
    @Synchronized fun synced(host: String, peer: Endpoint? = null): Long = active(host) { _, _ ->
        val time = now()
        transaction {
            if (dao.settings() == null) dao.save(AppSettingsEntity(lastSyncUtc = time))
            else dao.synced(time)
            dao.connected(host, time, peer?.authority())
        }
        time
    }
    @Synchronized fun save(value: FavoriteEntity) = active(value.hostId) { _, _ -> dao.save(value) }
    fun favorites(hostId: String) = dao.favorites(hostId)
    fun isFavorite(hostId: String, shareId: String, relativePath: String) =
        dao.isFavorite(hostId, shareId, relativePath)
    @Synchronized fun toggleFavorite(hostId: String, shareId: String, relativePath: String, displayName: String) =
        active(hostId) { _, _ ->
            transaction {
                val add = !isFavorite(hostId, shareId, relativePath)
                if (add) dao.save(FavoriteEntity(hostId, shareId, relativePath, displayName, now()))
                else dao.removeFavorites(hostId, shareId, relativePath)
                add
            }
        }
    fun unfavorite(host: String, share: String, path: String) = dao.removeFavorites(host, share, path)
    @Synchronized internal fun relocateFavorite(host: String, from: SharePath, to: SharePath, directory: Boolean = false) =
        active(host) { _, _ ->
            transaction {
                if (directory) {
                    val prefix = from.relativePath + "/"
                    favorites(host).filter { it.shareId == from.shareId && it.relativePath.startsWith(prefix) }.forEach {
                        unfavorite(host, from.shareId, it.relativePath)
                        val suffix = it.relativePath.removePrefix(from.relativePath)
                        dao.save(it.copy(shareId = to.shareId, relativePath = to.relativePath + suffix))
                    }
                }
                if (isFavorite(host, from.shareId, from.relativePath)) {
                    unfavorite(host, from.shareId, from.relativePath)
                    dao.save(FavoriteEntity(host, to.shareId, to.relativePath, to.relativePath.substringAfterLast('/'), now()))
                }
            }
        }
    @Synchronized fun save(value: PlaybackProgressEntity) = active(value.hostId) { _, _ ->
        require(value.positionMs in 0..value.durationMs)
        dao.save(value)
    }
    fun progress(host: String, share: String, path: String) = dao.progress(host, share, path)
    @Synchronized fun save(value: SyncCursorEntity) = active(value.hostId) { _, _ ->
        require(value.lastAckSeq >= (dao.cursor(value.hostId)?.lastAckSeq ?: 0))
        dao.save(value)
    }
    fun cursor(host: String) = dao.cursor(host)
    fun acknowledgeEvents(host: String, lastAckSeq: Long, historyIncomplete: Boolean) =
        save(SyncCursorEntity(host, lastAckSeq, now(), historyIncomplete))

    // A confirmed 204 gap is the sole exception to monotonic acknowledgments. A delayed
    // response must never rewind a cursor another connection already moved.
    @Synchronized internal fun resetEventCursor(previous: SyncCursorEntity, page: EventPage) =
        active(previous.hostId) { _, _ ->
            require(page.notification == null && page.historyIncomplete && page.latestSeq in 0 until previous.lastAckSeq)
            check(dao.cursor(previous.hostId) == previous)
            dao.save(SyncCursorEntity(previous.hostId, page.latestSeq, now(), historyIncomplete = true))
        }

    data class Reservation(val entry: IdempotencyLedgerEntity, val first: Boolean)

    internal fun reserveFile(host: String, op: String, target: JsonObject, arguments: JsonObject) =
        reserve(host, java.util.UUID.randomUUID().toString(), op, target, arguments, now(), 300).also {
            check(it.first)
        }.entry

    /** Keep expired bindings as tombstones. A retry never claims a second execution. */
    @Synchronized fun reserve(host: String, key: String, op: String, target: JsonObject, arguments: JsonObject,
                              issued: Long, ttlSeconds: Long): Reservation = transaction {
        active(host) { _, _ ->
            require(key.matches(deviceIdFormat) && ttlSeconds in 1..9007199254740991L)
            require(op in setOf("mkdir", "rename", "copy", "move", "recycle", "upload_commit", "create_task",
                "send_message", "send_attachment", "approve", "deny", "interrupt"))
            val expires = Math.addExact(issued, ttlSeconds)
            val body = JsonObject().apply {
                addProperty("opType", op)
                add("target", target)
                add("arguments", arguments)
            }
            val digest = Wire.canonical(body).sha256().hex()
            val old = dao.ledger(host, key)
            val time = now()
            check(issued <= time && time < expires && (old == null || time < old.expiresAtUtc)) { "expired" }
            if (old != null) {
                check(old.opType == op && old.payloadDigestSha256 == digest &&
                    old.issuedAtUtc == issued && old.expiresAtUtc == expires) { "idempotency_conflict" }
                Reservation(old, false)
            } else {
                val entry = IdempotencyLedgerEntity(host, key, op, digest, LedgerState.PENDING, issued, expires)
                dao.insert(entry)
                Reservation(entry, true)
            }
        }
    }

    @Synchronized fun settle(entry: IdempotencyLedgerEntity, state: LedgerState) = transaction {
        check(entry == dao.ledger(entry.hostId, entry.idempotencyKey))
        check(entry.state == LedgerState.PENDING && state != LedgerState.PENDING)
        dao.update(entry.copy(state = state))
    }
}
