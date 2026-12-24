package io.github.lkhun9311.gpuaas.controlapi.release.persistence

import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog
import io.github.lkhun9311.gpuaas.controlapi.release.CallDeadline
import io.github.lkhun9311.gpuaas.controlapi.release.ModelRelease
import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseAttempt
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal
import io.github.lkhun9311.gpuaas.controlapi.release.port.ReleaseJournal.OpenIntent
import java.time.Duration
import org.springframework.dao.DuplicateKeyException
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.stereotype.Component
import org.springframework.transaction.PlatformTransactionManager
import org.springframework.transaction.support.TransactionTemplate

/** Longer strings are cut, because the log is append-only and a refused call could otherwise store megabytes. */
private const val MAX_TEXT = 1024

/** Bounds each statement here, so a stalled database holds a release call for seconds; a setting, not a measurement. */
private const val STATEMENT_SECONDS = 5

/**
 * The release journal as rows of the audit log, joined by the attempt ID in their detail.
 * The log refuses updates, so an intent is closed by a second row and never by changing the first.
 */
@Component
class JdbcReleaseJournal(
    private val audit: AuditLog,
    private val jdbc: JdbcClient,
    private val json: ObjectMapper,
    manager: PlatformTransactionManager,
) : ReleaseJournal {

    private val tx = TransactionTemplate(manager).apply { timeout = STATEMENT_SECONDS }

    override fun intend(attempt: ReleaseAttempt) = tx.executeWithoutResult {
        // An interrupt at the call's deadline does not free the driver from its socket, so Postgres ends the statement.
        // The setting is local to this transaction, which the insert below joins.
        val left = CallDeadline.remainingMillis()
        if (left.isPresent) {
            if (left.asLong == 0L) {
                throw InterruptedException("the call's deadline passed before the intent was recorded")
            }
            jdbc.sql("SELECT set_config('statement_timeout', ?, true)")
                .param("${minOf(left.asLong, STATEMENT_SECONDS * 1000L)}ms").query(String::class.java).single()
        }
        record("release.intent", attempt, emptyMap())
    }

    override fun complete(attempt: ReleaseAttempt, code: String) {
        if (attempt.effect() == ReleaseAttempt.Effect.UNSETTLED) {
            record("release.unsettled", attempt, mapOf("code" to code))
            return
        }
        try {
            record(
                "release.outcome", attempt,
                mapOf("code" to code, "effect" to attempt.effect().name, "settledBy" to "call", "evidence" to null),
            )
        } catch (e: DuplicateKeyException) {
            // The reconciler was first, and one attempt has one completed record.
        }
    }

    private fun record(action: String, a: ReleaseAttempt, more: Map<String, Any?>) {
        val detail = mapOf(
            "attempt" to a.id(),
            "kind" to a.kind().name,
            "operationId" to clean(a.intent().operationId),
            "expectedUid" to clean(a.intent().expectedUid),
            "expectedGeneration" to a.intent().expectedGeneration,
            "namespace" to clean(a.namespace()),
            "name" to clean(a.name()),
            "uid" to a.uid(),
            "recordMark" to a.recordMark(),
            "from" to a.from()?.let { release(it, a.fromGeneration()) },
            "to" to a.to()?.let { release(it, a.toGeneration()) },
        ) + more
        tx.executeWithoutResult {
            audit.record(
                a.caller(), action, a.tenant(), "InferenceDeployment",
                "${clean(a.namespace())}/${clean(a.name())}", detail,
            )
        }
    }

    private fun release(r: ModelRelease, generation: Long) = mapOf(
        "releaseId" to clean(r.id),
        "storageUri" to clean(r.storageUri),
        "image" to clean(r.image),
        "modelRevision" to clean(r.modelRevision),
        "generation" to generation,
    )

    /** Postgres stores no NUL, so a call carrying one would otherwise be a call that is not recorded. */
    private fun clean(text: String?): String {
        val t = text.orEmpty().replace('\u0000', '\uFFFD')
        if (t.length <= MAX_TEXT) {
            return t
        }
        // A cut through a surrogate pair would leave half a character, which is not storable text either.
        return t.take(MAX_TEXT).trimEnd { it.isHighSurrogate() } + "... (${t.length} characters)"
    }

    override fun open(olderThan: Duration, afterId: Long, limit: Int): List<OpenIntent> = jdbc.sql(
        """
        SELECT i.id, i.detail->>'attempt', i.detail->>'namespace', i.detail->>'name', i.detail->>'uid',
               (i.detail->'from'->>'generation')::bigint, COALESCE(i.detail->>'recordMark', '')
        FROM audit_log i
        WHERE i.action = 'release.intent' AND i.id > :after AND i.at <= now() - make_interval(secs => :seconds)
          AND NOT EXISTS (SELECT 1 FROM audit_log o
                          WHERE o.action = 'release.outcome' AND o.detail->>'attempt' = i.detail->>'attempt')
        ORDER BY i.id LIMIT :limit
        """,
    )
        .param("after", afterId)
        .param("seconds", olderThan.toMillis() / 1000.0)
        .param("limit", limit)
        .query { rs, _ ->
            OpenIntent(rs.getLong(1), rs.getString(2), rs.getString(3), rs.getString(4), rs.getString(5), rs.getLong(6), rs.getString(7))
        }
        .list()

    /**
     * The completed record is the intent's own row again, so who called and what was decided are copied, not rebuilt.
     * Its target is replaced by the release as it was seen, when it was, because admission may have changed it.
     */
    override fun settle(
        intent: OpenIntent,
        effect: ReleaseAttempt.Effect,
        observed: ModelRelease?,
        generation: Long,
        evidence: String,
    ) {
        val found = json.writeValueAsString(
            mapOf(
                "effect" to effect.name,
                "settledBy" to "reconciler",
                "evidence" to evidence,
                "seenAtGeneration" to generation.takeIf { it != 0L },
            ) + when {
                observed != null -> mapOf("to" to release(observed, 0))
                // Something was applied and nothing shows what, so the target asked for is kept apart from it.
                effect == ReleaseAttempt.Effect.APPLIED -> mapOf("to" to null)
                else -> emptyMap()
            },
        )
        tx.executeWithoutResult {
            jdbc.sql(
                """
                WITH ordered AS MATERIALIZED (SELECT pg_advisory_xact_lock(:lock))
                INSERT INTO audit_log (actor, actor_role, action, tenant_id, target_type, target_id, detail)
                SELECT i.actor, i.actor_role, 'release.outcome', i.tenant_id, i.target_type, i.target_id,
                       i.detail || jsonb_build_object('requested', i.detail->'to') || CAST(:found AS jsonb)
                       || jsonb_build_object('code', (SELECT u.detail->>'code' FROM audit_log u
                              WHERE u.action = 'release.unsettled' AND u.detail->>'attempt' = i.detail->>'attempt'
                              ORDER BY u.id LIMIT 1))
                FROM audit_log i, ordered WHERE i.id = :id
                ON CONFLICT ((detail->>'attempt')) WHERE action = 'release.outcome' DO NOTHING
                """,
            )
                // The append lock of AuditLog.record, for the reason given there: this insert takes an id too.
                .param("lock", AuditLog.APPEND_LOCK)
                .param("found", found)
                .param("id", intent.id)
                .update()
        }
    }
}
