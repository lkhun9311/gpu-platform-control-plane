package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.time.OffsetDateTime;

/**
 * A place in the ledger's read order, (ended_at, entry_id): the keyset cursor of a paged read.
 * It is its own type rather than a whole row, because a caller resuming a read across processes keeps only these two
 * values, and the order needs nothing else.
 *
 * @param entryId compared by Postgres, in its own collation, so a caller never has to reproduce that order
 */
public record UsagePosition(OffsetDateTime endedAt, String entryId) {

    public UsagePosition {
        if (endedAt == null || entryId == null) {
            throw new InvalidPositionException("a position needs both an end time and an entry id");
        }
        // Every row's end time is whole microseconds, so a finer one is no row's, and rounded it would name another place.
        if (!UsageWindow.isKept(endedAt)) {
            throw new InvalidPositionException("the end time of a position has at most 6 decimal places in its seconds");
        }
    }
}
