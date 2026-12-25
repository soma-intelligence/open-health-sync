// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.sdk.healthconnect

import androidx.health.connect.client.records.StepsRecord
import java.io.File
import java.io.IOException
import java.time.Instant
import java.time.ZoneOffset
import java.util.Collections
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertNull
import kotlin.test.assertTrue
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Deferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.supervisorScope
import kotlinx.coroutines.withTimeout
import org.openhealthsync.sdk.HealthConnectPart
import org.openhealthsync.sdk.HttpResponse
import org.openhealthsync.sdk.HttpTransport
import org.openhealthsync.sdk.OhsClient
import org.openhealthsync.sdk.UploadResult

private val STEPS = HealthConnectRecordType.STEPS
private val NOW: Instant = Instant.parse("2026-03-10T12:00:00Z")

private fun steps(id: String): StepsRecord {
    val at = Instant.parse("2026-03-02T08:00:00Z")
    return StepsRecord(at, ZoneOffset.UTC, at.plusSeconds(3600), ZoneOffset.UTC, 100, meta(id, "com.example.app"))
}

private fun part(n: Int) =
    HealthConnectPart("Steps", "2026-03-02", "android-abc", n, "body-$n".toByteArray(), lines = 1)

/** Health Connect with one record in every window. */
internal open class OneRecordReader : HealthConnectReader {
    val windowReads: MutableList<HealthConnectRecordType> = Collections.synchronizedList(mutableListOf())

    override suspend fun isAvailable(type: HealthConnectRecordType): Boolean = true

    override suspend fun grantedPermissions(): Set<String> = HealthConnectSync.authorizationPermissions()

    override suspend fun changesToken(type: HealthConnectRecordType): String = "fresh"

    override suspend fun changes(token: String): HealthConnectChanges =
        HealthConnectChanges(emptyList(), emptyList(), token, hasMore = false)

    override suspend fun read(type: HealthConnectRecordType, start: Instant, pageToken: String?): HealthConnectPage {
        windowReads += type
        return HealthConnectPage(listOf(steps("st-1")), null)
    }
}

/** One phone: the directory the SDK keeps, as [HealthConnectSync.create] lays it out. */
private class Phone {
    val dir = tempDir("forget")
    val reader = OneRecordReader()
    val queue get() = UploadQueue(File(dir, "queue"))
    val tokens get() = FileChangesTokenStore(File(dir, "tokens.json"))

    fun sync(reader: HealthConnectReader = this.reader, uploader: HealthConnectPartUploader) =
        HealthConnectSync(reader, uploader, tokens, queue) { NOW }

    suspend fun forget() = HealthConnectSync.forgetUser(dir) {}
}

private val refuse = HealthConnectPartUploader { throw IOException("offline") }

/** Real time on purpose: what is tested is that sign-out does not wait for a network. */
private fun phoneTest(block: suspend (Phone) -> Unit) = runBlocking { withTimeout(30_000) { block(Phone()) } }

class ForgetUserTest {
    @Test
    fun theQueueAndEveryTokenAreGoneWithoutAnyCredentials() = phoneTest { phone ->
        repeat(3) { phone.queue.enqueue(part(it)) }
        for (type in HealthConnectSync.allSupportedTypes) phone.tokens.setToken(type.wireName, "old")
        File(phone.dir, "queue/0000000000000000009.gz").writeText("a body whose meta file was never written")
        File(phone.dir, "tokens.json.tmp").writeText("{")
        var cancelled = 0

        HealthConnectSync.forgetUser(phone.dir) { cancelled++ }

        assertEquals(1, cancelled)
        assertEquals(emptyList(), phone.dir.walk().filter { it.isFile }.toList())
        for (type in HealthConnectSync.allSupportedTypes) assertNull(phone.tokens.token(type.wireName))

        // Nothing kept at all is fine too.
        phone.forget()
        HealthConnectSync.forgetUser(File(phone.dir, "never-made")) {}
    }

