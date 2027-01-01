package io.github.lkhun9311.gpuaas.controlapi.usage;

import io.github.lkhun9311.gpuaas.controlapi.audit.AuditLog;
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SourceRegistry;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.UsageSourcesUseCase;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import org.springframework.stereotype.Service;
import org.springframework.transaction.annotation.Transactional;

/** Lists the usage sources and retires the ones that are gone. */
@Service
public class UsageSourceService implements UsageSourcesUseCase {

    private static final int MAX_REASON = 500;

    private final UsageSources sources;
    private final SourceRegistry registry;
    private final AuditLog audit;

    public UsageSourceService(UsageSources sources, SourceRegistry registry, AuditLog audit) {
        this.sources = sources;
        this.registry = registry;
        this.audit = audit;
    }

    @Override
    public List<UsageSource> sources() {
        List<UsageSource> out = new ArrayList<>();
        Set<String> met = new HashSet<>();
        for (SourceRegistry.Entry e : registry.all()) {
            met.add(e.source());
            out.add(state(e));
        }
        // A configured source no pass has met yet holds invoices as much as any other.
        for (String name : sources.holding()) {
            if (!met.contains(name)) {
                out.add(new UsageSource(name, true, true, null, null));
            }
        }
        return out;
    }

    @Override
    @Transactional
    public UsageSource retire(Caller caller, String source, Retirement retirement) {
        OffsetDateTime stoppedAt = retirement.stoppedAt();
        if (stoppedAt == null || stoppedAt.isAfter(OffsetDateTime.now())) {
            throw new InvalidRequestException("stoppedAt is required, and is the time after which the replica served nothing");
        }
        // Rounded, it could end the gap before the last row it has to cover.
        if (stoppedAt.getNano() % 1000 != 0) {
            throw new InvalidRequestException("stoppedAt has at most 6 decimal places in its seconds");
        }
        String reason = retirement.reason() == null ? "" : retirement.reason().strip();
        if (reason.isEmpty() || reason.length() > MAX_REASON || reason.chars().anyMatch(Character::isISOControl)) {
            throw new InvalidRequestException("reason is one line of 1 to " + MAX_REASON + " characters");
        }
        if (sources.isConfigured(source)) {
            throw new SourceConflictException("the source is configured, so it is still read; lower the replica count first");
        }
        SourceRegistry.Entry e = registry.lock(source).orElseThrow(() -> new NotFoundException("no usage source " + source));
        if (e.stoppedAt() != null) {
            throw new SourceConflictException("the source was already retired");
        }
        if (sources.stillExists(source)) {
            throw new SourceConflictException("the replica still has an address, so it may be serving; scale it down first");
        }
        if (e.lastEnded() != null && !e.lastEnded().isBefore(stoppedAt)) {
            throw new SourceConflictException("a request of this source ended at " + e.lastEnded() + ", so it had not stopped by then");
        }
        registry.retire(source, stoppedAt);
        audit.record(caller, "usage.source.retire", null, "usage_source", source,
                Map.of("stoppedAt", stoppedAt.toString(), "reason", reason));
        return new UsageSource(source, false, false, e.caughtUp(), stoppedAt);
    }

    private UsageSource state(SourceRegistry.Entry e) {
        boolean configured = sources.isConfigured(e.source());
        // A retired source that is configured again holds at once, whether or not a pass has met it.
        return new UsageSource(e.source(), configured, configured || e.stoppedAt() == null, e.caughtUp(), e.stoppedAt());
    }
}
