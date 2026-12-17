package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import java.time.OffsetDateTime;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.List;
import java.util.Optional;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.stereotype.Component;

/**
 * Copies each gateway's ledger into {@link UsageLedger} by cursor.
 *
 * <p>The gateway is never told anything: it keeps its own ledger file whatever this service does, so this service
 * being down only delays the copy.
 */
@Component
public class UsagePuller {

    private static final Logger log = LoggerFactory.getLogger(UsagePuller.class);

    /** Bounds one pass, so a source with a large backlog cannot starve the others. */
    private static final int MAX_PAGES_PER_PASS = 50;

    /** The start of a gap that has no known earlier bound. */
    private static final OffsetDateTime EPOCH = OffsetDateTime.parse("1970-01-01T00:00:00Z");

    /** What one pass over one source did. */
    public record Pass(int pages, int inserted, int duplicates, int conflicts, int resets) {}

    private final ControlApiProperties props;
    private final GatewayUsageClient gateway;
    private final UsageLedger ledger;

    private final UsagePageAppender appender;
    private final IngestMarks marks;

    public UsagePuller(ControlApiProperties props, GatewayUsageClient gateway, UsageLedger ledger, IngestMarks marks,
            UsagePageAppender appender) {
        this.props = props;
        this.gateway = gateway;
        this.ledger = ledger;
        this.marks = marks;
        this.appender = appender;
    }

    @Scheduled(fixedDelayString = "${control-api.usage.pull-interval}")
    public void pullAll() {
        for (ControlApiProperties.Source s : props.usage().sources()) {
            try {
                pull(s);
            } catch (RuntimeException e) {
                log.warn("usage pull from {} failed; the next pass resumes from the same cursor", s.name(), e);
            }
        }
    }

