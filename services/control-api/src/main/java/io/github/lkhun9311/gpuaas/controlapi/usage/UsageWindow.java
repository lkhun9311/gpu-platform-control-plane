package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.time.Duration;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;

/**
 * A usage window [from, to) and the rule for defaulting and bounding it.
 * It lives here, not in a controller, because the REST and gRPC front ends must refuse the same windows.
 */
public record UsageWindow(OffsetDateTime from, OffsetDateTime to) {

    /** The gateway refuses a report window longer than this, so reconciliation asks for no more. */
    public static final Duration MAX = Duration.ofDays(31);

    /** An absent end is now and an absent start is a day before the end. */
    public static UsageWindow of(OffsetDateTime from, OffsetDateTime to) {
        OffsetDateTime t = to == null ? OffsetDateTime.now(ZoneOffset.UTC) : to;
        OffsetDateTime f = from == null ? t.minusDays(1) : from;
        if (!f.isBefore(t)) {
            throw new InvalidWindowException("from must be before to");
        }
        if (Duration.between(f, t).compareTo(MAX) > 0) {
            throw new InvalidWindowException("the window is longer than 31 days; ask for it in parts");
        }
        return new UsageWindow(f, t);
    }

    /**
     * Whether the database keeps both bounds as they are.
     * It rounds to the microsecond, so a finer window would be stored, and looked up, as another one.
     */
    public boolean isKeptExactly() {
        return from.getNano() % 1000 == 0 && to.getNano() % 1000 == 0;
    }
}