    @Test
    fun theNextPersonStartsFromAFullBackfill() = phoneTest { phone ->
        val first = phone.sync(uploader = refuse)
        assertEquals(1, first.sync(setOf(STEPS)).partsPending)
        assertEquals("fresh", phone.tokens.token("Steps"))
        phone.reader.windowReads.clear()

        phone.forget()

        val uploaded = mutableListOf<HealthConnectPart>()
        val report = phone.sync { uploaded += it; UploadResult("k", false) }.sync(setOf(STEPS))
        assertEquals(listOf(STEPS), phone.reader.windowReads)
        assertEquals(1, report.partsUploaded, "only what was read for the second person")
        assertEquals(1, uploaded.size)
    }

    @Test
    fun aSyncInFlightSendsNothingUnderTheTokenStoredLater() = phoneTest { phone ->
        repeat(3) { phone.queue.enqueue(part(it)) }
        var token: String? = "ohs_ut_first"
        val sent = Collections.synchronizedList(mutableListOf<String>())
        val sending = CompletableDeferred<Unit>()
        // The network hangs on the first part.
        val transport = HttpTransport { request ->
            sent += request.headers.getValue("Authorization")
            sending.complete(Unit)
            Thread.sleep(60_000)
            HttpResponse(200, emptyMap(), """{"key":"k","duplicate":false}""".toByteArray())
        }
        val client = OhsClient("https://ohs.example.org", { token ?: throw IOException("no token") }, transport)
        val sync = phone.sync(uploader = client::uploadHealthConnectPart)
        supervisorScope {
            val running = async(Dispatchers.Default) { sync.sync(setOf(STEPS)) }
            sending.await()
            // The order of the callers: the credentials first, then forgetUser.
            token = null
            withTimeout(5_000) { phone.forget() }
            token = "ohs_ut_second"
            assertSignedOut(running)
        }
        assertEquals(0, phone.queue.size)
        assertNull(phone.tokens.token("Steps"))
        assertFailsWith<SignedOutException> { sync.flush(force = true) }
        assertEquals(listOf("Bearer ohs_ut_first"), sent.toList())
    }

    @Test
    fun signOutDoesNotWaitForTheRetryOfAnUpload() = phoneTest { phone ->
        phone.queue.enqueue(part(0))
        val answered = CompletableDeferred<Unit>()
        val transport = HttpTransport {
            answered.complete(Unit)
            HttpResponse(503, mapOf("retry-after" to "3600"), ByteArray(0))
        }
        val client = OhsClient("https://ohs.example.org", "ohs_ut_first", transport)
        supervisorScope {
            val running = async(Dispatchers.Default) { phone.sync(uploader = client::uploadHealthConnectPart).flush() }
            answered.await()
            withTimeout(5_000) { phone.forget() }
            assertSignedOut(running)
        }
        assertEquals(0, phone.queue.size)
    }

    @Test
    fun aReadInFlightQueuesNothing() = phoneTest { phone ->
        val reading = CompletableDeferred<Unit>()
        val slow = object : OneRecordReader() {
            override suspend fun read(type: HealthConnectRecordType, start: Instant, pageToken: String?): HealthConnectPage {
                if (pageToken == null) return HealthConnectPage(listOf(steps("st-1")), "1")
                reading.complete(Unit)
                awaitCancellation()
            }
        }
        supervisorScope {
            val running = async(Dispatchers.Default) { phone.sync(slow, refuse).sync(setOf(STEPS)) }
            reading.await()
            phone.forget()
            assertSignedOut(running)
        }
        assertEquals(0, phone.queue.size)
        assertNull(phone.tokens.token("Steps"))
    }

    @Test
    fun aSyncWaitingForItsTurnIsDroppedToo() = phoneTest { phone ->
        val uploading = CompletableDeferred<Unit>()
        val stuck = HealthConnectPartUploader { uploading.complete(Unit); awaitCancellation() }
        phone.queue.enqueue(part(0))
        val calls = Collections.synchronizedList(mutableListOf<HealthConnectPart>())
        supervisorScope {
            val running = async(Dispatchers.Default) { phone.sync(uploader = stuck).flush() }
            uploading.await()
            val waiting = async(Dispatchers.Default) { phone.sync { calls += it; UploadResult("k", false) }.sync(setOf(STEPS)) }
            delay(200)
            phone.forget()
            assertSignedOut(running)
            assertSignedOut(waiting)
        }
        assertTrue(calls.isEmpty())
        assertTrue(phone.reader.windowReads.isEmpty())
    }

