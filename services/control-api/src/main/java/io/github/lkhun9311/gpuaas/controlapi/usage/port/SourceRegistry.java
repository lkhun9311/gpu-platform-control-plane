package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;

/** Every usage source this service was ever told to read, and which of them an administrator has retired. */
public interface SourceRegistry {

    /**
     * One source.
     *
     * @param stoppedAt when an administrator said it stopped, or null while it holds invoices
     * @param caughtUp rows of it that ended before this are all in the ledger; null when it never caught up
     * @param lastEnded the latest end of a row it gave, or null when it gave none
     */
    record Entry(String source, OffsetDateTime stoppedAt, OffsetDateTime caughtUp, OffsetDateTime lastEnded) {}

    /** Records that source is to be read, and takes back a retirement, because a replica that exists may be serving. */
    void meet(String source);

    List<Entry> all();

    /**
     * The entry of one source, held against any page of it that is being written until the transaction ends.
     */
    Optional<Entry> lock(String source);

    /** Whether source is retired now, held so until the transaction ends; a source nobody recorded is not. */
    boolean isRetired(String source);

    /**
     * Retires source as of stoppedAt.
     * Rows it wrote between its mark and stoppedAt can no longer be read, so that span becomes a gap, and a gap still
     * open ends at stoppedAt.
     */
    void retire(String source, OffsetDateTime stoppedAt);
}
