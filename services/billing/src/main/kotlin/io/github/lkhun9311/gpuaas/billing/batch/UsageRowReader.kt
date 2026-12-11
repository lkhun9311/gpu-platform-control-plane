package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.controlapi.ControlApiUsage
import io.github.lkhun9311.gpuaas.billing.controlapi.RowPosition
import io.github.lkhun9311.gpuaas.billing.controlapi.RowStream
import io.github.lkhun9311.gpuaas.billing.rating.InvoiceKey
import io.github.lkhun9311.gpuaas.billing.rating.MeteredRow
import java.time.Instant
import org.springframework.batch.item.ExecutionContext
import org.springframework.batch.item.ItemStreamReader

/**
 * Reads a window's rows from StreamUsageRecords, restartably.
 *
 * The cursor is the end time and entry id of the last row read, the server's own (ended_at, entry_id) position.
 * A restart sends it as the stream's `after`, so the server reads only the rows the last committed chunk did not cover,
 * and the comparison of entry ids is Postgres's, in its own collation, never this reader's.
 * The writer's upsert is the second line of defence, so even a cursor error could not write a line twice.
 */
class UsageRowReader(private val usage: ControlApiUsage, private val key: InvoiceKey) : ItemStreamReader<MeteredRow> {

    private var stream: RowStream? = null
    private var resumedFrom: RowPosition? = null
    private var last: RowPosition? = null
    private var lastSeen: Instant? = null
    private var read = 0L

    override fun open(ctx: ExecutionContext) {
        if (ctx.containsKey(CURSOR_AT)) {
            val p = RowPosition(Instant.parse(ctx.getString(CURSOR_AT)), ctx.getString(CURSOR_ENTRY))
            resumedFrom = p
            last = p
            read = ctx.getLong(READ)
        }
        stream = usage.open(key, resumedFrom)
    }

    override fun read(): MeteredRow? {
        val s = stream ?: error("the reader is not open")
        if (!s.hasNext()) {
            return null
        }
        val r = s.next()
        checkOrder(r)
        last = RowPosition(r.endedAt, r.entryId)
        read++
        return r
    }

    /**
     * The cursor is only sound if the stream really is in end-time order, inside the window and, on a restart, after
     * the position sent; each is checked on every row, and a violation fails the step instead of being rated.
     * A server that ignored the position would send the window from its start, and a row ending before the position,
     * or the position's own row, is refused here rather than left to the upsert.
     * A repeat of another row at the position's own end time cannot be told from a new one here; the upsert absorbs it.
     * Within one end time the entry-id order is the server's collation, so it is not checked here.
     */
    private fun checkOrder(r: MeteredRow) {
        val prev = lastSeen
        check(prev == null || !r.endedAt.isBefore(prev)) { "the stream went back in time: ${r.endedAt} after $prev" }
        check(!r.endedAt.isBefore(key.from) && r.endedAt.isBefore(key.to)) { "row ${r.entryId} ended at ${r.endedAt}, outside $key" }
        resumedFrom?.let {
            check(!r.endedAt.isBefore(it.endedAt) && !(r.endedAt == it.endedAt && r.entryId == it.entryId)) {
                "row ${r.entryId} ended at ${r.endedAt}, not after the resume position $it"
            }
        }
        lastSeen = r.endedAt
    }

    /** Called by the step at each chunk commit, inside the commit's transaction, so the cursor and the lines move together. */
    override fun update(ctx: ExecutionContext) {
        last?.let {
            ctx.putString(CURSOR_AT, it.endedAt.toString())
            ctx.putString(CURSOR_ENTRY, it.entryId)
        }
        ctx.putLong(READ, read)
    }

    override fun close() {
        stream?.close()
        stream = null
    }

    companion object {
        const val CURSOR_AT = "usage.cursor.endedAt"
        const val CURSOR_ENTRY = "usage.cursor.entryId"
        const val READ = "usage.read"
    }
}
