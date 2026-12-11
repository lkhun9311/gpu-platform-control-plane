package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import java.time.Clock;
import java.time.OffsetDateTime;
import java.util.Optional;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Autowired;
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

    /** What one pass over one source did. */
    public record Pass(int pages, int inserted, int duplicates, int conflicts, int resets) {}

    private final ControlApiProperties props;
    private final GatewayUsageClient gateway;
    private final UsageLedger ledger;

    private final IngestMarks marks;
    private final Clock clock;

    @Autowired
    public UsagePuller(ControlApiProperties props, GatewayUsageClient gateway, UsageLedger ledger, IngestMarks marks) {
        this(props, gateway, ledger, marks, Clock.systemUTC());
    }

    /** @param clock what the caught-up mark is read from; a test passes its own to place the mark */
    public UsagePuller(ControlApiProperties props, GatewayUsageClient gateway, UsageLedger ledger, IngestMarks marks,
            Clock clock) {
        this.props = props;
        this.gateway = gateway;
        this.ledger = ledger;
        this.marks = marks;
        this.clock = clock;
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
     * in {@link UsageLedger#appendPage}.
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
            // Taken before the request, so a page that turns out to be the ledger's end covers every row stored by then.
            OffsetDateTime asked = OffsetDateTime.now(clock);
            GatewayLedger.Page page = gateway.page(source, after, props.usage().pageSize());
            boolean reset = false;
            // A different ledger file, or one whose rows stop below the cursor, was renumbered from 1: the gateway's
            // volume was replaced or every row aged out.
            // Reading it from 0 again is safe because every row is keyed by its entry id.
            if (cursor != null && (!cursor.ledgerId().equals(page.ledgerId()) || page.maxSeq() < cursor.lastSeq())) {
                log.warn("usage ledger of {} was replaced (id {} -> {}, max seq {} below cursor {}); reading it from 0",
                        source.name(), cursor.ledgerId(), page.ledgerId(), page.maxSeq(), cursor.lastSeq());
                asked = OffsetDateTime.now(clock);
                page = gateway.page(source, 0, props.usage().pageSize());
                reset = true;
            }
            pages++;
            Optional<UsageLedger.Appended> a = ledger.appendPage(source.name(), cursor, page, reset);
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
                marks.markCaughtUp(source.name(), asked);
                break;
            }
        }
        return new Pass(pages, inserted, duplicates, conflicts, resets);
    }
}
