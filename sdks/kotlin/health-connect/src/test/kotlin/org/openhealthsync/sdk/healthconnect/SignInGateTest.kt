// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.sdk.healthconnect

import java.io.File
import java.io.IOException
import java.util.Collections
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import kotlin.test.AfterTest
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.cancel
import kotlinx.coroutines.joinAll
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.openhealthsync.sdk.HealthConnectPart
import org.openhealthsync.sdk.HttpResponse
import org.openhealthsync.sdk.HttpTransport
import org.openhealthsync.sdk.OhsClient

private const val URL = "https://ohs.example.org"

/** The preferences of a plugin, with the last background result beside the credentials. */
private class FakeStore(val log: MutableList<String>) : SignInStore {
    @Volatile
    override var baseUrl: String? = null

    @Volatile
    var savedToken: String? = null

    @Volatile
    var lastResult: String? = null
    var clearFails = false

    override fun token(): String? = savedToken

    override fun save(baseUrl: String, token: String) {
        log += "save $token"
        this.baseUrl = baseUrl
        savedToken = token
    }

    override fun clear() {
        log += "clear"
        baseUrl = null
        savedToken = null
        lastResult = null
        if (clearFails) throw IOException("disk")
    }
}

private class Plugin {
    val log: MutableList<String> = Collections.synchronizedList(mutableListOf())
    val store = FakeStore(log)
    val dir = tempDir("gate")

    /** What the deletion of the SDK's files waits for, and what it fails with. */
    var hold: CompletableDeferred<Unit>? = null
    var failure: Exception? = null
    var forgetting = CompletableDeferred<Unit>()

    val gate = SignInGate(store) {
        log += "forget"
        HealthConnectSync.forgetUser(dir) {
            forgetting.complete(Unit)
            // Bounded, or a failed assertion would leave the test waiting: nothing cancels a sign-out.
            withTimeout(10_000) { hold?.await() }
        }
        failure?.let { throw it }
    }

    /** Signed in as the first person, with nothing in the log. */
    suspend fun signedIn() = apply {
        gate.signIn(URL, "first")
        log.clear()
        forgetting = CompletableDeferred()
    }
}

private fun gateTest(block: suspend CoroutineScope.(Plugin) -> Unit) = runBlocking {
    withTimeout(20_000) { block(Plugin()) }
}

class SignInGateTest {
    @AfterTest
    fun noListener() {
        HealthConnectSync.onBackgroundSync = null
        HealthConnectSync.onBackgroundRun = null
    }

    @Test
    fun aSignOutWhoseCallerGoesAwayWhileItWaitsStillHappens() = gateTest { p ->
        p.signedIn()
        val hold = CompletableDeferred<Unit>()
        // Something else holds the gate.
        val busy = launch(Dispatchers.Default) { p.gate.inOrder { p.forgetting.complete(Unit); hold.await() } }
        p.forgetting.await()
        val engine = CoroutineScope(Job() + Dispatchers.Default)
        val signOut = engine.launch(start = CoroutineStart.UNDISPATCHED) { p.gate.signOut() }
        engine.cancel()
        hold.complete(Unit)
        joinAll(busy, signOut)
        assertEquals(listOf("clear", "forget"), p.log.toList())
        assertNull(p.store.baseUrl)
    }

    @Test
    fun aSignOutCalledOnAScopeAlreadyGoneStillHappens() = gateTest { p ->
        p.signedIn()
        val engine = CoroutineScope(Job() + Dispatchers.Default)
        engine.cancel()
        engine.launch(start = CoroutineStart.UNDISPATCHED) { p.gate.signOut() }.join()
        assertEquals(listOf("clear", "forget"), p.log.toList())
    }

    @Test
    fun aSignInCalledDuringASignOutWaitsForItsEnd() = gateTest { p ->
        p.signedIn()
        val hold = CompletableDeferred<Unit>()
        p.hold = hold
        val out = launch(start = CoroutineStart.UNDISPATCHED) { p.gate.signOut() }
        val next = launch(start = CoroutineStart.UNDISPATCHED) { p.gate.signIn(URL, "second") }
        p.forgetting.await()
        assertEquals(listOf("clear", "forget"), p.log.toList())
        hold.complete(Unit)
        joinAll(out, next)
        assertEquals("save second", p.log.last())
        assertEquals("second", p.store.token())
    }

    @Test
    fun aRenewedTokenKeepsTheQueue() = gateTest { p ->
        p.signedIn()
        val session = assertNotNull(p.gate.withSession { it })
        p.gate.signIn(URL, "renewed")
        assertEquals(listOf("save renewed"), p.log.toList())
        assertEquals("renewed", session.token())
    }

    @Test
    fun whatIsLeftIsDeletedBeforeTheNextSignIn() = gateTest { p ->
        // No credentials, but the result of somebody.
        p.store.lastResult = "old"
        p.gate.signIn(URL, "second")
        assertEquals(listOf("clear", "forget", "save second"), p.log.toList())
        assertNull(p.store.lastResult)

        // A base URL whose token cannot be read any more.
        p.log.clear()
        p.store.savedToken = null
        p.store.lastResult = "old"
        p.gate.signIn(URL, "third")
        assertEquals(listOf("clear", "forget", "save third"), p.log.toList())
        assertNull(p.store.lastResult)
    }

    @Test
    fun nobodySignsInWhileSomethingIsLeft() = gateTest { p ->
        p.signedIn()
        p.failure = IOException("a file stays")
        assertFailsWith<SignOutFailedException> { p.gate.signOut() }
        assertFailsWith<SignOutFailedException> { p.gate.signIn(URL, "second") }
        assertNull(p.store.token())
        p.failure = null
        p.gate.signIn(URL, "second")
        assertEquals("second", p.store.token())
    }

