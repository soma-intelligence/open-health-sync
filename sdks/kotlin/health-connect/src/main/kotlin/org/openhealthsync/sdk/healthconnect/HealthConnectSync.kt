// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.sdk.healthconnect

import android.content.Context
import androidx.activity.result.contract.ActivityResultContract
import androidx.health.connect.client.HealthConnectClient
import androidx.health.connect.client.HealthConnectFeatures
import androidx.health.connect.client.PermissionController
import androidx.health.connect.client.permission.HealthPermission
import java.io.File
import java.io.IOException
import java.time.Duration
import java.time.Instant
import java.time.ZoneId
import kotlin.coroutines.AbstractCoroutineContextElement
import kotlin.coroutines.CoroutineContext
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.job
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import org.openhealthsync.sdk.AppleHealthPartBuilder
import org.openhealthsync.sdk.HealthConnectPart
import org.openhealthsync.sdk.HealthConnectPartBuilder
import org.openhealthsync.sdk.OhsApiException
import org.openhealthsync.sdk.OhsClient
import org.openhealthsync.sdk.UploadResult

/** Whether Health Connect can be used on this device. */
public enum class HealthConnectAvailability {
    /** Health Connect is installed and recent enough. */
    AVAILABLE,

    /** The Health Connect app must be installed or updated first (Android 13 and lower). */
    PROVIDER_UPDATE_REQUIRED,

    /** This device cannot run Health Connect. */
    UNAVAILABLE,
}

/** Sends one part to the server. [OhsClient.uploadHealthConnectPart] is the real one. */
public fun interface HealthConnectPartUploader {
    public suspend fun upload(part: HealthConnectPart): UploadResult
}

/**
 * The user was signed out with [HealthConnectSync.forgetUser] while this sync ran, or before
 * it started. Build another [HealthConnectSync] for the next user.
 */
public class SignedOutException : IllegalStateException("the user was signed out: build a new HealthConnectSync")

/** The settings of a [HealthConnectSync]. */
public data class HealthConnectSyncOptions(
    /**
     * How far back the first sync of a type reads. `Duration.ZERO` reads nothing old and only
     * follows changes from then on; null reads everything Health Connect lets the app see.
     * Health Connect itself stops at 30 days before the first permission grant unless the app
     * holds [HealthPermission.PERMISSION_READ_HEALTH_DATA_HISTORY].
     */
    val initialBackfill: Duration? = Duration.ofDays(30),
    /**
     * How far back a type is read again when its changes token has expired (Health Connect
     * keeps changes about 30 days, so this happens after a long time without a sync). Records
     * deleted during the gap are not known and stay on the server.
     */
    val expiredTokenWindow: Duration = Duration.ofDays(30),
    /** The most NDJSON bytes of one part, before compression. The server takes 64 MiB. */
    val maxPartBytes: Int = HealthConnectPartBuilder.DEFAULT_MAX_PART_BYTES,
    /** Lines are written to the queue whenever this many NDJSON bytes are held in memory. */
    val maxBufferedBytes: Long = 2L * HealthConnectPartBuilder.DEFAULT_MAX_PART_BYTES,
    /** The prefix of every batch id. */
    val batchPrefix: String = "android",
    /** The zone of the local day of a record that carries no zone offset; null is the device's. */
    val zone: ZoneId? = null,
) {
    init {
        require(initialBackfill == null || !initialBackfill.isNegative) { "initialBackfill must not be negative" }
        require(!expiredTokenWindow.isNegative) { "expiredTokenWindow must not be negative" }
        require(maxPartBytes > 0) { "maxPartBytes must be positive" }
        require(maxBufferedBytes > 0) { "maxBufferedBytes must be positive" }
    }
}

