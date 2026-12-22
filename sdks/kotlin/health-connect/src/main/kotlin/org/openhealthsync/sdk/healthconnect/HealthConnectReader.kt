// SPDX-License-Identifier: AGPL-3.0-only
package org.openhealthsync.sdk.healthconnect

import androidx.health.connect.client.HealthConnectClient
import androidx.health.connect.client.HealthConnectFeatures
import androidx.health.connect.client.changes.DeletionChange
import androidx.health.connect.client.changes.UpsertionChange
import androidx.health.connect.client.feature.ExperimentalMindfulnessSessionApi
import androidx.health.connect.client.records.Record
import androidx.health.connect.client.request.ChangesTokenRequest
import androidx.health.connect.client.request.ReadRecordsRequest
import androidx.health.connect.client.time.TimeRangeFilter
import java.time.Instant

/**
 * One page of the changes since a token. An id is in at most one of [upserted] and
 * [deletedIds], as its last change in the page: a record deleted and written again is only in
 * [upserted], a record written and then deleted only in [deletedIds].
 */
public class HealthConnectChanges(
    /** The records added or edited, in the order Health Connect reports them. */
    public val upserted: List<Record>,
    /** The ids of the records deleted. */
    public val deletedIds: List<String>,
    /** The token to ask the next page with, and to keep once [hasMore] is false. */
    public val nextToken: String,
    public val hasMore: Boolean,
    /**
     * True when the token asked with is too old (Health Connect keeps changes about 30 days).
     * The other fields are then meaningless: get a new token and read a time window again.
     */
    public val tokenExpired: Boolean = false,
)

/** One page of a time window read. */
public class HealthConnectPage(
    public val records: List<Record>,
    /** The token of the next page; null on the last one. */
    public val nextPageToken: String?,
)

/**
 * The few Health Connect calls [HealthConnectSync] makes. [ClientHealthConnectReader] is the
 * real one; a test hands the sync a fake.
 */
public interface HealthConnectReader {
    /** The Health Connect permissions the user granted this app. */
    public suspend fun grantedPermissions(): Set<String>

    /**
     * Whether this device's Health Connect offers [type]. A few types sit behind a feature that
     * older versions lack; such a type cannot be granted or read, and [HealthConnectSync] skips it.
     */
    public suspend fun isAvailable(type: HealthConnectRecordType): Boolean = true

    /** A token from which the later changes of [type] can be read. */
    public suspend fun changesToken(type: HealthConnectRecordType): String

    /** The changes since [token], one page. */
    public suspend fun changes(token: String): HealthConnectChanges

    /**
     * The records of [type] whose time is at or after [start], oldest first, one page;
     * [pageToken] is the [HealthConnectPage.nextPageToken] of the page before.
     */
    public suspend fun read(type: HealthConnectRecordType, start: Instant, pageToken: String?): HealthConnectPage
}

/** [HealthConnectReader] on the androidx [HealthConnectClient]. */
public class ClientHealthConnectReader(
    private val client: HealthConnectClient,
    /** Records per page of a window read; Health Connect allows up to 5000. */
    private val pageSize: Int = 1000,
) : HealthConnectReader {
    init {
        require(pageSize in 1..5000) { "pageSize must be between 1 and 5000" }
    }

    override suspend fun grantedPermissions(): Set<String> = client.permissionController.getGrantedPermissions()

    @OptIn(ExperimentalMindfulnessSessionApi::class)
    override suspend fun isAvailable(type: HealthConnectRecordType): Boolean {
        val feature = when (type) {
            HealthConnectRecordType.SKIN_TEMPERATURE -> HealthConnectFeatures.FEATURE_SKIN_TEMPERATURE
            HealthConnectRecordType.MINDFULNESS_SESSION -> HealthConnectFeatures.FEATURE_MINDFULNESS_SESSION
            else -> return true
        }
        return client.features.getFeatureStatus(feature) == HealthConnectFeatures.FEATURE_STATUS_AVAILABLE
    }

    override suspend fun changesToken(type: HealthConnectRecordType): String =
        client.getChangesToken(ChangesTokenRequest(recordTypes = setOf(type.recordClass)))

    override suspend fun changes(token: String): HealthConnectChanges {
        val res = client.getChanges(token)
        if (res.changesTokenExpired) {
            return HealthConnectChanges(emptyList(), emptyList(), token, hasMore = false, tokenExpired = true)
        }
        val upserted = ArrayList<Record>()
        val deleted = ArrayList<String>()
        // The two lists lose the order of the changes, so only the last change of an id is kept.
        val last = lastChangePerId(res.changes) { change ->
            when (change) {
                is UpsertionChange -> change.record.metadata.id
                is DeletionChange -> change.recordId
                else -> ""
            }
        }
        for (change in last) {
            when (change) {
                is UpsertionChange -> upserted += change.record
                is DeletionChange -> deleted += change.recordId
            }
        }
        return HealthConnectChanges(upserted, deleted, res.nextChangesToken, res.hasMore)
    }

    override suspend fun read(type: HealthConnectRecordType, start: Instant, pageToken: String?): HealthConnectPage {
        val res = client.readRecords(
            ReadRecordsRequest(
                recordType = type.recordClass,
                timeRangeFilter = TimeRangeFilter.after(start),
                ascendingOrder = true,
                pageSize = pageSize,
                pageToken = pageToken,
            ),
        )
        return HealthConnectPage(res.records, res.pageToken)
    }
}

/**
 * [changes] without the ones a later change of the same id replaces, in their order. A change
 * whose [id] is empty is kept.
 */
internal fun <C> lastChangePerId(changes: List<C>, id: (C) -> String): List<C> {
    val lastIndex = HashMap<String, Int>()
    changes.forEachIndexed { i, change -> id(change).takeIf { it.isNotEmpty() }?.let { lastIndex[it] = i } }
    return changes.filterIndexed { i, change -> id(change).let { it.isEmpty() || lastIndex[it] == i } }
}
