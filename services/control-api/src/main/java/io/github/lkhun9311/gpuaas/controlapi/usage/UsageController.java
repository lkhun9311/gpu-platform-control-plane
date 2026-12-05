package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.github.lkhun9311.gpuaas.controlapi.web.ApiException;
import java.time.Duration;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.TreeSet;
import org.springframework.format.annotation.DateTimeFormat;
import org.springframework.http.HttpStatus;
import org.springframework.security.access.prepost.PreAuthorize;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

@RestController
public class UsageController {

    /** The gateway refuses a report window longer than this, so reconciliation asks for no more. */
    static final Duration MAX_WINDOW = Duration.ofDays(31);

    public record TenantUsage(String tenant, OffsetDateTime from, OffsetDateTime to, UsageLedger.Totals totals) {}

    /** One tenant's figures on both sides; a row matches when all three agree. */
    public record ReconciledTenant(
            String tenant,
            long gatewayRequests,
            long ledgerRequests,
            long gatewayInputTokens,
            long ledgerInputTokens,
            long gatewayOutputTokens,
            long ledgerOutputTokens,
            boolean matched) {}

    /**
     * The gateway's report against this ledger for one source and window.
     *
     * @param gatewayLostRecords records the gateway itself could not write, which neither side can count
     * @param conflicts entries that arrived twice with different content, over the source's whole history
     */
    public record Reconciliation(
            String source,
            OffsetDateTime from,
            OffsetDateTime to,
            boolean matched,
            long gatewayLostRecords,
            long conflicts,
            List<ReconciledTenant> tenants) {}

    private final TenantService tenants;
    private final UsageLedger ledger;
    private final UsagePuller puller;
    private final GatewayUsageClient gateway;
    private final ControlApiProperties props;

    public UsageController(TenantService tenants, UsageLedger ledger, UsagePuller puller, GatewayUsageClient gateway,
            ControlApiProperties props) {
        this.tenants = tenants;
        this.ledger = ledger;
        this.puller = puller;
        this.gateway = gateway;
        this.props = props;
    }

    @GetMapping("/api/v1/tenants/{tenant}/usage")
    @PreAuthorize("@access.canRead(authentication, #tenant)")
    public TenantUsage usage(@PathVariable String tenant,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime from,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime to) {
        tenants.require(tenant);
        OffsetDateTime[] w = window(from, to);
        return new TenantUsage(tenant, w[0], w[1], ledger.totals(tenant, w[0], w[1]));
    }

    /** Pulls the source first, so a row the gateway wrote a moment ago is not reported as missing. */
    @PostMapping("/api/v1/usage/sources/{source}/pull")
    @PreAuthorize("@access.isAdmin(authentication)")
    public UsagePuller.Pass pull(@PathVariable String source) {
        return puller.pull(source(source));
    }

    @GetMapping("/api/v1/usage/reconciliation")
    @PreAuthorize("@access.isAdmin(authentication)")
    public Reconciliation reconcile(@RequestParam String source,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime from,
            @RequestParam(required = false) @DateTimeFormat(iso = DateTimeFormat.ISO.DATE_TIME) OffsetDateTime to) {
        ControlApiProperties.Source s = source(source);
        OffsetDateTime[] w = window(from, to);
        puller.pull(s);
        GatewayLedger.Report rep = gateway.report(s, w[0], w[1]);
        Map<String, GatewayLedger.TenantTotals> gw = new TreeMap<>();
        rep.tenants().forEach(t -> gw.put(t.tenant(), t));
        Map<String, UsageLedger.TenantTotals> ours = new TreeMap<>();
        ledger.bySource(s.name(), w[0], w[1]).forEach(t -> ours.put(t.tenant(), t));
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
        return new Reconciliation(s.name(), w[0], w[1], all, rep.lostRecords(), ledger.conflicts(s.name()), rows);
    }

    private ControlApiProperties.Source source(String name) {
        return props.usage().sources().stream()
                .filter(s -> s.name().equals(name))
                .findFirst()
                .orElseThrow(() -> new ApiException(HttpStatus.NOT_FOUND, "no usage source " + name));
    }

    private static OffsetDateTime[] window(OffsetDateTime from, OffsetDateTime to) {
        OffsetDateTime t = to == null ? OffsetDateTime.now(ZoneOffset.UTC) : to;
        OffsetDateTime f = from == null ? t.minusDays(1) : from;
        if (!f.isBefore(t)) {
            throw new ApiException(HttpStatus.BAD_REQUEST, "from must be before to");
        }
        if (Duration.between(f, t).compareTo(MAX_WINDOW) > 0) {
            throw new ApiException(HttpStatus.BAD_REQUEST, "the window is longer than 31 days; ask for it in parts");
        }
        return new OffsetDateTime[] {f, t};
    }
}
