package dev.pane.app.data

import android.content.Context
import android.content.SharedPreferences
import androidx.room.Room
import com.google.gson.JsonObject
import dev.pane.app.api.RemoteAccessInfo
import dev.pane.app.api.SharePath
import dev.pane.app.auth.*
import dev.pane.app.lan.Endpoint
import dev.pane.app.lan.RemoteTarget
import dev.pane.app.protocol.*
import dev.pane.app.security.*
import java.io.Closeable
import java.io.IOException
import java.security.MessageDigest
import java.time.Instant
import java.util.concurrent.Callable
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CopyOnWriteArraySet

/** Process singleton. Call on an IO dispatcher. No decrypted pairing-secret cache. */
class PaneRepository internal constructor(
    private val db: PaneDatabase,
    private val protector: KeyProtector,
    pairingPreferences: SharedPreferences? = null,
    private val now: () -> Long = { Instant.now().epochSecond }
) {
    companion object {
        private var instance: PaneRepository? = null
        @Synchronized fun open(context: Context): PaneRepository = instance ?: PaneRepository(
            Room.databaseBuilder(context.applicationContext, PaneDatabase::class.java, "pane.db").build(),
            AndroidKeyProtector.load(), context.getSharedPreferences("pairing", Context.MODE_PRIVATE)
        ).also { instance = it }
    }

    private val dao = db.state()
    private val pendingStore = pairingPreferences?.let { PendingPairingStore(it, protector) }
    private fun <T> transaction(block: () -> T): T = db.runInTransaction(Callable { block() })
    private val clients = mutableMapOf<String, MutableSet<Closeable>>()
    private var remotes: RemoteEndpointStore? = null
    @Synchronized internal fun attachRemoteStore(store: RemoteEndpointStore) { remotes = store }

    @Synchronized internal fun rememberSpki(host: String, expected: PairingGeneration, pin: String, spki: ByteArray) {
        if (isGenerationLive(host, expected)) remotes?.rememberSpki(host, pin, spki)
    }

    // Synchronize with revoke/rotate so a late diagnostics response cannot restore a retired address.
    @Synchronized internal fun learnRemote(host: String, client: Closeable, info: RemoteAccessInfo) {
        if (clients[host]?.contains(client) == true) remotes?.learn(host, info)
    }

    // Tokens are process-local. Main can check one without waiting on a database or preference write.
    internal class PairingGeneration
    private val generations = ConcurrentHashMap<String, PairingGeneration>()
    internal fun generation(host: String) = generations[host]
    internal fun isGenerationLive(host: String, expected: PairingGeneration) = generation(host) === expected

    @Synchronized internal fun hostsAndCleanRevoked() = dao.hosts().also { rows ->
        rows.filter { it.status == HostStatus.REVOKED }.forEach { remotes?.forget(it.hostId) }
    }

    @Synchronized internal fun forgetRejected(host: String, expected: PairingGeneration) {
        if (isGenerationLive(host, expected)) remotes?.forget(host)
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

    init {
        // The IO-only process singleton has not been published yet. Even reservations
        // issued in this same second must belong to the previous process.
        val startup = now()
        retireAbandonedPending(startup)
        pruneResolvedLedger(startup - 86_400, 512)
        dao.hosts().filter { it.status == HostStatus.PAIRED }.forEach { generations[it.hostId] = PairingGeneration() }
    }

    /** A revoked ID and SPKI are permanently retired by paned. This change affects every host. */
    @Synchronized fun rotateIdentity(): DeviceIdentity {
        val next = DeviceIdentity.generate()
        val sealed = next.sealedRecord()
        pendingStore?.clear()
        // Prepare the seal first. No new connections or enrollments can race this transition.
        generations.clear()
        val open = clients.values.flatten() + pairingClients
        open.forEach { it.close() }
        clients.clear()
        pairingClients.clear()
        val retired = transaction {
            val rows = dao.hosts()
            for (host in rows) {
                dao.revoke(host.hostId)
                cleanup(host.hostId, null)
            }
            dao.save(sealed)
            rows
        }
        identity = next
        retired.forEach { remotes?.forget(it.hostId) }
        return next
    }

    private fun purpose(host: String, pin: String) = "pair/$host/$pin/" + identity.id + "/" + identity.pin

    @Synchronized internal fun pendingPairing() = pendingStore?.read(identity.id, now())

    @Synchronized internal fun dismissPairing(expected: PendingPairing) {
        if (pendingPairing() == expected) pendingStore?.clear()
    }

    // A pending PC confirmation from before a local revocation cannot re-enable the host.
    @Synchronized internal fun enrollment() = Enrollment(identity, revision)

    internal inner class Enrollment(private val phone: DeviceIdentity, private val started: Long) {
        private fun requireCurrent(host: String) {
            check(phone === identity && (revokedAt[host] ?: 0L) <= started)
        }

        fun stage(pending: PendingPairing, scalar: ByteArray) = synchronized(this@PaneRepository) {
            requireCurrent(pending.hostDeviceId)
            check(pendingPairing() == null)
            dao.host(pending.hostDeviceId)?.let {
                check(it.status != HostStatus.PAIRED && it.hostSpkiSha256 == pending.hostPin)
            }
            checkNotNull(pendingStore).save(phone.id, pending, scalar)
        }

        fun confirm(expected: PendingPairing, confirmation: JsonObject, hostSpki: ByteArray? = null) = synchronized(this@PaneRepository) {
            requireCurrent(expected.hostDeviceId)
            checkNotNull(pendingStore?.read(phone.id, now()) { pending, scalar ->
                check(pending == expected)
                pending.confirm(confirmation, scalar) { host, secret ->
                    invoke(host, pending.displayName, pending.hostPin, pending.lanAuthority, secret)
                    if (hostSpki != null) remotes?.rememberSpki(host, pending.hostPin, hostSpki)
                }
            })
        }

        operator fun invoke(host: String, name: String, pin: String, hint: String, secret: ByteArray) {
            synchronized(this@PaneRepository) {
                requireCurrent(host)
                if (isPaired(host)) {
                    // Recovery after a lost ACK must preserve the original row and live clients.
                    active(host) { row, key ->
                        check(row.hostSpkiSha256 == pin && MessageDigest.isEqual(key, secret))
                    }
                } else paired(host, name, pin, hint, secret)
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
        val previous = dao.host(host)
        check(previous == null || previous.status != HostStatus.PAIRED && previous.hostSpkiSha256 == pin)
        if (previous != null) remotes?.forget(host)
        val sealed = protector.seal(purpose(host, pin), secret)
        dao.save(PairedHostEntity(host, name, pin, sealed, protector.alias, hint, HostStatus.PAIRED, now()))
        blocked.remove(host)
        generations[host] = PairingGeneration()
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

    /**
     * Live signaling lease bound to one active pairing generation. Revoking the host or rotating
     * phone identity immediately cancels every attached network resource and blocks further key use
     * or replay/endpoint commits from this lease, even if the host is later re-paired.
     */
    internal class SignalLease internal constructor(
        private val repository: PaneRepository,
        val hostId: String,
        val hostPin: String,
        val phone: DeviceIdentity,
        val generation: PairingGeneration,
        private val onRevoke: () -> Unit
    ) : Closeable {
        @Volatile private var closed = false
        private val attached = CopyOnWriteArraySet<Closeable>()
        internal val tracker = Closeable { revokeNow() }

        fun isAlive(): Boolean = !closed && repository.isGenerationLive(hostId, generation)

        fun attach(resource: Closeable): AutoCloseable {
            if (!isAlive()) {
                runCatching { resource.close() }
                throw IOException("Pairing revoked")
            }
            attached.add(resource)
            if (!isAlive()) {
                attached.remove(resource)
                runCatching { resource.close() }
                throw IOException("Pairing revoked")
            }
            return AutoCloseable { attached.remove(resource) }
        }

        /** Decrypts the pairing key on the caller (IO) thread, runs [block], and wipes the key before returning. */
        fun <T> withKey(block: (ByteArray) -> T): T? {
            if (!isAlive()) return null
            return repository.withLeasePairingKey(hostId, generation, block)
        }

        /** Runs [block] serialized under PaneRepository's lock only if this pairing generation is still live. */
        fun <T> commitIfAlive(block: () -> T): T? {
            if (!isAlive()) return null
            return repository.commitIfLeaseAlive(hostId, generation, block)
        }

        private fun revokeNow() {
            closed = true
            onRevoke()
            attached.forEach { runCatching { it.close() } }
            attached.clear()
        }

        override fun close() {
            closed = true
            attached.forEach { runCatching { it.close() } }
            attached.clear()
            repository.detachLease(hostId, tracker)
        }
    }

    @Synchronized internal fun openSignalLease(host: String, onRevoke: () -> Unit = {}): SignalLease? {
        if (!isPaired(host)) return null
        val row = dao.host(host) ?: return null
        if (row.status != HostStatus.PAIRED || row.keyAlias != protector.alias || row.sealedPairingSecret == null) {
            return null
        }
        val generation = generation(host) ?: return null
        val lease = SignalLease(this, host, row.hostSpkiSha256, identity, generation, onRevoke)
        clients.getOrPut(host) { mutableSetOf() }.add(lease.tracker)
        return lease
    }

    @Synchronized private fun <T> withLeasePairingKey(
        host: String,
        generation: PairingGeneration,
        block: (ByteArray) -> T
    ): T? {
        if (!isGenerationLive(host, generation)) return null
        return runCatching { active(host) { _, key -> block(key) } }.getOrNull()
    }

    @Synchronized private fun <T> commitIfLeaseAlive(
        host: String,
        generation: PairingGeneration,
        block: () -> T
    ): T? {
        if (!isGenerationLive(host, generation)) return null
        return block()
    }

    @Synchronized private fun detachLease(host: String, tracker: Closeable) {
        clients[host]?.remove(tracker)
    }

    @Synchronized fun channels(host: String, epochSeconds: Long = 60) = active(host) { _, key ->
        Channels.window(key, host, identity.id, now(), epochSeconds)
    }

    /** Always resolve against the live row, even if a caller retained an earlier channel ID. */
    @Synchronized fun acceptsChannel(host: String, id: String, epochSeconds: Long = 60): Boolean {
        if (!isPaired(host)) return false
        return channels(host, epochSeconds).any { it.channelId == id }
    }

    @Synchronized internal fun <T : Closeable> track(
        host: String,
        expected: PairingGeneration? = null,
        target: RemoteTarget? = null,
        create: (String, () -> Unit) -> T
    ): T {
        if (expected != null) check(isGenerationLive(host, expected)) { "Pairing retired" }
        if (target != null) check(remotes?.permits(host, target) != false) { "Overlay disabled" }
        return active(host) { row, _ ->
            val set = clients.getOrPut(host) { mutableSetOf() }
            lateinit var client: T
            client = create(row.hostSpkiSha256) { synchronized(this) { set.remove(client) } }
            set.add(client)
            client
        }
    }

    @Synchronized fun revoke(host: String) {
        if (pendingPairing()?.hostDeviceId == host) pendingStore?.clear()
        generations.remove(host)
        blocked.add(host)
        revokedAt[host] = ++revision
        clients.remove(host)?.toList()?.forEach { it.close() }
        transaction {
            dao.revoke(host)
            cleanup(host, null)
        }
        remotes?.forget(host)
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
    fun continueWatching(host: String, limit: Int = 20) = dao.continueWatching(host, limit)
    @Synchronized fun discardProgress(value: PlaybackProgressEntity) {
        // A delayed stat must not erase a more recent checkpoint at the same path.
        if (progress(value.hostId, value.shareId, value.relativePath) == value) dao.removeProgress(value)
    }
    @Synchronized fun save(value: SyncCursorEntity) = active(value.hostId) { _, _ ->
        require(value.lastAckSeq >= (dao.cursor(value.hostId)?.lastAckSeq ?: 0))
        dao.save(value)
    }
    fun cursor(host: String) = dao.cursor(host)
    fun acknowledgeEvents(host: String, lastAckSeq: Long, historyIncomplete: Boolean) =
        save(SyncCursorEntity(host, lastAckSeq, now(), historyIncomplete))

    data class Reservation(val entry: IdempotencyLedgerEntity, val first: Boolean)

    private fun retireAbandonedPending(cutoffUtc: Long) = dao.retireAbandonedPending(cutoffUtc)

    internal fun pruneResolvedLedger(expiredBeforeUtc: Long, maxRows: Int): Int {
        require(maxRows >= 0)
        return dao.pruneResolvedLedger(minOf(expiredBeforeUtc, now() - 86_400), maxRows)
    }

    private var reservationsSincePrune = 0

    internal fun reserveFile(host: String, op: String, target: JsonObject, arguments: JsonObject) =
        reserve(host, java.util.UUID.randomUUID().toString(), op, target, arguments, now(), if (op == "upload_commit") 3600 else 300).also {
            check(it.first)
        }.entry

    /** Retain unresolved bindings and a day of expired tombstones. Never retry an expired request. */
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
                if (++reservationsSincePrune >= 256) {
                    pruneResolvedLedger(time - 86_400, 512)
                    reservationsSincePrune = 0
                }
                Reservation(entry, true)
            }
        }
    }

    @Synchronized internal fun reconcileUpload(entry: IdempotencyLedgerEntity, result: LedgerState) = transaction {
        require(entry.opType == "upload_commit" && result in setOf(LedgerState.SUCCEEDED, LedgerState.FAILED))
        val row = dao.ledger(entry.hostId, entry.idempotencyKey) ?: error("Missing commit")
        check(row == entry.copy(state = row.state))
        check(row.state == LedgerState.UNCERTAIN || row.state == LedgerState.PENDING || row.state == result)
        dao.update(row.copy(state = result))
    }

    @Synchronized fun settle(entry: IdempotencyLedgerEntity, state: LedgerState) = transaction {
        check(entry == dao.ledger(entry.hostId, entry.idempotencyKey))
        check(entry.state == LedgerState.PENDING && state != LedgerState.PENDING)
        dao.update(entry.copy(state = state))
    }
}
