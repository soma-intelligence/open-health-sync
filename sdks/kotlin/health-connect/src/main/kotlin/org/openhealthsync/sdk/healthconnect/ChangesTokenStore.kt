// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.sdk.healthconnect

import java.io.File
import java.io.IOException
import java.nio.file.Files
import java.nio.file.StandardCopyOption
import kotlinx.serialization.builtins.MapSerializer
import kotlinx.serialization.builtins.serializer
import kotlinx.serialization.json.Json

/**
 * Keeps one Health Connect changes token per record type, under the type's wire name
 * (`Steps`, `BloodGlucose`). [HealthConnectSync] saves a type's token only once everything read
 * before it is in the upload queue on disk, so an interrupted sync starts again from the last
 * token whose changes are safe. The counterpart of the Swift SDK's `AnchorStore`.
 */
public interface ChangesTokenStore {
    public fun token(typeName: String): String?

    /** Saves [token] for [typeName]; null forgets it. */
    public fun setToken(typeName: String, token: String?)
}

/**
 * Stores the tokens in one JSON file, rewritten atomically. The default of
 * [HealthConnectSync.create], in the app's private files directory. A file that cannot be read
 * counts as no token at all: the next sync reads the backfill window again.
 *
 * The file is read at each call and nothing is kept in memory, so a store made before
 * [HealthConnectSync.forgetUser] cannot write the forgotten tokens back.
 */
public class FileChangesTokenStore(private val file: File) : ChangesTokenStore {
    override fun token(typeName: String): String? = synchronized(lock) { load()[typeName] }

    override fun setToken(typeName: String, token: String?) {
        synchronized(lock) {
            val tokens = load()
            if (token == null) {
                if (tokens.remove(typeName) == null) return
            } else {
                if (tokens.put(typeName, token) == token) return
            }
            save(tokens)
        }
    }

    /** Forgets every token. Throws when the file cannot be deleted. */
    @Throws(IOException::class)
    internal fun clear() {
        synchronized(lock) {
            val files = listOf(file, tmp)
            files.forEach { it.delete() }
            if (files.any { it.exists() }) throw IOException("the changes tokens could not be deleted")
        }
    }

    private val tmp get() = File(file.path + ".tmp")

    private fun load(): MutableMap<String, String> {
        val read = try {
            if (file.isFile) json.decodeFromString(serializer, file.readText(Charsets.UTF_8)) else emptyMap()
        } catch (_: Exception) {
            emptyMap()
        }
        return LinkedHashMap(read)
    }

    private fun save(tokens: Map<String, String>) {
        file.parentFile?.mkdirs()
        val tmp = tmp
        tmp.writeText(json.encodeToString(serializer, tokens), Charsets.UTF_8)
        try {
            Files.move(tmp.toPath(), file.toPath(), StandardCopyOption.ATOMIC_MOVE, StandardCopyOption.REPLACE_EXISTING)
        } catch (e: IOException) {
            tmp.delete()
            throw e
        }
    }

    private companion object {
        /** One for the process: two stores may be on the same file. */
        val lock = Any()
        val json = Json { ignoreUnknownKeys = true }
        val serializer = MapSerializer(String.serializer(), String.serializer())
    }
}

/** Keeps tokens in memory only; for tests and previews. */
public class InMemoryChangesTokenStore : ChangesTokenStore {
    private val tokens = HashMap<String, String>()

    override fun token(typeName: String): String? = synchronized(tokens) { tokens[typeName] }

    override fun setToken(typeName: String, token: String?) {
        synchronized(tokens) {
            if (token == null) tokens.remove(typeName) else tokens[typeName] = token
        }
    }
}
