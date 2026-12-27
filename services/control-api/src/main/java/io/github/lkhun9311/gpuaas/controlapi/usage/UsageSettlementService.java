package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties;
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.IngestMarks;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SettleUsageUseCase;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.Settlements;
import java.math.BigDecimal;
import java.time.OffsetDateTime;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/** The rules a decision has to meet; the database keeps the first of two on the same thing. */
@Service
public class UsageSettlementService implements SettleUsageUseCase {

    /** Billing keeps an invoice line at this scale, so a finer amount would have to be rounded there. */
    private static final int MAX_SCALE = 12;

    /** A decision cannot be taken back, so one that is off by orders of magnitude is refused. */
    private static final BigDecimal MAX_ADJUSTMENT = BigDecimal.valueOf(1_000_000);

    private static final int MAX_REASON = 500;

    private final TenantService tenants;
    private final IngestMarks marks;
    private final Settlements settlements;
    private final AuditLog audit;
    private final List<String> sources;

    public UsageSettlementService(TenantService tenants, IngestMarks marks, Settlements settlements, AuditLog audit,
            ControlApiProperties props) {
        this.tenants = tenants;
        this.marks = marks;
        this.settlements = settlements;
        this.audit = audit;
        this.sources = props.usage().sourceNames();
    }

    @Override
    @Transactional
    public Settlement settle(Caller caller, String tenant, Decision decision) {
        Decision d = checked(decision);
        // Both bounds are the caller's own, because a defaulted one would settle a window no invoice has.
        UsageWindow window = UsageWindow.of(d.from(), d.to());
        if (!window.isKeptExactly()) {
            throw new InvalidRequestException("from and to have at most 6 decimal places in their seconds");
        }
        tenants.require(tenant);
        if (d.gapKey() != null) {
            requireSettleable(d, window);
        }
        Settlement s = settlements.add(caller, tenant, window, d)
                .orElseThrow(() -> new SettlementConflictException("this was already settled for the window; a decision is never replaced"));
        audit.record(caller, "usage.settle", tenant, "usage_settlement", Long.toString(s.id()), detail(d));
        return s;
    }

    @Override
    public List<Settlement> settlements(String tenant, OffsetDateTime from, OffsetDateTime to) {
        tenants.require(tenant);
        return settlements.of(tenant, UsageWindow.of(from, to));
    }

    @Override
    public List<UsageGap> gaps(String tenant, OffsetDateTime from, OffsetDateTime to) {
        tenants.require(tenant);
        UsageWindow w = UsageWindow.of(from, to);
        return marks.gaps(sources, w.from(), w.to());
    }

    private void requireSettleable(Decision d, UsageWindow window) {
        // A gap of a source no longer configured holds no window, so a decision on it would never be used.
        UsageGap gap = marks.gap(d.source(), d.gapKey()).filter(g -> sources.contains(g.source()))
                .orElseThrow(() -> new NotFoundException("no configured source has this gap"));
        if (gap.to() == null) {
            throw new SettlementConflictException("the gap has no end yet, so what it covers is not known");
        }
        if (!gap.from().isBefore(window.to()) || !gap.to().isAfter(window.from())) {
            throw new InvalidRequestException("the gap does not overlap the window");
        }
    }

    private static Decision checked(Decision d) {
        boolean gap = d.source() != null && d.gapKey() != null;
        boolean anyGap = d.source() != null || d.gapKey() != null;
        if (gap != anyGap || gap == (d.uncountedRequests() != null)) {
            throw new InvalidRequestException("name one thing to settle: source and gapKey, or uncountedRequests");
        }
        if (d.uncountedRequests() != null && d.uncountedRequests() < 1) {
            throw new InvalidRequestException("uncountedRequests must be at least 1");
        }
        if (d.from() == null || d.to() == null) {
            throw new InvalidRequestException("from and to are required, and are the invoice's own window");
        }
        if (d.adjustment() == null || !"USD".equals(d.unit())) {
            throw new InvalidRequestException("adjustment is the amount to add and unit must say USD; to write the usage off, state 0");
        }
        // The order matters: the scale of a huge exponent is compared here before anything expands its digits.
        BigDecimal amount = d.adjustment().stripTrailingZeros();
        if (amount.scale() > MAX_SCALE || amount.signum() < 0 || amount.compareTo(MAX_ADJUSTMENT) > 0) {
            throw new InvalidRequestException(
                    "adjustment has at most " + MAX_SCALE + " decimal places and is between 0 and " + MAX_ADJUSTMENT);
        }
        String reason = d.reason() == null ? "" : d.reason().strip();
        if (reason.isEmpty() || reason.length() > MAX_REASON || reason.chars().anyMatch(Character::isISOControl)) {
            throw new InvalidRequestException("reason is one line of 1 to " + MAX_REASON + " characters");
        }
        return new Decision(d.source(), d.gapKey(), d.uncountedRequests(), d.from(), d.to(),
                amount.setScale(Math.max(amount.scale(), 0)), d.unit(), reason);
    }

    private static Map<String, Object> detail(Decision d) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("from", d.from().toString());
        m.put("to", d.to().toString());
        if (d.gapKey() != null) {
            m.put("source", d.source());
            m.put("gapKey", d.gapKey());
        } else {
            m.put("uncountedRequests", d.uncountedRequests());
        }
        m.put("adjustment", d.adjustment().toPlainString());
        m.put("unit", d.unit());
        m.put("reason", d.reason());
        return m;
    }
}