/** What one [HealthConnectSync.sync] or [HealthConnectSync.flush] did. */
public data class SyncReport(
    /** The batch ids used, one per record type that had something to send. */
    val batchIds: List<String> = emptyList(),
    /** Parts the server stored or already had. */
    val partsUploaded: Int = 0,
    /** Of [partsUploaded], the parts the server already had. */
    val duplicateParts: Int = 0,
    /** Parts still in the queue on disk, waiting for the network or the server. */
    val partsPending: Int = 0,
    /** Parts the server refused for good (a 4xx that a retry cannot fix); they left the queue. */
    val partsDropped: Int = 0,
    /** Lines read and queued, by record type (`Steps`). Deletion lines are not counted here. */
    val linesByType: Map<String, Int> = emptyMap(),
    /** Deletions read and queued, by the record type they were reported for. */
    val deletionsByType: Map<String, Int> = emptyMap(),
    /** Records left out: no id, a value that is not a finite number, or a line too long. */
    val skippedRecords: Int = 0,
    /** Types not read because the user has not granted their read permission. */
    val typesWithoutPermission: Set<HealthConnectRecordType> = emptySet(),
    /** Types whose changes token had expired and that were read again over a time window. */
    val expiredTokenTypes: Set<HealthConnectRecordType> = emptySet(),
    /**
     * Why the upload stopped with parts still pending: an `IOException` when offline, an
     * [OhsApiException] for a 401, 403, 429 or 5xx. Null when the queue was emptied or is only
     * waiting for its retry time.
     */
    val uploadError: Exception? = null,
    /**
     * Types not read because this device's Health Connect does not offer them (skin temperature
     * and mindfulness need a recent version). The other types are read as usual.
     */
    val typesUnavailable: Set<HealthConnectRecordType> = emptySet(),
) {
    /** Lines read and queued, deletions excluded. */
    val linesQueued: Int get() = linesByType.values.sum()

    /** Deletions read and queued. */
    val deletionsQueued: Int get() = deletionsByType.values.sum()
}

/**
 * Reads Health Connect and uploads what changed since the last run to
 * `POST /v1/ingest/health-connect`. The counterpart of the Swift SDK's `HealthKitSync`.
 *
 * For each record type, the first sync reads a backfill window
 * ([HealthConnectSyncOptions.initialBackfill]); later syncs read the changes since the stored
 * changes token: the records added or edited become upload lines, grouped into parts by type
 * and local day, and the ids of the deleted records follow as `Deletion` lines at the end of
 * the run. A record deleted and then written again under the same id in one run is sent
 * without its deletion. A token that has expired is replaced, and the type read again over a
 * time window.
 *
 * Every part is written to the [queue] on disk before the token is saved, then uploaded in
 * order. A part that cannot be sent (no network, server down, token refused) stays in the
 * queue and is sent by a later [sync] or [flush], with a growing wait; nothing is read twice
 * and nothing is lost. The server keeps each record once, so a part sent twice is harmless.
 *
 * Build one with [create]. Calls are serialized: a sync started while another runs waits.
 * When the user signs out, call [forgetUser] and drop the instance: it belongs to that user,
 * and [sync] and [flush] throw [SignedOutException] from then on.
 */
