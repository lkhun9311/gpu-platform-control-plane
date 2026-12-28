package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry;
import java.time.OffsetDateTime;
import java.util.List;
import java.util.Optional;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/**
 * Appends a page together with the gaps its reader inferred from the cursor it read from.
 *
 * <p>A gap inferred from a cursor holds only while the cursor is still where the page was read from.
 * A reader whose cursor another reader moved meanwhile would record a gap over rows the other one copied, and no later
 * pass could take it back, so the gaps are written only when {@link UsageLedger#appendPage} accepts the page.
 * Both happen in one transaction, so a crash cannot leave the cursor past a replacement or a jump whose gap was never
 * written.
 *
 * <p>When the page is the ledger's end, its losses and its watermark are written in that transaction too.
 * They speak for the ledger the page was read from, and once the cursor's lock is released another reader may have met
 * the source's replacement ledger, whose mark and open gap they must not touch.
 */
@Service
public class UsagePageAppender {

    /** A span the page's rows cannot vouch for, as its reader inferred it. */
    public record Gap(String key, OffsetDateTime from, OffsetDateTime to, Long records, String reason) {}

    /** The page reached its ledger's end; watermark is null when the gateway gave none that can be used. */
    public record End(OffsetDateTime watermark) {}

    private final UsageLedger ledger;
    private final IngestMarks marks;
    private final SourceRegistry registry;

    public UsagePageAppender(UsageLedger ledger, IngestMarks marks, SourceRegistry registry) {
        this.ledger = ledger;
        this.marks = marks;
        this.registry = registry;
    }

    /**
     * @param end null when more rows may follow, and then the caught-up mark stays where it is
     * @return empty when the cursor had moved, and then nothing is recorded
     */
    @Transactional
    public Optional<UsageLedger.Appended> append(
            String source, UsageLedger.Cursor expected, GatewayLedger.Page page, boolean reset, List<Gap> gaps,
            End end) {
        // The page may have been asked for before the retirement, which let invoices close on the span this page covers.
        if (registry.isRetired(source)) {
            throw new IllegalStateException(source + " was retired while a page of it was being read, so the page is not recorded");
        }
        UsageLedger.Cursor from = expected;
        if (expected == null) {
            // A source met for the first time has no cursor row to lock, so its row is claimed before anything is written.
            if (!marks.claimSource(source, page.ledgerId())) {
                return Optional.empty();
            }
            from = new UsageLedger.Cursor(source, page.ledgerId(), 0, 0);
        }
        Optional<UsageLedger.Appended> a = ledger.appendPage(source, from, page, reset);
        if (a.isPresent()) {
            if (reset) {
                // The gap below starts at the old mark, which its reader took before this.
                marks.forgetMark(source);
            }
            for (Gap g : gaps) {
                marks.recordGap(source, g.key(), g.from(), g.to(), g.records(), g.reason());
            }
            if (end != null) {
                // The losses go first, so a reader that sees the new mark also sees what it skips.
                recordLosses(source, page);
                if (end.watermark() != null) {
                    marks.markCaughtUp(source, end.watermark());
                }
            }
        }
        return a;
    }

    /**
     * Every page carries the file's whole loss history, and loss ids only grow within a file, so only losses past the
     * highest one already recorded are written.
     */
    private void recordLosses(String source, GatewayLedger.Page page) {
        long recorded = marks.lossesRecordedThrough(source, page.ledgerId()).orElse(0);
        for (GatewayLedger.Loss l : page.losses()) {
            if (l.id() > recorded) {
                marks.recordGap(source, page.ledgerId() + ":" + l.id(), OffsetDateTime.parse(l.from()),
                        OffsetDateTime.parse(l.to()), l.records() < 0 ? null : l.records(), l.reason());
            }
        }
    }
}