    @Test
    fun everyFailureIsASignOutFailureExceptACancellation() = gateTest { p ->
        p.failure = IllegalStateException("no job store")
        assertFailsWith<SignOutFailedException> { p.gate.signOut() }
        p.failure = CancellationException("stopped")
        assertFailsWith<CancellationException> { p.gate.signOut() }

        // The credentials that stay do not keep the health data from going.
        p.failure = null
        p.store.clearFails = true
        p.log.clear()
        assertFailsWith<SignOutFailedException> { p.gate.signOut() }
        assertEquals(listOf("clear", "forget"), p.log.toList())
    }

    @Test
    fun aSessionNeverReadsTheTokenOfTheNextPerson() = gateTest { p ->
        assertNull(p.gate.withSession { it }, "nobody is signed in")
        p.signedIn()
        val session = assertNotNull(p.gate.withSession { it })
        assertEquals(URL, session.baseUrl)
        assertEquals("first", session.token())
        p.gate.signOut()
        p.gate.signIn(URL, "second")
        assertNull(session.token())
        // Signed out while the sync was being built.
        assertNull(p.gate.withSession { runBlocking { p.gate.signOut() }; "sync" })
    }

    @Test
    fun aBackgroundResultIsForThePersonOfItsRunOnly() = gateTest { p ->
        p.signedIn()
        val run = BackgroundRun()
        p.gate.deliver(run) { p.store.lastResult = "first" }
        assertEquals("first", p.store.lastResult)

        // It ends during the sign-out, before the SDK has begun its own part or after.
        val hold = CompletableDeferred<Unit>()
        p.hold = hold
        val out = launch(Dispatchers.Default) { p.gate.signOut() }
        p.forgetting.await()
        p.gate.deliver(run) { p.store.lastResult = "first" }
        assertNull(p.store.lastResult)
        hold.complete(Unit)
        out.join()

        // And after the next person has signed in.
        p.gate.signIn(URL, "second")
        p.gate.deliver(run) { p.store.lastResult = "first" }
        assertNull(p.store.lastResult)
        p.gate.deliver(BackgroundRun()) { p.store.lastResult = "second" }
        assertEquals("second", p.store.lastResult)
    }

    @Test
    fun aResultIsRefusedAsSoonAsTheCredentialsAreGone() = gateTest { p ->
        // Between the credentials and the SDK's own part, which has not begun here.
        val store = FakeStore(p.log)
        val run = BackgroundRun()
        lateinit var gate: SignInGate
        gate = SignInGate(store) { gate.deliver(run) { store.lastResult = "first" } }
        gate.signOut()
        assertFalse(run.isSignedOut)
        assertNull(store.lastResult)
    }

    @Test
    fun aResultBeingWrittenIsDeletedByTheSignOut() = gateTest { p ->
        p.signedIn()
        val writing = CountDownLatch(1)
        val go = CountDownLatch(1)
        val writer = thread {
            p.gate.deliver(BackgroundRun()) {
                writing.countDown()
                go.await(10, TimeUnit.SECONDS)
                p.store.lastResult = "first"
            }
        }
        writing.await(10, TimeUnit.SECONDS)
        val out = launch(Dispatchers.Default) { p.gate.signOut() }
        Thread.sleep(200)
        assertTrue(p.log.isEmpty(), "the sign-out waits for the write")
        go.countDown()
        out.join()
        writer.join()
        assertNull(p.store.lastResult)
    }

    @Test
    fun aSignInFromInsideASyncIsRefusedAtOnce() = gateTest { p ->
        p.refusedInsideAFlush { p.gate.signIn(URL, "second") }
    }

    @Test
    fun aSignOutFromInsideASyncIsRefusedAtOnce() = gateTest { p ->
        p.refusedInsideAFlush { p.gate.signOut() }
    }

    /** Runs [call] in the token provider of a flush: it must fail there and change nothing. */
    private suspend fun Plugin.refusedInsideAFlush(call: suspend () -> Unit) {
        signedIn()
        val queue = UploadQueue(File(dir, "queue"))
        queue.enqueue(HealthConnectPart("Steps", "2026-03-02", "android-abc", 0, "body".toByteArray(), lines = 1))
        var refused: Throwable? = null
        val client = OhsClient(URL, {
            refused = runCatching { call() }.exceptionOrNull()
            "first"
        }, HttpTransport { HttpResponse(200, emptyMap(), """{"key":"k","duplicate":false}""".toByteArray()) })
        val report = HealthConnectSync(OneRecordReader(), client, InMemoryChangesTokenStore(), queue).flush()
        assertTrue(refused is IllegalStateException, "got $refused")
        assertTrue(log.isEmpty(), "the store was touched: $log")
        assertEquals("first", store.token())
        assertEquals(1, report.partsUploaded)
    }

    @Test
    fun theWorkerReportsNothingForARunThatIsOver() = gateTest { p ->
        val reports = mutableListOf<Result<SyncReport>>()
        val runs = mutableListOf<BackgroundRun>()
        HealthConnectSync.onBackgroundSync = { reports += it }
        HealthConnectSync.onBackgroundRun = { run, _ -> runs += run }
        val run = BackgroundRun()
        val outcomes = listOf(Result.success(SyncReport()), Result.failure(SecurityException()), Result.failure(IOException()))
        outcomes.forEach { HealthConnectSyncWorker.notify(run, it) }
        assertEquals(outcomes, reports)
        assertEquals(3, runs.size)
        HealthConnectSync.forgetUser(p.dir) {}
        outcomes.forEach { HealthConnectSyncWorker.notify(run, it) }
        assertEquals(3, reports.size)
        assertEquals(3, runs.size)
    }
}
