// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.sdk.healthconnect

import android.content.Context
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext

/** Where an app keeps the credentials of the person signed in. Called off the main thread, one call at a time. */
public interface SignInStore {
    /** The server; null when nobody is signed in. */
    public val baseUrl: String?

    /** The user token; null when there is none or it can no longer be read. */
    public fun token(): String?

    public fun save(baseUrl: String, token: String)

    /**
     * Deletes the credentials and whatever else is kept for the person, such as background
     * results. It is off the disk when the call returns, else it throws.
     */
    public fun clear()
}

/** Something of the person who signed out could not be deleted: try again before anybody signs in. */
public class SignOutFailedException(message: String, cause: Throwable) : Exception(message, cause)

/** One run of the background job, and whether the person it ran for is still signed in. */
public class BackgroundRun internal constructor() {
    private val session = HealthConnectSync.currentSession()

    /** Whether [HealthConnectSync.forgetUser] was called since the run started. */
    public val isSignedOut: Boolean get() = !HealthConnectSync.isCurrentSession(session)
}

/**
 * The order of a sign-in and a sign-out around [HealthConnectSync.forgetUser], so that nothing
 * of one person reaches the next. The Flutter and React Native modules use it; keep one for the
 * process.
 *
 * [signIn], [signOut] and [inOrder] run one at a time, in the order of the calls when they are
 * called undispatched from one thread. Once called they run to their end, even when the
 * caller is cancelled while it waits.
 *
 * From inside a sync they throw an `IllegalStateException`: a token provider returns the new
 * token, and launches [signIn] in a scope of the app without waiting for it.
 *
 * @param forgetUser deletes what the SDK keeps: [HealthConnectSync.forgetUser].
 */
public class SignInGate(private val store: SignInStore, private val forgetUser: suspend () -> Unit) {
    public constructor(context: Context, store: SignInStore) : this(store, { HealthConnectSync.forgetUser(context) })

    /** Fair, so calls are served in their order. */
    private val order = Mutex()

    /** Guards the store and the two below. Never held while something suspends. */
    private val state = Any()
    private var number = 0L
    private var signingOut = false

    /**
     * Stores the credentials. When a person is signed in this is a renewed token. When nobody
     * is, it first deletes what may be left of the last one: by a sign-out that failed or was
     * killed half way, or by a version that kept the queue. Throws [SignOutFailedException],
     * and stores nothing, when that fails.
     */
    public suspend fun signIn(baseUrl: String, token: String): Unit = inOrder {
        val nobody = synchronized(state) { store.baseUrl == null || store.token() == null }
        if (nobody) erase()
        synchronized(state) { store.save(baseUrl, token) }
    }

    /** Deletes the credentials first, so an upload in flight stops at its next part, then the rest. */
    public suspend fun signOut(): Unit = inOrder { erase() }

    /** Runs [block], which needs the credentials to stay as they are, between the other calls. */
    public suspend fun <T> inOrder(block: suspend () -> T): T {
        // Before anything waits: a sync that waits for its turn here keeps a sign-out from ending.
        HealthConnectSync.checkNotInSync()
        return withContext(NonCancellable) {
            // Entered on the thread of the caller: the place in the line is that of the call.
            order.withLock { withContext(Dispatchers.IO) { block() } }
        }
    }

    private suspend fun erase() {
        var failure: Exception? = null
        synchronized(state) {
            number++
            signingOut = true
            try {
                store.clear()
            } catch (e: Exception) {
                failure = SignOutFailedException("the credentials could not be deleted", e)
            }
        }
        try {
            forgetUser()
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            failure = failure ?: SignOutFailedException("the health data kept for the last user could not be deleted", e)
        } finally {
            synchronized(state) { signingOut = false }
        }
        failure?.let { throw it }
    }

    /**
     * Builds something with the credentials of the person signed in, typically a
     * [HealthConnectSync] whose token provider is [Session.token]. Null when nobody is signed
     * in, or no longer is once [build] is done.
     */
    public fun <T : Any> withSession(build: (Session) -> T?): T? {
        val session = synchronized(state) {
            val baseUrl = store.baseUrl
            if (baseUrl == null || store.token() == null) null else Session(number, baseUrl)
        } ?: return null
        val built = build(session)
        return synchronized(state) { if (session.number == number) built else null }
    }

    /** The time one person is signed in. */
    public inner class Session internal constructor(internal val number: Long, public val baseUrl: String) {
        /**
         * The token stored now, so a renewed one is used at once. Null after a sign-out,
         * whoever has signed in since.
         */
        public fun token(): String? = synchronized(state) {
            if (number == this@SignInGate.number) store.token() else null
        }
    }

    /**
     * Runs [write] with the result of [run], unless the person of that run has signed out or is
     * signing out. A sign-out waits for [write], then deletes what it wrote, so keep it short.
     */
    public fun deliver(run: BackgroundRun, write: () -> Unit) {
        synchronized(state) { if (!signingOut && !run.isSignedOut) write() }
    }
}