public class HealthConnectSync(
    public val reader: HealthConnectReader,
    private val uploader: HealthConnectPartUploader,
    public val tokens: ChangesTokenStore,
    public val queue: UploadQueue,
    public val options: HealthConnectSyncOptions = HealthConnectSyncOptions(),
    private val now: () -> Instant = Instant::now,
) {
    /** A sync that uploads with [client], whose token provider returns a user token with the `upload` scope. */
    public constructor(
        reader: HealthConnectReader,
        client: OhsClient,
        tokens: ChangesTokenStore,
        queue: UploadQueue,
        options: HealthConnectSyncOptions = HealthConnectSyncOptions(),
    ) : this(reader, HealthConnectPartUploader(client::uploadHealthConnectPart), tokens, queue, options)

    init {
        // Fails here rather than at the first sync.
        AppleHealthPartBuilder.newBatchId(options.batchPrefix)
    }

    /** The user this instance was made for. */
    private val session: Long = Sessions.current()

    /** Whether [forgetUser] was called since this instance was made. */
    internal val isSignedOut: Boolean get() = !Sessions.isCurrent(session)

    /** How many parts wait in the queue on disk. */
    public val pendingParts: Int get() = queue.size

    /** The Health Connect permissions the user granted this app. */
    public suspend fun grantedPermissions(): Set<String> = reader.grantedPermissions()

    /**
     * Whether the user granted read access to every type of [types] that this device's Health
     * Connect offers: a type it lacks (see [SyncReport.typesUnavailable]) cannot be granted and
     * does not count.
     */
    public suspend fun hasPermissions(types: Set<HealthConnectRecordType> = allSupportedTypes): Boolean =
        grantedPermissions().containsAll(authorizationPermissions(types.filter { reader.isAvailable(it) }.toSet()))

    /**
     * Reads the changes of [types] and uploads them, then whatever was already waiting in the
     * queue. A type whose read permission is missing is skipped and listed in
     * [SyncReport.typesWithoutPermission]; one this Health Connect does not offer is skipped and
     * listed in [SyncReport.typesUnavailable].
     *
     * A failed upload does not throw: the parts stay queued and the report carries
     * [SyncReport.partsPending] and [SyncReport.uploadError]. A failed read does throw (a
     * `SecurityException` for a read in the background without the background permission, an
     * `IOException` or `RemoteException` when Health Connect is unreachable); what was read
     * before it is already queued.
     */
    public suspend fun sync(types: Set<HealthConnectRecordType> = allSupportedTypes): SyncReport = exclusive {
        val report = Report()
        val granted = reader.grantedPermissions()
        var readError: Exception? = null
        try {
            for (type in types.sortedBy { it.ordinal }) {
                if (!reader.isAvailable(type)) {
                    report.typesUnavailable += type
                    continue
                }
                if (type.readPermission !in granted) {
                    report.typesWithoutPermission += type
                    continue
                }
                syncType(type, report)
            }
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            readError = e
        }
        // What is queued goes up even when a type could not be read.
        drain(report, force = false)
        readError?.let { throw it }
        report.toReport(queue.size)
    }

    /**
     * Uploads the parts waiting in the queue, without reading Health Connect. With [force] the
     * retry wait of a part that failed before is ignored: use it when the user asks for a sync
     * or the network just came back.
     */
    public suspend fun flush(force: Boolean = false): SyncReport = exclusive {
        val report = Report()
        drain(report, force)
        report.toReport(queue.size)
    }

    /**
     * Forgets the changes token of [type]: the next sync reads its backfill window again (the
     * server keeps each record once). Parts already queued are kept.
     */
    public fun resetAnchor(type: HealthConnectRecordType) {
        tokens.setToken(type.wireName, null)
    }

    /**
     * Runs [block] alone, for the user this instance was made for. [forgetUser] cancels the
     * run, not the coroutine of the caller, who gets a [SignedOutException].
     */
    private suspend fun <T> exclusive(block: suspend () -> T): T {
        try {
            return coroutineScope {
                val run = coroutineContext.job
                if (!Sessions.enter(session, run)) throw SignedOutException()
                try {
                    mutex.withLock { withContext(InSync) { block() } }
                } finally {
                    Sessions.leave(run)
                }
            }
        } catch (e: Exception) {
            currentCoroutineContext().ensureActive()
            // Whatever the cut run failed with, this is why.
            throw if (isSignedOut) SignedOutException() else e
        }
    }

    /** In the context of everything a sync or a flush calls, under the lock. */
    private object InSync : AbstractCoroutineContextElement(InSyncKey)

    private object InSyncKey : CoroutineContext.Key<InSync>

    /**
     * Which user the runs of this process belong to. A sync keeps the number it was made
     * under, and [forgetUser] moves it on.
     */
    private object Sessions {
        private var number = 0L
        private var forgetting = 0
        private val runs = HashSet<Job>()

        fun current(): Long = synchronized(this) { number }

        fun isCurrent(session: Long): Boolean = synchronized(this) { forgetting == 0 && session == number }

        /** Records [run], which [begin] may cancel; false when [session] is over. */
        fun enter(session: Long, run: Job): Boolean = synchronized(this) { isCurrent(session) && runs.add(run) }

        fun leave(run: Job) {
            synchronized(this) { runs.remove(run) }
        }

        /** Ends the session: cancels every run, and lets none start before [end]. */
        fun begin() {
            val ended = synchronized(this) {
                number++
                forgetting++
                runs.toList()
            }
            ended.forEach { it.cancel() }
        }

        /** The next instances belong to the next user; those made since [begin] to nobody. */
        fun end() {
            synchronized(this) {
                number++
                forgetting--
            }
        }
    }

    // One type

    private suspend fun syncType(type: HealthConnectRecordType, report: Report) {
        val batch = AppleHealthPartBuilder.newBatchId(options.batchPrefix)
        val round = Round(type, HealthConnectPartBuilder(batch, options.maxPartBytes), report)
        var token: String = tokens.token(type.wireName) ?: run {
            // The token is taken first, so a record written while the window is read is not
            // missed: it comes back as a change, and the server keeps it once.
            val fresh = reader.changesToken(type)
            readWindow(round, options.initialBackfill)
            round.commit(fresh)
            return
        }
        while (true) {
            val page = reader.changes(token)
            if (page.tokenExpired) {
                val fresh = reader.changesToken(type)
                report.expiredTokenTypes += type
                readWindow(round, options.expiredTokenWindow)
                round.commit(fresh)
                return
            }
            for (record in page.upserted) round.add(record)
            for (id in page.deletedIds) round.addDeletion(id)
            token = page.nextToken
            if (!page.hasMore) {
                round.commit(token)
                return
            }
            if (round.builder.bufferedBytes >= options.maxBufferedBytes) {
                // The token moves only past deletions on disk; held ones are read again after a failure.
                if (round.holdsDeletions) round.flush() else round.commit(token)
            }
        }
    }

    /** Reads the records of the round's type from [window] ago; null is everything, zero nothing. */
    private suspend fun readWindow(round: Round, window: Duration?) {
        if (window != null && window.isZero) return
        val start = if (window == null) Instant.EPOCH else now().minus(window)
        var pageToken: String? = null
        do {
            val page = reader.read(round.type, start, pageToken)
            for (record in page.records) round.add(record)
            if (round.builder.bufferedBytes >= options.maxBufferedBytes) round.flush()
            pageToken = page.nextPageToken
        } while (!pageToken.isNullOrEmpty())
    }

    /** The lines of one type being read, on their way to the queue. */
    private inner class Round(val type: HealthConnectRecordType, val builder: HealthConnectPartBuilder, val report: Report) {
        private val zone = options.zone ?: ZoneId.systemDefault()

        /**
         * The ids deleted in this changes run, queued only at its end: Health Connect gives a
         * record deleted and inserted again its old id, and the server holds back a copy modified
         * before the deletion reached it, so the deletion of a record a later change writes
         * again must not be sent.
         */
        private val deletions = LinkedHashSet<String>()

        val holdsDeletions: Boolean get() = deletions.isNotEmpty()

        fun add(record: androidx.health.connect.client.records.Record) {
            deletions.remove(record.metadata.id)
            val line = HealthConnectLines.line(record)
            if (line == null || !builder.add(type.wireName, HealthConnectLines.day(record, zone), line)) {
                report.skippedRecords++
                return
            }
            report.linesByType.merge(type.wireName, 1, Int::plus)
        }

        fun addDeletion(recordId: String) {
            if (recordId.isNotEmpty()) deletions += recordId
        }

        /** Writes the lines held in memory to the queue. */
        suspend fun flush() {
            val parts = builder.drain()
            if (parts.isEmpty()) return
            withContext(Dispatchers.IO) { for (part in parts) queue.enqueue(part) }
            if (builder.batch !in report.batchIds) report.batchIds += builder.batch
        }

        /** Adds the deletions held, [flush], then saves [token]: everything read before it is now on disk. */
        suspend fun commit(token: String) {
            // A deletion has no time of its own: its part is dated today, like the Swift SDK's.
            val day = AppleHealthPartBuilder.localDay(now(), zone)
            for (recordId in deletions) builder.addDeletion(day, recordId)
            if (deletions.isNotEmpty()) report.deletionsByType.merge(type.wireName, deletions.size, Int::plus)
            deletions.clear()
            flush()
            tokens.setToken(type.wireName, token)
        }
    }

    // Upload

    private suspend fun drain(report: Report, force: Boolean) {
        while (true) {
            val queued = withContext(Dispatchers.IO) { queue.peek() } ?: return
            // The queue is in order, so a part that must wait holds back the ones after it.
            if (!force && queued.notBeforeMillis > now().toEpochMilli()) return
            val failure: Exception = try {
                val result = uploader.upload(queued.part)
                withContext(Dispatchers.IO) { queue.remove(queued) }
                report.partsUploaded++
                if (result.duplicate) report.duplicateParts++
                continue
            } catch (e: OhsApiException) {
                if (isPermanent(e.status)) {
                    // The same bytes would be refused again: keeping the part would block the queue.
                    withContext(Dispatchers.IO) { queue.remove(queued) }
                    report.partsDropped++
                    continue
                }
                e
            } catch (e: IOException) {
                e
            }
            withContext(Dispatchers.IO) { queue.markFailed(queued) }
            report.uploadError = failure
            return
        }
    }

    private class Report {
        val batchIds = ArrayList<String>()
        var partsUploaded = 0
        var duplicateParts = 0
        var partsDropped = 0
        val linesByType = LinkedHashMap<String, Int>()
        val deletionsByType = LinkedHashMap<String, Int>()
        var skippedRecords = 0
        val typesWithoutPermission = LinkedHashSet<HealthConnectRecordType>()
        val typesUnavailable = LinkedHashSet<HealthConnectRecordType>()
        val expiredTokenTypes = LinkedHashSet<HealthConnectRecordType>()
        var uploadError: Exception? = null

        fun toReport(pending: Int) = SyncReport(
            batchIds.toList(), partsUploaded, duplicateParts, pending, partsDropped, linesByType.toMap(),
            deletionsByType.toMap(), skippedRecords, typesWithoutPermission.toSet(), expiredTokenTypes.toSet(),
            uploadError, typesUnavailable.toSet(),
        )
    }

    public companion object {
        /** One Health Connect store per process, so one sync at a time whatever the instance. */
        private val mutex = Mutex()

        /** Every record type the server stores. Pass it, or a subset, to [sync] and the permission calls. */
        public val allSupportedTypes: Set<HealthConnectRecordType> = HealthConnectRecordType.entries.toSet()

        /**
         * The 22 record types the SDK read before the biomarker types were added. An app that
         * keeps passing this set keeps asking for the same permissions and sends the same types;
         * moving to [allSupportedTypes] asks the user for the new permissions once.
         */
        public val typesBeforeBiomarkers: Set<HealthConnectRecordType> = setOf(
            HealthConnectRecordType.STEPS,
            HealthConnectRecordType.HEART_RATE,
            HealthConnectRecordType.RESTING_HEART_RATE,
            HealthConnectRecordType.HEART_RATE_VARIABILITY_RMSSD,
            HealthConnectRecordType.OXYGEN_SATURATION,
            HealthConnectRecordType.RESPIRATORY_RATE,
            HealthConnectRecordType.BODY_TEMPERATURE,
            HealthConnectRecordType.BLOOD_PRESSURE,
            HealthConnectRecordType.BLOOD_GLUCOSE,
            HealthConnectRecordType.WEIGHT,
            HealthConnectRecordType.HEIGHT,
            HealthConnectRecordType.BODY_FAT,
            HealthConnectRecordType.ACTIVE_CALORIES_BURNED,
            HealthConnectRecordType.TOTAL_CALORIES_BURNED,
            HealthConnectRecordType.BASAL_METABOLIC_RATE,
            HealthConnectRecordType.DISTANCE,
            HealthConnectRecordType.SLEEP_SESSION,
            HealthConnectRecordType.EXERCISE_SESSION,
            HealthConnectRecordType.MENSTRUATION_FLOW,
            HealthConnectRecordType.INTERMENSTRUAL_BLEEDING,
            HealthConnectRecordType.NUTRITION,
            HealthConnectRecordType.HYDRATION,
        )

        /**
         * A 4xx that sending the same part again cannot fix: a malformed part (400), other
         * bytes under a key already taken (409), a part too large (413). 401 and 403 are not
         * in it (the token can be renewed, the connector turned back on), nor 408 and 429.
         */
        internal fun isPermanent(status: Int): Boolean =
            status in 400..499 && status != 401 && status != 403 && status != 408 && status != 429

        /** Whether Health Connect can be used on this device. Check it before anything else. */
        public fun availability(context: Context): HealthConnectAvailability =
            when (HealthConnectClient.getSdkStatus(context)) {
                HealthConnectClient.SDK_AVAILABLE -> HealthConnectAvailability.AVAILABLE
                HealthConnectClient.SDK_UNAVAILABLE_PROVIDER_UPDATE_REQUIRED -> HealthConnectAvailability.PROVIDER_UPDATE_REQUIRED
                else -> HealthConnectAvailability.UNAVAILABLE
            }

        /**
         * The permissions to ask the user for in order to sync [types]: one read permission per
         * type, plus the background read permission with [background] (needed by
         * [enableBackgroundDelivery]) and the history permission with [history] (data older
         * than 30 days before the first grant). Each must also be declared in the app's
         * manifest. The counterpart of the Swift SDK's `authorizationTypes(for:)`.
         */
        public fun authorizationPermissions(
            types: Set<HealthConnectRecordType> = allSupportedTypes,
            background: Boolean = false,
            history: Boolean = false,
        ): Set<String> {
            val permissions = LinkedHashSet<String>()
            for (type in types.sortedBy { it.ordinal }) permissions += type.readPermission
            if (background) permissions += HealthPermission.PERMISSION_READ_HEALTH_DATA_IN_BACKGROUND
            if (history) permissions += HealthPermission.PERMISSION_READ_HEALTH_DATA_HISTORY
            return permissions
        }

        /**
         * The contract that shows the Health Connect permission screen. Register it with
         * `registerForActivityResult`, launch it with [authorizationPermissions]; the result is
         * the set of permissions granted. The counterpart of `requestAuthorization(for:)`.
         */
        public fun requestAuthorizationContract(): ActivityResultContract<Set<String>, Set<String>> =
            PermissionController.createRequestPermissionResultContract()

        /** Whether this device's Health Connect can be read while the app is in the background. */
        public fun isBackgroundReadAvailable(context: Context): Boolean =
            feature(context, HealthConnectFeatures.FEATURE_READ_HEALTH_DATA_IN_BACKGROUND)

        /** Whether this device's Health Connect can give data older than 30 days before the first grant. */
        public fun isHistoryReadAvailable(context: Context): Boolean =
            feature(context, HealthConnectFeatures.FEATURE_READ_HEALTH_DATA_HISTORY)

        private fun feature(context: Context, feature: Int): Boolean =
            availability(context) == HealthConnectAvailability.AVAILABLE &&
                HealthConnectClient.getOrCreate(context).features.getFeatureStatus(feature) ==
                HealthConnectFeatures.FEATURE_STATUS_AVAILABLE

        /**
         * Builds the [HealthConnectSync] of a background run. Set it in `Application.onCreate`,
         * before WorkManager starts a worker: a background run happens in a process where no
         * activity has run. Return null when no user is signed in; the run is then skipped.
         * An `Application` that implements [HealthConnectSyncFactory] is found without it.
         */
        @Volatile
        @JvmStatic
        public var backgroundFactory: HealthConnectSyncFactory? = null

        /** Called after each background run with its report, or the error that stopped it. */
        @Volatile
        @JvmStatic
        public var onBackgroundSync: ((Result<SyncReport>) -> Unit)? = null

        /**
         * Like [onBackgroundSync], with the run the result belongs to: a listener that keeps
         * results looks at [BackgroundRun.isSignedOut] when it writes ([SignInGate.deliver]).
         */
        @Volatile
        @JvmStatic
        public var onBackgroundRun: ((BackgroundRun, Result<SyncReport>) -> Unit)? = null

        /**
         * Schedules a periodic WorkManager job that syncs [types] every [repeatInterval] (at
         * least 15 minutes, WorkManager's floor), when the network is up, across restarts of
         * the app and the phone. Call it once the permissions are granted; calling it again
         * updates the schedule. The counterpart of the Swift SDK's `enableBackgroundDelivery`:
         * Health Connect has no push, so the job polls the changes tokens.
         *
         * The job needs [backgroundFactory] (or an `Application` implementing
         * [HealthConnectSyncFactory]) to build the sync, and reads only when the user granted
         * `PERMISSION_READ_HEALTH_DATA_IN_BACKGROUND`; without it a run still uploads what
         * waits in the queue.
         */
        public fun enableBackgroundDelivery(
            context: Context,
            types: Set<HealthConnectRecordType> = allSupportedTypes,
            repeatInterval: Duration = Duration.ofHours(1),
            requireUnmeteredNetwork: Boolean = false,
        ) {
            HealthConnectSyncWorker.schedule(context, types, repeatInterval, requireUnmeteredNetwork)
        }

        /**
         * Cancels the job scheduled by [enableBackgroundDelivery]. Queued parts are kept: for a
         * sign-out call [forgetUser].
         */
        public fun stopObserving(context: Context) {
            HealthConnectSyncWorker.cancel(context)
        }

        /**
         * Forgets everything this library keeps for the user of this device. Call it when the
         * user signs out, before another one signs in: what was read for one user must never go
         * up under the token of the next.
         *
         * It cancels the job of [enableBackgroundDelivery], ends the [sync] or [flush] in
         * flight, waiting on the network or not, then deletes the upload queue and every changes
         * token, so the next user starts from the whole backfill window. When it returns, no
         * part read before can be queued or uploaded. It needs no credentials and no Health
         * Connect.
         *
         * Delete your own copy of the user token first, and store the next one only once this
         * has returned. Every [HealthConnectSync] made before is over ([SignedOutException]):
         * build another for the next user.
         *
         * Throws an `IOException` when something could not be deleted: the data of the user is
         * then still on the device, so call it again before anybody signs in. Once started it
         * runs to its end, even when the calling coroutine is cancelled.
         *
         * Do not call it from inside a sync, such as from the token provider of the client: it
         * waits for that sync to end. It throws an `IllegalStateException` there. Launch it in
         * a scope of your app, and do not wait for it in the token provider.
         *
         * WorkManager must be initialised before the call: an app that initialises it by hand
         * and has not done so yet keeps its scheduled job. It covers what [create] keeps
         * ([defaultDirectory]): an app that gave the constructor its own [ChangesTokenStore] or
         * [UploadQueue] clears them itself, after this has returned.
         */
        public suspend fun forgetUser(context: Context) {
            val app = context.applicationContext
            forgetUser(defaultDirectory(app)) { HealthConnectSyncWorker.cancelAndWait(app) }
        }

        /** [forgetUser] on the files of [directory], as [create] lays them out. */
        internal suspend fun forgetUser(directory: File, cancelJob: suspend () -> Unit) {
            checkNotInSync()
            // Never left half done: a sign-out often closes the screen whose scope called this.
            withContext(NonCancellable + Dispatchers.IO) {
                Sessions.begin()
                try {
                    // One step that fails does not keep the others from running.
                    val job = failureOf { cancelJob() }
                    // The run that was cancelled holds the lock until its last write is over.
                    val files = mutex.withLock {
                        listOf(failureOf { queueIn(directory).clear() }, failureOf { tokensIn(directory).clear() })
                    }
                    (files + job).firstNotNullOfOrNull { it }?.let { throw it }
                } finally {
                    Sessions.end()
                }
            }
        }

        /** Throws when the caller runs inside a sync: what it is about to do waits for that sync to end. */
        internal suspend fun checkNotInSync() {
            check(currentCoroutineContext()[InSyncKey] == null) { "called from inside a sync, which this call waits for" }
        }

        internal fun currentSession(): Long = Sessions.current()

        internal fun isCurrentSession(session: Long): Boolean = Sessions.isCurrent(session)

        private inline fun failureOf(step: () -> Unit): Exception? = try {
            step()
            null
        } catch (e: Exception) {
            e
        }

        private fun queueIn(directory: File) = UploadQueue(File(directory, "queue"))

        private fun tokensIn(directory: File) = FileChangesTokenStore(File(directory, "tokens.json"))

        /** The directory [create] keeps its changes tokens and upload queue in. */
        public fun defaultDirectory(context: Context): File = File(context.filesDir, "open-health-sync/health-connect")

        /**
         * A sync on this device's Health Connect, with its changes tokens and upload queue in
         * the app's private files ([defaultDirectory]). [client] holds a user token with the
         * `upload` scope. Throws `IllegalStateException` when [availability] is not
         * [HealthConnectAvailability.AVAILABLE].
         */
        public fun create(
            context: Context,
            client: OhsClient,
            options: HealthConnectSyncOptions = HealthConnectSyncOptions(),
        ): HealthConnectSync {
            val app = context.applicationContext
            check(availability(app) == HealthConnectAvailability.AVAILABLE) { "Health Connect is not available on this device" }
            val dir = defaultDirectory(app)
            return HealthConnectSync(
                reader = ClientHealthConnectReader(HealthConnectClient.getOrCreate(app)),
                client = client,
                tokens = tokensIn(dir),
                queue = queueIn(dir),
                options = options,
            )
        }
    }
}
