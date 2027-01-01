package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.time.Duration;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.time.temporal.ChronoUnit;

/**
 * A usage window [from, to) and the rule for defaulting and bounding it.
 * It lives here, not in a controller, because the REST and gRPC front ends must refuse the same windows.
 */
public record UsageWindow(OffsetDateTime from, OffsetDateTime to) {

    /** The gateway refuses a report window longer than this, so reconciliation asks for no more. */
    public static final Duration MAX = Duration.ofDays(31);

    /**
     * Refuses a bound the database would round.
     * It keeps whole microseconds, so a finer window would be stored, counted and looked up as another one.
     * The check is here and not in {@link #of}, so that no window can exist without it.
     */
    public UsageWindow {
        if (!isKept(from) || !isKept(to)) {
            throw new InvalidWindowException("from and to have at most 6 decimal places in their seconds");
        }
    }

    /** Whether the database keeps the time as it is, rather than round it to the microsecond. */
    static boolean isKept(OffsetDateTime at) {
        return at.getNano() % 1000 == 0;
    }

    /**
     * An absent end is now and an absent start is a day before the end.
     * Now is cut to the microsecond, because the caller did not choose the clock's digits and must not be refused for them.
     */
    public static UsageWindow of(OffsetDateTime from, OffsetDateTime to) {
        OffsetDateTime t = to == null ? OffsetDateTime.now(ZoneOffset.UTC).truncatedTo(ChronoUnit.MICROS) : to;
        OffsetDateTime f = from == null ? t.minusDays(1) : from;
        if (!f.isBefore(t)) {
            throw new InvalidWindowException("from must be before to");
        }
        if (Duration.between(f, t).compareTo(MAX) > 0) {
            throw new InvalidWindowException("the window is longer than 31 days; ask for it in parts");
        }
        return new UsageWindow(f, t);
    }
}
