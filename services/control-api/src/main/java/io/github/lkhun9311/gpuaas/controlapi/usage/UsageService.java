package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.PullUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.ReconcileUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.TenantUsageQuery;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.UsageRecordReader;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.TreeSet;
import org.springframework.stereotype.Service;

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
    private final ControlApiProperties props;
    private final UsageRecordReader reader;
    private final IngestMarks marks;

    public UsageService(TenantService tenants, UsageLedger ledger, UsagePuller puller, GatewayUsageClient gateway,
            ControlApiProperties props, UsageRecordReader reader, IngestMarks marks) {
        this.reader = reader;
        this.marks = marks;
        this.tenants = tenants;
        this.ledger = ledger;
        this.puller = puller;
        this.gateway = gateway;
        this.props = props;
    }

    @Override
    public TenantUsage usage(String tenant, OffsetDateTime from, OffsetDateTime to) {
        tenants.require(tenant);
        UsageWindow w = UsageWindow.of(from, to);
        return new TenantUsage(tenant, w.from(), w.to(), ledger.totals(tenant, w.from(), w.to()));
    }

    @Override
    public MarkedUsage markedUsage(String tenant, OffsetDateTime from, OffsetDateTime to) {
        tenants.require(tenant);
        // Every configured source, not only those that served this tenant before: any of them may hold its next row.
        List<String> sources = props.usage().sources().stream().map(ControlApiProperties.Source::name).toList();
        OffsetDateTime mark = marks.ingestedThrough(sources).orElse(null);
        TenantUsage u = usage(tenant, from, to);
        // A gap overlapping the window holds the answer at its start: rows of that span may be missing, and no later
        // mark brings them back.
        OffsetDateTime gap = marks.gapStart(sources, u.from(), u.to()).orElse(null);
        if (mark != null && gap != null && gap.isBefore(mark)) {
            mark = gap;
        }
        return new MarkedUsage(u, mark);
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
        return props.usage().sources().stream()
                .filter(s -> s.name().equals(name))
                .findFirst()
                .orElseThrow(() -> new UnknownSourceException("no usage source " + name));
    }
}
