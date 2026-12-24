// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.sdk

import java.net.InetAddress
import java.net.ServerSocket
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import kotlin.test.Test
import kotlin.test.assertTrue
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout

/** A cancelled call must end its request, not wait for the network. In real time: sockets do not follow a test clock. */
class CancellationTest {
    private val part = HealthConnectPart("Steps", "2026-03-02", "android-abc", 0, "body".toByteArray(), lines = 1)

    @Test
    fun cancellingAnUploadClosesItsConnection() = runBlocking {
        ServerSocket(0, 1, InetAddress.getLoopbackAddress()).use { server ->
            val received = CompletableDeferred<Unit>()
            val closed = CountDownLatch(1)
            // Reads the request, never answers, and sees when the client hangs up.
            thread(isDaemon = true) {
                server.accept().use { socket ->
                    val buffer = ByteArray(4096)
                    val input = socket.getInputStream()
                    try {
                        var text = ""
                        while (!text.endsWith("body")) {
                            text += String(buffer, 0, input.read(buffer).coerceAtLeast(0), Charsets.ISO_8859_1)
                        }
                        received.complete(Unit)
                        while (input.read(buffer) >= 0) Unit
                    } catch (_: java.io.IOException) {
                        // A reset is a hang-up too.
                    }
                    closed.countDown()
                }
            }
            val client = OhsClient("http://127.0.0.1:${server.localPort}", "ohs_ut_test")
            val upload = async(Dispatchers.Default) { client.uploadHealthConnectPart(part) }
            withTimeout(10_000) { received.await() }
            val start = System.nanoTime()
            upload.cancelAndJoin()
            val waited = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - start)
            assertTrue(waited < 5_000, "the cancelled upload held on for $waited ms")
            assertTrue(closed.await(5, TimeUnit.SECONDS), "the connection stayed open")
        }
    }

    @Test
    fun cancellingACallInterruptsAnotherTransport() = runBlocking {
        val sending = CompletableDeferred<Unit>()
        val transport = HttpTransport {
            sending.complete(Unit)
            Thread.sleep(20_000)
            error("not interrupted")
        }
        val upload = async(Dispatchers.Default) { OhsClient("https://ohs.example.org", "ohs_ut_test", transport).uploadHealthConnectPart(part) }
        withTimeout(10_000) { sending.await() }
        val start = System.nanoTime()
        upload.cancelAndJoin()
        val waited = TimeUnit.NANOSECONDS.toMillis(System.nanoTime() - start)
        assertTrue(waited < 5_000, "the cancelled call held on for $waited ms")
    }
}
