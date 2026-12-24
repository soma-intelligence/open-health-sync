// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.flutter.health

import android.content.Context
import android.os.Handler
import android.os.Looper
import io.flutter.plugin.common.EventChannel
import java.io.File
import java.io.IOException
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.withContext
import org.openhealthsync.sdk.OhsApiException
import org.openhealthsync.sdk.OhsClient
import org.openhealthsync.sdk.healthconnect.HealthConnectAvailability
import org.openhealthsync.sdk.healthconnect.HealthConnectSync
import org.openhealthsync.sdk.healthconnect.HealthConnectSyncFactory
import org.openhealthsync.sdk.healthconnect.SignedOutException
import org.openhealthsync.sdk.healthconnect.SyncReport
import org.openhealthsync.sdk.healthconnect.UploadQueue

/** An error the Dart side gets as a `HealthSyncException` with this [code]. */
internal class BridgeException(val code: String, message: String) : Exception(message)

/** No user token is stored. An `IOException`, so the SDK keeps the part queued. */
internal class MissingTokenException : IOException("no upload token is stored")

/**
 * What the plugin does with the Kotlin SDK outside of the channel itself: building the sync
 * from the stored credentials, turning its reports into channel values, and passing the
 * results of background runs to the Dart side.
 */
internal object HealthSyncBridge {
    private const val USER_AGENT = "open-health-sync-flutter/0.1.0 (android)"

    /** How many background results are kept while the Dart side does not listen. */
    private const val MAX_BUFFERED = 20

    private val main = Handler(Looper.getMainLooper())

    /**
     * Held while the credentials change, so that a `setCredentials` called during a
     * `clearCredentials` waits for its end. It is fair: calls are served in their order.
     */
    val credentialsLock = Mutex()

    /** Goes up at each sign out: a client or a result of an earlier session is of no use. */
    private val session = AtomicInteger()

    // The two below are only touched on the main thread.
    private var sink: EventChannel.EventSink? = null
    private val buffered = ArrayDeque<Map<String, Any?>>()

    /** Tells the Kotlin SDK how a background run builds its sync and where its result goes. */
    fun install() {
        HealthConnectSync.backgroundFactory = HealthConnectSyncFactory { context -> createSync(context) }
        HealthConnectSync.onBackgroundSync = { result -> publish(resultMap(result)) }
    }

    fun availabilityName(context: Context): String = when (HealthConnectSync.availability(context)) {
        HealthConnectAvailability.AVAILABLE -> "available"
        HealthConnectAvailability.PROVIDER_UPDATE_REQUIRED -> "updateRequired"
        HealthConnectAvailability.UNAVAILABLE -> "unavailable"
    }

    /** The sync of this device with the stored credentials; null when there are none or no Health Connect. */
    fun createSync(context: Context): HealthConnectSync? {
        val mine = session.get()
        val store = CredentialStore(context)
        val baseUrl = store.baseUrl ?: return null
        if (store.token() == null) return null
        if (HealthConnectSync.availability(context) != HealthConnectAvailability.AVAILABLE) return null
        // The token is read again before each request, so a renewed token is used at once. After
        // a sign out it is never read: the one stored then belongs to somebody else.
        val client = OhsClient(
            baseUrl = baseUrl,
            tokenProvider = {
                val token = store.token()
                if (token == null || session.get() != mine) throw MissingTokenException()
                token
            },
            userAgent = USER_AGENT,
        )
        val sync = HealthConnectSync.create(context, client)
        return if (session.get() == mine) sync else null
    }

    /** Stores the credentials. Call it with [credentialsLock] held. */
    suspend fun saveCredentials(context: Context, baseUrl: String, token: String) {
        val store = CredentialStore(context)
        // Nobody is signed in, yet something may be left: a sign out that failed or was killed
        // half way, or one made by a version that kept the queue.
        if (store.baseUrl == null) forgetUser(context)
        store.save(baseUrl, token)
    }