    @Test
    fun aSyncMadeWhileForgettingDoesNotRun() = phoneTest { phone ->
        phone.queue.enqueue(part(0))
        lateinit var early: HealthConnectSync
        HealthConnectSync.forgetUser(phone.dir) {
            early = phone.sync { UploadResult("k", false) }
            assertFailsWith<SignedOutException> { early.flush() }
        }
        assertFailsWith<SignedOutException> { early.flush() }
        assertEquals(SyncReport(), phone.sync { UploadResult("k", false) }.flush())
    }

    @Test
    fun cancellingTheCallerIsStillACancellation() = phoneTest { phone ->
        phone.queue.enqueue(part(0))
        val uploading = CompletableDeferred<Unit>()
        supervisorScope {
            val running = async(Dispatchers.Default) {
                phone.sync { uploading.complete(Unit); awaitCancellation() }.flush()
            }
            uploading.await()
            running.cancel()
            assertFailsWith<CancellationException> { running.await() }
        }
        assertEquals(1, phone.queue.size, "an ordinary cancellation keeps the queue")
    }

    @Test
    fun filesThatCannotBeDeletedAreAnError() = phoneTest { phone ->
        // A directory that is not empty cannot be deleted like a file, whoever runs the test.
        phone.queue.enqueue(part(0))
        File(phone.dir, "queue/stuck/child").mkdirs()
        phone.tokens.setToken("Steps", "old")
        assertFailsWith<IOException> { phone.forget() }
        assertEquals(0, phone.queue.size, "what can be deleted is")
        assertNull(phone.tokens.token("Steps"), "the tokens go even when the queue does not")

        File(phone.dir, "queue/stuck").deleteRecursively()
        phone.forget()

        File(phone.dir, "tokens.json/child").mkdirs()
        phone.queue.enqueue(part(1))
        assertFailsWith<IOException> { phone.forget() }
        assertEquals(0, phone.queue.size)
    }

    @Test
    fun aJobThatCannotBeCancelledIsAnErrorButTheDataGoes() = phoneTest { phone ->
        phone.queue.enqueue(part(0))
        phone.tokens.setToken("Steps", "old")
        assertFailsWith<IllegalStateException> { HealthConnectSync.forgetUser(phone.dir) { error("no job store") } }
        assertEquals(0, phone.queue.size)
        assertNull(phone.tokens.token("Steps"))
    }

    @Test
    fun aTokenStoreMadeBeforeDoesNotBringTheTokensBack() = phoneTest { phone ->
        val store = phone.tokens
        store.setToken("Steps", "old")
        store.setToken("Weight", "old")
        phone.forget()
        assertNull(store.token("Steps"))
        store.setToken("Weight", null)
        assertNull(phone.tokens.token("Steps"))
    }

    @Test
    fun forgettingFromInsideASyncFailsInsteadOfWaitingForItself() = phoneTest { phone ->
        phone.queue.enqueue(part(0))
        var refused: Throwable? = null
        val client = OhsClient("https://ohs.example.org", {
            refused = runCatching { phone.forget() }.exceptionOrNull()
            "ohs_ut_first"
        }, HttpTransport { HttpResponse(200, emptyMap(), """{"key":"k","duplicate":false}""".toByteArray()) })
        val report = phone.sync(uploader = client::uploadHealthConnectPart).flush()
        assertTrue(refused is IllegalStateException)
        assertEquals(1, report.partsUploaded, "the refused call changed nothing")
        phone.forget()
    }

    private suspend fun assertSignedOut(run: Deferred<SyncReport>) {
        assertFailsWith<SignedOutException> { run.await() }
    }
}
