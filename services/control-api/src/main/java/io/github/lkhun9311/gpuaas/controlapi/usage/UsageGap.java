package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.time.OffsetDateTime;

/**
 * A span in which rows of one source may be missing.
 *
 * <p>It can have no length.
 * That is a replaced file whose new process and this database are both behind the clock that wrote the old one.
 * The rows lost with that file carry its clock, so they are at or after the start.
 * The window with the start therefore stays open until a person decides.
 *
 * @param to null while the source has not vouched again
 * @param records how many rows are missing, or null when that is not known
 */
public record UsageGap(String source, String key, OffsetDateTime from, OffsetDateTime to, Long records, String reason) {

    /** Half-open on both sides, except that a gap of no length counts where it starts. */
    public boolean overlaps(UsageWindow window) {
        boolean endsAfterTheStart = to == null || to.isAfter(window.from()) || !from.isBefore(window.from());
        return from.isBefore(window.to()) && endsAfterTheStart;
    }
}
