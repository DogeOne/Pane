package dev.pane.app.data

import androidx.room.*
import kotlinx.coroutines.flow.Flow

enum class HostStatus { PAIRED, REVOKED }
enum class LedgerState { PENDING, SUCCEEDED, FAILED, UNCERTAIN }
enum class SecurityLevel { CREDENTIAL_ALLOWED, STRONG }

// All UTC fields are Unix seconds. Only ciphertext may cross the private-material DAO boundary.
@Entity
data class IdentityEntity(
    @PrimaryKey val slot: Int = 1, val phoneId: String, val spki: ByteArray, val sealedIdentity: ByteArray
)

@Entity
data class PairedHostEntity(
    @PrimaryKey val hostId: String, val displayName: String, val hostSpkiSha256: String,
    val sealedPairingSecret: ByteArray?, val keyAlias: String, val lanHint: String?,
    val status: HostStatus, val pairedAtUtc: Long, val lastConnectedAtUtc: Long? = null
)

@Entity
data class AppSettingsEntity(
    @PrimaryKey val slot: Int = 1, val securityLevel: SecurityLevel = SecurityLevel.STRONG,
    val autoLockSeconds: Long = 30, val lastSyncUtc: Long? = null
)

@Entity(primaryKeys = ["hostId", "shareId", "relativePath"])
data class FavoriteEntity(
    val hostId: String, val shareId: String, val relativePath: String, val displayName: String, val createdAtUtc: Long
)

@Entity(primaryKeys = ["hostId", "shareId", "relativePath"])
data class PlaybackProgressEntity(
    val hostId: String, val shareId: String, val relativePath: String, val fileVersionJson: String,
    val positionMs: Long, val durationMs: Long, val updatedAtUtc: Long
)

@Entity(primaryKeys = ["hostId", "idempotencyKey"])
data class IdempotencyLedgerEntity(
    val hostId: String, val idempotencyKey: String, val opType: String, val payloadDigestSha256: String,
    val state: LedgerState, val issuedAtUtc: Long, val expiresAtUtc: Long
)

@Entity
data class SyncCursorEntity(
    @PrimaryKey val hostId: String, val lastAckSeq: Long, val lastSyncUtc: Long, val historyIncomplete: Boolean
)

@Dao
internal interface StateDao {
    @Query("SELECT * FROM IdentityEntity WHERE slot=1") fun identity(): IdentityEntity?
    @Upsert fun save(value: IdentityEntity)
    @Query("SELECT * FROM PairedHostEntity WHERE hostId=:host") fun host(host: String): PairedHostEntity?
    @Query("SELECT * FROM PairedHostEntity ORDER BY lastConnectedAtUtc DESC, displayName ASC")
    fun hosts(): List<PairedHostEntity>
    @Upsert fun save(value: PairedHostEntity)
    @Query("UPDATE PairedHostEntity SET status='REVOKED', sealedPairingSecret=NULL, lanHint=NULL WHERE hostId=:host")
    fun revoke(host: String)
    @Query("UPDATE PairedHostEntity SET lastConnectedAtUtc=:time, lanHint=COALESCE(:lanHint, lanHint) " +
        "WHERE hostId=:host AND status='PAIRED'")
    fun connected(host: String, time: Long, lanHint: String? = null)
    @Query("SELECT * FROM AppSettingsEntity WHERE slot=1") fun settings(): AppSettingsEntity?
    @Query("UPDATE AppSettingsEntity SET lastSyncUtc=:time WHERE slot=1") fun synced(time: Long)
    @Upsert fun save(value: AppSettingsEntity)

    @Upsert fun save(value: FavoriteEntity)
    @Query("SELECT * FROM FavoriteEntity WHERE hostId=:host ORDER BY createdAtUtc DESC")
    fun favorites(host: String): List<FavoriteEntity>
    @Query("SELECT EXISTS(SELECT 1 FROM FavoriteEntity WHERE hostId=:host AND shareId=:share AND relativePath=:path)")
    fun isFavorite(host: String, share: String, path: String): Boolean
    @Query("DELETE FROM FavoriteEntity WHERE hostId=:host AND (:share IS NULL OR shareId=:share) AND (:path IS NULL OR relativePath=:path)")
    fun removeFavorites(host: String, share: String?, path: String?)
    @Upsert fun save(value: PlaybackProgressEntity)
    @Query("SELECT * FROM PlaybackProgressEntity WHERE hostId=:host AND shareId=:share AND relativePath=:path")
    fun progress(host: String, share: String, path: String): PlaybackProgressEntity?
    @Query("SELECT * FROM PlaybackProgressEntity WHERE hostId=:host AND durationMs > 0 " +
        "AND positionMs >= 10000 AND positionMs < durationMs - 30000 ORDER BY updatedAtUtc DESC LIMIT :limit")
    fun continueWatching(host: String, limit: Int): Flow<List<PlaybackProgressEntity>>
    @Delete fun removeProgress(value: PlaybackProgressEntity)
    @Query("DELETE FROM PlaybackProgressEntity WHERE hostId=:host AND (:share IS NULL OR shareId=:share)")
    fun removeProgress(host: String, share: String?)
    @Upsert fun save(value: SyncCursorEntity)
    @Query("SELECT * FROM SyncCursorEntity WHERE hostId=:host") fun cursor(host: String): SyncCursorEntity?
    @Query("DELETE FROM SyncCursorEntity WHERE hostId=:host") fun clearCursor(host: String)

    @Insert fun insert(value: IdempotencyLedgerEntity)
    @Query("SELECT * FROM IdempotencyLedgerEntity WHERE hostId=:host AND idempotencyKey=:key")
    fun ledger(host: String, key: String): IdempotencyLedgerEntity?
    @Update fun update(value: IdempotencyLedgerEntity)
    @Query("UPDATE IdempotencyLedgerEntity SET state='UNCERTAIN' WHERE state='PENDING' AND issuedAtUtc<=:cutoffUtc")
    fun retireAbandonedPending(cutoffUtc: Long): Int
    @Query("DELETE FROM IdempotencyLedgerEntity WHERE rowid IN (" +
        "SELECT rowid FROM IdempotencyLedgerEntity WHERE state IN ('SUCCEEDED','FAILED') " +
        "AND expiresAtUtc<:expiredBeforeUtc ORDER BY expiresAtUtc, rowid LIMIT :maxRows)")
    fun pruneResolvedLedger(expiredBeforeUtc: Long, maxRows: Int): Int
}

@Database(
    entities = [IdentityEntity::class, PairedHostEntity::class, AppSettingsEntity::class, FavoriteEntity::class,
        PlaybackProgressEntity::class, IdempotencyLedgerEntity::class, SyncCursorEntity::class],
    version = 1
)
abstract class PaneDatabase : RoomDatabase() {
    internal abstract fun state(): StateDao
}
