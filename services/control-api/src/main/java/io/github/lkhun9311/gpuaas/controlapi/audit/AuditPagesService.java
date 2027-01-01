package io.github.lkhun9311.gpuaas.controlapi.audit;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.lkhun9311.gpuaas.controlapi.audit.port.AuditPages;
import io.github.lkhun9311.gpuaas.controlapi.audit.port.AuditPagesQuery;
import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.tenant.TenantService;
import java.math.BigDecimal;
import java.util.List;
import java.util.function.ToLongFunction;
import java.util.stream.Collectors;
import java.util.stream.StreamSupport;
import org.springframework.stereotype.Service;

/**
 * Pages of the audit log, and the one place that decides what of an entry a tenant may see.
 *
 * <p>A tenant's entry is made from named fields and nothing is copied whole, so a field added to an entry later is
 * shown to nobody until it is named here.
 */
@Service
public class AuditPagesService implements AuditPagesQuery {

    /** What a tenant is shown; the design document says why each other action is left out. */
    static final List<String> SHOWN = List.of("tenant.create", "key.issue", "key.revoke", "usage.settle", "budget.set",
            "release.outcome");

    private static final int MAX_LIMIT = 200;

    private static final String SERVICE_ACCOUNT = "system:serviceaccount:";

    private final AuditPages pages;
    private final TenantService tenants;
    private final ObjectMapper json;

    public AuditPagesService(AuditPages pages, TenantService tenants, ObjectMapper json) {
        this.pages = pages;
        this.tenants = tenants;
        this.json = json;
    }

    @Override
    public TenantPage ofTenant(Caller caller, String tenant, Long before, int limit) {
        long from = cursor(before, limit);
        tenants.require(tenant);
        // One more than asked for says whether another page follows.
        List<AuditPages.Row> rows = pages.ofTenant(tenant, SHOWN, from, limit + 1);
        return new TenantPage(first(rows, limit).stream().map(r -> entry(caller, r)).toList(),
                next(rows, limit, AuditPages.Row::position));
    }

    @Override
    public Page ofEveryone(Long before, int limit) {
        List<AuditLog.Entry> rows = pages.ofEveryone(cursor(before, limit), limit + 1);
        return new Page(first(rows, limit), next(rows, limit, AuditLog.Entry::id));
    }

    private static long cursor(Long before, int limit) {
        if (limit < 1 || limit > MAX_LIMIT) {
            throw new InvalidRequestException("limit must be from 1 to " + MAX_LIMIT);
        }
        if (before != null && before < 1) {
            throw new InvalidRequestException("before must be at least 1");
        }
        return before == null ? Long.MAX_VALUE : before;
    }

    private static <T> List<T> first(List<T> rows, int limit) {
        return rows.subList(0, Math.min(rows.size(), limit));
    }

    private static <T> Long next(List<T> rows, int limit, ToLongFunction<T> cursor) {
        return rows.size() > limit ? cursor.applyAsLong(rows.get(limit - 1)) : null;
    }

    private TenantEntry entry(Caller caller, AuditPages.Row r) {
        JsonNode d = detail(r);
        ActorKind kind = r.actor().equals(caller.name()) ? ActorKind.YOU
                : "ADMIN".equals(r.actorRole()) ? ActorKind.ADMINISTRATOR : ActorKind.MEMBER;
        return new TenantEntry(r.position(), r.at(), r.action(), kind,
                kind == ActorKind.ADMINISTRATOR ? null : account(r.actor()), target(r, d), words(r.action(), d));
    }

    private JsonNode detail(AuditPages.Row r) {
        try {
            return json.readTree(r.detail());
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("an audit entry's detail is not JSON", e);
        }
    }

    /**
     * The account without its issuer, whose address can name the cluster, and a service account without its namespace.
     * A token caller's name is its issuer, a hash sign and its subject, and an issuer's address holds no hash sign.
     */
    private static String account(String actor) {
        String subject = actor.substring(actor.indexOf('#') + 1);
        return subject.startsWith(SERVICE_ACCOUNT)
                ? "service account " + subject.substring(subject.lastIndexOf(':') + 1)
                : subject;
    }

    private static String target(AuditPages.Row r, JsonNode d) {
        return switch (r.action()) {
            case "key.issue", "key.revoke" -> r.targetId();
            // Only a call that read the object was allowed in its namespace; any other may have named somebody else's.
            case "release.outcome" -> read(d) ? d.path("name").asText() : null;
            default -> null;
        };
    }

    /** Whether the call got as far as reading the deployment, which it may do only in the tenant's own namespace. */
    private static boolean read(JsonNode release) {
        return !release.path("uid").asText("").isEmpty();
    }

    private static String words(String action, JsonNode d) {
        return switch (action) {
            case "key.issue" -> "For " + StreamSupport.stream(d.path("scopes").spliterator(), false).map(JsonNode::asText)
                    .collect(Collectors.joining(", ")) + ".";
            case "usage.settle" -> settlement(d);
            case "budget.set" -> budget(d.path("monthlyUsd").asText());
            case "release.outcome" -> release(d);
            default -> null;
        };
    }

    private static String budget(String monthlyUsd) {
        return monthlyUsd.isEmpty() ? "Took the monthly budget away." : "Set the monthly budget to " + monthlyUsd + " USD.";
    }

    private static String settlement(JsonNode d) {
        String window = " for " + d.path("from").asText() + " to " + d.path("to").asText() + ".";
        String amount = d.path("adjustment").asText("0");
        return new BigDecimal(amount).signum() == 0
                ? "Accepted the usage as it was recorded" + window
                : "Added " + amount + " " + d.path("unit").asText() + window;
    }

    private static String release(JsonNode d) {
        // A call that never read the deployment may carry the name of a release that is not this tenant's.
        String id = read(d) ? d.path("to").path("releaseId").asText("") : "";
        String what = ("ROLLBACK".equals(d.path("kind").asText()) ? "Rollback" : "Release") + (id.isEmpty() ? "" : " " + id);
        return what + switch (d.path("effect").asText()) {
            case "APPLIED" -> ": applied.";
            case "REPLAYED" -> ": it had been applied before, and nothing was done again.";
            case "NOT_APPLIED" -> ": refused, and nothing was changed.";
            default -> ": nobody can tell whether it was applied.";
        };
    }
}
