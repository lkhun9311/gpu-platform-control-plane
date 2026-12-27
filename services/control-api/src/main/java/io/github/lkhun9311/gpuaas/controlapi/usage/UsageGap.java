package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.time.OffsetDateTime;

/**
 * A span in which rows of one source may be missing.
 *
 * @param to null while the source has not vouched again
 * @param records how many rows are missing, or null when that is not known
 */
public record UsageGap(String source, String key, OffsetDateTime from, OffsetDateTime to, Long records, String reason) {}
