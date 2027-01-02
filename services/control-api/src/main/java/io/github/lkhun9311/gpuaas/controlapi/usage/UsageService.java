package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.CachedInputQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.PullUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReconcileUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.Settlements;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.UsageRecordReader;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.TreeSet;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Isolation;
import org.springframework.transaction.annotation.Transactional;

/**
 * The usage use cases behind the ports both front ends call.
 * The reconciliation was in the REST controller; it moved here so that a second front end could not copy it.
 */
@Service
public class UsageService implements TenantUsageQuery, ReconcileUsageUseCase, PullUsageUseCase {

    private final TenantService tenants;
    private final UsageLedger ledger;
    private final UsagePuller puller;
    private final GatewayUsageClient gateway;
    private final UsageSources sources;
    private final UsageRecordReader reader;
    private final IngestMarks marks;
    private final Settlements settlements;
    private final CachedInputQuery cached;

    public UsageService(TenantService tenants, UsageLedger ledger, UsagePuller puller, GatewayUsageClient gateway,
            UsageSources sources, UsageRecordReader reader, IngestMarks marks, Settlements settlements,
            CachedInputQuery cached) {
        this.cached = cached;
        this.settlements = settlements;
        this.reader = reader;
        this.marks = marks;
        this.tenants = tenants;
        this.ledger = ledger;
        this.puller = puller;
        this.gateway = gateway;
        this.sources = sources;
    }

    /**
     * One snapshot for the totals and the cached input.
     * A pull that commits between the two reads would otherwise show more rows that report their cache than there are requests.
     */
    @Override
    @Transactional(readOnly = true, isolation = Isolation.REPEATABLE_READ)
    public TenantUsage usage(String tenant, OffsetDateTime from, OffsetDateTime to) {
        tenants.require(tenant);
        UsageWindow w = UsageWindow.of(from, to);
        return new TenantUsage(tenant, w.from(), w.to(), ledger.totals(tenant, w.from(), w.to()),
                cached.cachedInput(tenant, w));
    }

    /**
     * One snapshot for the sources, their marks, the gaps and the rows.
     * A pull records a new replica and then moves the marks of the others, so an answer that listed the sources before
     * it and read the marks after it would call a window complete that the new replica may have rows in.
     */
    @Override
    @Transactional(readOnly = true, isolation = Isolation.REPEATABLE_READ)
    public MarkedUsage markedUsage(String tenant, OffsetDateTime from, OffsetDateTime to) {
        tenants.require(tenant);
        // Every source, not only those that served this tenant before: any of them may hold its next row.
        OffsetDateTime mark = marks.ingestedThrough(sources.holding()).orElse(null);
        List<String> known = sources.known();
        TenantUsage u = usage(tenant, from, to);
        // A gap overlapping the window holds the answer at its start: rows of that span may be missing, and no later
        // mark brings them back.
        OffsetDateTime gap = marks.gapStart(known, u.from(), u.to()).orElse(null);
        if (mark != null && gap != null && gap.isBefore(mark)) {
            return settled(u, gap, mark, known);
        }
        return new MarkedUsage(u, mark, null, decisions(u).stream().filter(s -> s.gapKey() == null).toList());
    }

    /**
     * The answer for a window a gap holds at {@code held}, with how far it reaches once the settled gaps are passed over.
     * The gap still sets the ingested-through time, so a reader that knows no settlements finds the window as incomplete
     * as it was.
     */
    private MarkedUsage settled(TenantUsage u, OffsetDateTime held, OffsetDateTime mark, List<String> known) {
        List<Settlement> decisions = decisions(u);
        List<UsageGap> gaps = marks.gaps(known, u.from(), u.to());
        OffsetDateTime through = gaps.stream()
                .filter(g -> decisions.stream().noneMatch(s -> s.settles(g)))
                .map(UsageGap::from).findFirst().filter(mark::isAfter).orElse(mark);
        List<UsageGap> passed = gaps.stream().filter(g -> g.from().isBefore(through)).toList();
        List<Settlement> used = decisions.stream()
                .filter(s -> s.gapKey() == null || passed.stream().anyMatch(s::settles))
                .toList();
        return new MarkedUsage(u, held, passed.isEmpty() ? null : through, used);
    }

    private List<Settlement> decisions(TenantUsage u) {
        return settlements.of(u.tenant(), new UsageWindow(u.from(), u.to()));
    }

    @Override
    public List<UsageRecord> records(String tenant, UsageWindow window, UsagePosition after, int limit) {
        tenants.require(tenant);
        return reader.records(tenant, window.from(), window.to(), after, limit);
    }

    @Override
    public UsagePuller.Pass pull(String source) {
        return puller.pull(source(source));
    }

    @Override
    public Reconciliation reconcile(String source, OffsetDateTime from, OffsetDateTime to) {
        ControlApiProperties.Source s = source(source);
        UsageWindow w = UsageWindow.of(from, to);
        puller.pull(s);
        GatewayLedger.Report rep = gateway.report(s, w.from(), w.to());
        Map<String, GatewayLedger.TenantTotals> gw = new TreeMap<>();
        rep.tenants().forEach(t -> gw.put(t.tenant(), t));
        Map<String, UsageLedger.TenantTotals> ours = new TreeMap<>();
        ledger.bySource(s.name(), w.from(), w.to()).forEach(t -> ours.put(t.tenant(), t));
        TreeSet<String> names = new TreeSet<>(gw.keySet());
        names.addAll(ours.keySet());
        List<ReconciledTenant> rows = new ArrayList<>();
        boolean all = true;
        for (String n : names) {
            GatewayLedger.TenantTotals g = gw.getOrDefault(n, new GatewayLedger.TenantTotals(n, 0, 0, 0));
            UsageLedger.TenantTotals o = ours.getOrDefault(n, new UsageLedger.TenantTotals(n, 0, 0, 0));
            boolean m = g.requests() == o.requests() && g.inputTokens() == o.inputTokens()
                    && g.outputTokens() == o.outputTokens();
            all &= m;
            rows.add(new ReconciledTenant(n, g.requests(), o.requests(), g.inputTokens(), o.inputTokens(),
                    g.outputTokens(), o.outputTokens(), m));
        }
        return new Reconciliation(s.name(), w.from(), w.to(), all, rep.lostRecords(), ledger.conflicts(s.name()),
                rows);
    }

    private ControlApiProperties.Source source(String name) {
        return sources.find(name).orElseThrow(() -> new UnknownSourceException("no usage source " + name));
    }
}