    /**
     * Reads a source until it has nothing new or the pass is spent.
     * One source is pulled by one pass at a time in this process; a second replica is kept honest by the cursor check
     * in {@link UsageLedger#appendPage}, which also decides whether the gaps this pass inferred are recorded.
     */
    public synchronized Pass pull(ControlApiProperties.Source source) {
        int pages = 0;
        int inserted = 0;
        int duplicates = 0;
        int conflicts = 0;
        int resets = 0;
        while (pages < MAX_PAGES_PER_PASS) {
            UsageLedger.Cursor cursor = ledger.cursor(source.name()).orElse(null);
            long after = cursor == null ? 0 : cursor.lastSeq();
            GatewayLedger.Page page = gateway.page(source, after, props.usage().pageSize());
            boolean reset = false;
            List<UsagePageAppender.Gap> gaps = new ArrayList<>();
            // A different ledger file, or one whose rows stop below the cursor, was renumbered from 1: the gateway's
            // volume was replaced or every row aged out.
            // Reading it from 0 again is safe because every row is keyed by its entry id.
            if (cursor != null && (!cursor.ledgerId().equals(page.ledgerId()) || page.maxSeq() < cursor.lastSeq())) {
                log.warn("usage ledger of {} was replaced (id {} -> {}, max seq {} below cursor {}); reading it from 0",
                        source.name(), cursor.ledgerId(), page.ledgerId(), page.maxSeq(), cursor.lastSeq());
                page = gateway.page(source, 0, props.usage().pageSize());
                reset = true;
                // The old file's rows past the cursor, and whatever its process held, are gone, and the new file's mark
                // will soon pass them; the gap from the old mark keeps every window it touches incomplete.
                // A source that never caught up vouched for nothing yet, so its gap starts at the beginning of time.
                // It is committed with the page, and only if the cursor is still the one it was inferred from.
                gaps.add(new UsagePageAppender.Gap("replaced:" + cursor.ledgerId() + "->" + page.ledgerId(),
                        marks.caughtUp(source.name()).orElse(EPOCH), null, null,
                        "the gateway's usage ledger file was replaced, and rows it had not yet been read for are lost"));
            }
            if (cursor == null) {
                // Met for the first time: an earlier file, replaced before anyone read it, may have held rows of any
                // earlier time, and this file vouches only for time after it was created.
                // A gateway too old to say when leaves the gap open until its first mark.
                gaps.add(new UsagePageAppender.Gap("before:" + page.ledgerId(), EPOCH,
                        page.createdAt() == null ? null : OffsetDateTime.parse(page.createdAt()), null,
                        "the source was first read here, and nothing before its ledger file was created can be vouched for"));
            }
            long below = reset || cursor == null ? 0 : cursor.lastSeq();
            // Seq is contiguous in a file, so a jump past the cursor, or between two rows of the page, is rows retention
            // deleted before they were read.
            // Retention deletes by end time while seq follows write order, so a hole can sit between two rows it kept.
            // They ended at or after the mark, which never passes an unread row, and the gap stays open until the next
            // mark.
            long prev = below;
            for (long seq : page.records().stream().mapToLong(GatewayLedger.Row::seq).sorted().distinct().toArray()) {
                if (seq > prev + 1) {
                    gaps.add(new UsagePageAppender.Gap("pruned:" + page.ledgerId() + ":" + prev,
                            marks.caughtUp(source.name()).orElse(EPOCH), null, seq - prev - 1,
                            "rows " + (prev + 1) + " to " + (seq - 1) + " were deleted by retention before they were read"));
                }
                prev = Math.max(prev, seq);
            }
            pages++;
            Optional<UsageLedger.Appended> a = appender.append(source.name(), cursor, page, reset, gaps);
            if (a.isEmpty()) {
                // Another reader moved the cursor; start again from where it left it.
                continue;
            }
            inserted += a.get().inserted();
            duplicates += a.get().duplicates();
            conflicts += a.get().conflicts();
            resets += reset ? 1 : 0;
            if (page.records().size() < props.usage().pageSize()) {
                // A short page is the ledger's end, and its rows are committed, so the mark may now move.
                // A pass that fails, or stops at its page bound, never gets here and leaves the mark where it was.
                // The mark is the gateway's watermark, not this service's clock: a record still queued in the gateway
                // when this page was read lands later with an earlier end time, and only the gateway knows it is there.
                // The page's loss rows are recorded first, so a reader that sees the new mark also sees what it skips.
                // Every page carries the file's whole loss history, and loss ids only grow within a file, so only losses
                // past the highest one already recorded are written.
                long recorded = marks.lossesRecordedThrough(source.name(), page.ledgerId()).orElse(0);
                for (GatewayLedger.Loss l : page.losses()) {
                    if (l.id() <= recorded) {
                        continue;
                    }
                    marks.recordGap(source.name(), page.ledgerId() + ":" + l.id(), OffsetDateTime.parse(l.from()),
                            OffsetDateTime.parse(l.to()), l.records() < 0 ? null : l.records(), l.reason());
                }
                watermark(source, page).ifPresent(w -> marks.markCaughtUp(source.name(), w));
                break;
            }
        }
        return new Pass(pages, inserted, duplicates, conflicts, resets);
    }

    /**
     * The page's watermark, or empty when the gateway sent none or one that does not parse.
     * Without one the mark stays put rather than falling back to this service's clock, which is what let a late record
     * be missed: an invoice then stays provisional until the gateway can vouch again.
     */
    private static Optional<OffsetDateTime> watermark(ControlApiProperties.Source source, GatewayLedger.Page page) {
        if (page.watermark() == null) {
            log.info("usage ledger of {} sent no watermark; its caught-up mark stays where it was", source.name());
            return Optional.empty();
        }
        try {
            return Optional.of(OffsetDateTime.parse(page.watermark()));
        } catch (DateTimeParseException e) {
            log.warn("usage ledger of {} sent watermark {}, which does not parse; its caught-up mark stays where it was",
                    source.name(), page.watermark());
            return Optional.empty();
        }
    }
}
