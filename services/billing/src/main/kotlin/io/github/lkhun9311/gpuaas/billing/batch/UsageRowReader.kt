package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.controlapi.ControlApiUsage
import io.github.lkhun9311.gpuaas.billing.controlapi.RowStream
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeteredRow
import java.time.Instant
import org.springframework.batch.item.ExecutionContext
import org.springframework.batch.item.ItemStreamReader

/**
 * Reads a window's rows from StreamUsageRecords, restartably.
 *
 * The control API's stream takes no resume position, so a restart opens the stream from the window's start again and
 * skips what the last committed chunk already covered.
 * The cursor is the end time of the last row read and the entry ids read at exactly that time.
 * The server orders rows by (ended_at, entry_id); this reader relies only on the ended_at part of that order, so a
 * difference between Postgres's text collation and Kotlin's string order cannot move the cursor.
 * A row ending before the cursor time, or at it with a recorded id, is skipped; every other row is new.
 * The writer's upsert is the second line of defence, so even a cursor error could not write a line twice.
 */
class UsageRowReader(private val usage: ControlApiUsage, private val key: InvoiceKey) : ItemStreamReader<MeteredRow> {

    private var stream: RowStream? = null
    private var resumeAt: Instant? = null
    private var resumeIds: Set<String> = emptySet()
    private var cursorAt: Instant? = null
    private val idsAtCursor = LinkedHashSet<String>()
    private var lastSeen: Instant? = null
    private var read = 0L

    override fun open(ctx: ExecutionContext) {
        if (ctx.containsKey(CURSOR_AT)) {
            resumeAt = Instant.parse(ctx.getString(CURSOR_AT))
            resumeIds = ctx.getString(CURSOR_IDS).split(SEPARATOR).filter { it.isNotEmpty() }.toSet()
            cursorAt = resumeAt
            idsAtCursor.addAll(resumeIds)
            read = ctx.getLong(READ)
        }
        stream = usage.open(key)
    }

    override fun read(): MeteredRow? {
        val s = stream ?: error("the reader is not open")
        while (s.hasNext()) {
            val r = s.next()
            checkOrder(r)
            val at = resumeAt
            if (at != null && (r.endedAt.isBefore(at) || r.endedAt == at && r.entryId in resumeIds)) {
                continue
            }
            require(!r.entryId.contains(SEPARATOR)) { "entry id ${r.entryId} holds the cursor's separator" }
            if (r.endedAt != cursorAt) {
                cursorAt = r.endedAt
                idsAtCursor.clear()
            }
            idsAtCursor += r.entryId
            read++
            return r
        }
        return null
    }

    /**
     * The skip rule is only sound if the stream really is in end-time order and inside the window, so both are checked
     * on every row, skipped or not, and a violation fails the step instead of being rated.
     */
    private fun checkOrder(r: MeteredRow) {
        val prev = lastSeen
        check(prev == null || !r.endedAt.isBefore(prev)) { "the stream went back in time: ${r.endedAt} after $prev" }
        check(!r.endedAt.isBefore(key.from) && r.endedAt.isBefore(key.to)) { "row ${r.entryId} ended at ${r.endedAt}, outside $key" }
        lastSeen = r.endedAt
    }

    /** Called by the step at each chunk commit, inside the commit's transaction, so the cursor and the lines move together. */
    override fun update(ctx: ExecutionContext) {
        cursorAt?.let {
            ctx.putString(CURSOR_AT, it.toString())
            ctx.putString(CURSOR_IDS, idsAtCursor.joinToString(SEPARATOR))
        }
        ctx.putLong(READ, read)
    }

    override fun close() {
        stream?.close()
        stream = null
    }

    companion object {
        const val CURSOR_AT = "usage.cursor.endedAt"
        const val CURSOR_IDS = "usage.cursor.entryIds"
        const val READ = "usage.read"
        private const val SEPARATOR = "\n"
    }
}
