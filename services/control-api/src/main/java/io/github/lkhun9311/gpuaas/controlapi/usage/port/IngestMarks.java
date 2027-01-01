package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsageGap;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import java.util.OptionalLong;

/**
 * How far each gateway ledger has been copied in time; the outbound port the completeness mark arrived with.
 * It is a port, not more SQL in UsageLedger, because ArchitectureTest refuses new JDBC in core code.
 */
public interface IngestMarks {

    /**
     * Writes the first cursor of a source, at the start of ledger file ledgerId, unless the source has one.
     * It waits for another reader that is writing it, so of two readers that both met the source as new, one gets false.
     */
    boolean claimSource(String source, String ledgerId);

    /**
     * Records that a pull read the source to its end, with the watermark the gateway sent on that last page.
     * The watermark, not the time of the read, because a record still queued in the gateway then ends before the read
     * and lands in its ledger after it.
     * The caller writes it only after the page's rows committed, so a reader that sees the mark also sees those rows.
     * The mark never moves back while the source reads one ledger file.
     */
    void markCaughtUp(String source, OffsetDateTime watermark);

    /**
     * Drops the source's mark, because the ledger file it was given for was replaced.
     * The new file's process may stamp records with a clock behind the old one's, so the old mark says nothing about
     * them, and the source counts as never caught up until the new file gives a mark of its own.
     */
    void forgetMark(String source);

    /**
     * The time before which every listed source's rows are in the ledger: the earliest of their marks.
     * It is empty when the list is empty or any source has never caught up, because a source that has not been read to
     * its end can hold rows of any age.
     * A puller that stops succeeding stops moving its mark, so the answer never runs ahead of the last complete read.
     */
    Optional<OffsetDateTime> ingestedThrough(List<String> sources);

    /**
     * The mark of one source, or empty when it has never caught up.
     */
    Optional<OffsetDateTime> caughtUp(String source);

    /**
     * Records that rows of source which ended in [from, to) may be missing, once per key however often it is told.
     * A null to is a gap still open: the source has not yet vouched again, and the next mark closes it there.
     */
    void recordGap(String source, String key, OffsetDateTime from, OffsetDateTime to, Long records, String reason);

    /**
     * The highest loss-row id of the gateway's ledger file ledgerId that is recorded as a gap of source, or empty when
     * none is.
     * Loss ids only grow within one file, so a loss at or below it is already recorded.
     */
    OptionalLong lossesRecordedThrough(String source, String ledgerId);

    /**
     * The earliest start of a gap of any listed source that overlaps [from, to), or empty when none does.
     * A window that overlaps a gap is complete only up to that gap's start, whatever the mark says.
     */
    Optional<OffsetDateTime> gapStart(List<String> sources, OffsetDateTime from, OffsetDateTime to);

    /** The gaps {@link #gapStart} takes the earliest of, by start. */
    List<UsageGap> gaps(List<String> sources, OffsetDateTime from, OffsetDateTime to);

    Optional<UsageGap> gap(String source, String key);
}
