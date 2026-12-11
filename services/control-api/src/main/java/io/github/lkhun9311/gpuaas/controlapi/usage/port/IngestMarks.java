package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;

/**
 * How far each gateway ledger has been copied in time; the outbound port the completeness mark arrived with.
 * It is a port, not more SQL in UsageLedger, because ArchitectureTest refuses new JDBC in core code.
 */
public interface IngestMarks {

    /**
     * Records that a pull read the source to its end, with the time taken before it asked for that last page.
     * The caller writes it only after the page's rows committed, so a reader that sees the mark also sees those rows.
     * The mark never moves back.
     */
    void markCaughtUp(String source, OffsetDateTime asked);

    /**
     * The time before which every listed source's rows are in the ledger: the earliest of their marks.
     * It is empty when the list is empty or any source has never caught up, because a source that has not been read to
     * its end can hold rows of any age.
     * A puller that stops succeeding stops moving its mark, so the answer never runs ahead of the last complete read.
     */
    Optional<OffsetDateTime> ingestedThrough(List<String> sources);
}