    /**
     * Signs the user out: the credentials go first, so an upload in flight stops at its next
     * part, then everything the SDK keeps, then the background results nobody has read. Call
     * it with [credentialsLock] held. Throws when something could not be deleted.
     */
    suspend fun clearCredentials(context: Context) {
        withContext(NonCancellable) {
            session.incrementAndGet()
            try {
                CredentialStore(context).clear()
            } catch (_: IOException) {
                throw BridgeException("storage_error", "the credentials could not be deleted")
            } finally {
                try {
                    forgetUser(context)
                } finally {
                    withContext(Dispatchers.Main) { buffered.clear() }
                }
            }
        }
    }

    private suspend fun forgetUser(context: Context) {
        try {
            HealthConnectSync.forgetUser(context)
        } catch (_: IOException) {
            throw BridgeException("storage_error", "the health data kept for the last user could not be deleted")
        }
    }

    /** [createSync], or the error that says what is missing. */
    fun requireSync(context: Context): HealthConnectSync {
        if (HealthConnectSync.availability(context) != HealthConnectAvailability.AVAILABLE) {
            throw BridgeException("unavailable", "Health Connect is not available on this device")
        }
        return createSync(context) ?: throw BridgeException("not_configured", "call setCredentials first")
    }

    /** How many parts wait in the SDK's queue on disk. Needs no credentials. */
    fun pendingParts(context: Context): Int =
        UploadQueue(File(HealthConnectSync.defaultDirectory(context.applicationContext), "queue")).size

    fun reportMap(report: SyncReport): Map<String, Any?> = mapOf(
        "batchIds" to report.batchIds,
        "partsUploaded" to report.partsUploaded,
        "duplicateParts" to report.duplicateParts,
        "partsPending" to report.partsPending,
        "partsDropped" to report.partsDropped,
        "linesByType" to report.linesByType,
        "deletionsByType" to report.deletionsByType,
        "deletionsPendingByType" to emptyMap<String, Int>(),
        "skippedRecords" to report.skippedRecords,
        "typesWithoutPermission" to report.typesWithoutPermission.map { it.wireName },
        "expiredTokenTypes" to report.expiredTokenTypes.map { it.wireName },
        "typesUnavailable" to report.typesUnavailable.map { it.wireName },
        "uploadError" to report.uploadError?.let(::errorMap),
    )

    /** An error as the Dart side reads it. The text is the SDK's or the platform's, never a token or a record. */
    fun errorMap(error: Throwable): Map<String, Any?> = when (error) {
        is BridgeException -> mapOf("code" to error.code, "message" to error.message)
        is MissingTokenException -> mapOf("code" to "not_configured", "message" to error.message)
        is SignedOutException -> mapOf("code" to "not_configured", "message" to "the credentials were cleared")
        is OhsApiException -> mapOf(
            "code" to "api_error",
            "message" to error.message,
            "status" to error.status,
            "requestId" to error.requestId,
        )
        is SecurityException -> mapOf("code" to "permission_denied", "message" to error.message)
        is IOException -> mapOf("code" to "network_error", "message" to (error.message ?: error.javaClass.simpleName))
        is IllegalArgumentException -> mapOf("code" to "invalid_argument", "message" to error.message)
        else -> mapOf("code" to "health_store_error", "message" to (error.message ?: error.javaClass.simpleName))
    }

    private fun resultMap(result: Result<SyncReport>): Map<String, Any?> {
        val at = System.currentTimeMillis()
        return result.fold(
            onSuccess = { mapOf("at" to at, "report" to reportMap(it)) },
            onFailure = { mapOf("at" to at, "error" to errorMap(it)) },
        )
    }

    /** Sends [event] to the Dart side, or keeps it until it listens. */
    private fun publish(event: Map<String, Any?>) {
        val mine = session.get()
        main.post {
            if (session.get() != mine) return@post
            val current = sink
            if (current != null) {
                current.success(event)
            } else {
                buffered.addLast(event)
                while (buffered.size > MAX_BUFFERED) buffered.removeFirst()
            }
        }
    }

    /** The Dart side listens: it gets what was kept, then every new result. Main thread. */
    fun attach(events: EventChannel.EventSink) {
        sink = events
        while (buffered.isNotEmpty()) events.success(buffered.removeFirst())
    }

    /** The Dart side stopped listening. Main thread. */
    fun detach() {
        sink = null
    }
}
