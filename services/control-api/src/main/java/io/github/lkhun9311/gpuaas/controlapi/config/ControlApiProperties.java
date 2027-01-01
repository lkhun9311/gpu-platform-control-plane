package io.github.lkhun9311.gpuaas.controlapi.config;

import jakarta.validation.Valid;
import jakarta.validation.constraints.Min;
import jakarta.validation.constraints.NotBlank;
import jakarta.validation.constraints.NotNull;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Optional;
import java.util.Set;
import org.springframework.boot.context.properties.ConfigurationProperties;
import org.springframework.validation.annotation.Validated;

/**
 * Settings of the control API.
 *
 * @param users the accounts allowed to call the API, each with one role and, unless admin, one tenant
 * @param keySnapshot where the gateway's key Secret lives and how often it is rewritten from the database
 * @param usage the gateway ledgers to copy and how often
 */
@Validated
@ConfigurationProperties(prefix = "control-api")
public record ControlApiProperties(
        @Valid List<User> users,
        @Valid @NotNull KeySnapshot keySnapshot,
        @Valid @NotNull Usage usage) {

    public ControlApiProperties {
        users = users == null ? List.of() : List.copyOf(users);
    }

    /**
     * One account.
     *
     * @param password a Spring Security encoded password, such as {bcrypt}..., never a plain one
     * @param tenant the one tenant a tenant-admin or viewer acts on; empty for an admin
     */
    public record User(@NotBlank String name, @NotBlank String password, @NotNull Role role, String tenant) {}

    /**
     * The gateway's key Secret.
     *
     * @param enabled false leaves the Secret alone, for tests and for a database-only deployment
     * @param resync how often the Secret is rewritten from the database even with no change, which repairs a write that
     *     failed or was overwritten by hand
     */
    public record KeySnapshot(
            boolean enabled, @NotBlank String namespace, @NotBlank String secretName, @NotNull Duration resync) {}

    /**
     * The gateway ledgers to copy.
     *
     * @param sources gateways with an address of their own; once made, it also holds each replica of replicatedSources
     * @param replicatedSources gateways that run as several replicas, each with a ledger of its own
     * @param pageSize how many rows one pull asks for
     */
    public record Usage(@Valid List<Source> sources, @Valid List<ReplicatedSource> replicatedSources, @NotNull Duration pullInterval, int pageSize) {

        /** The gateway refuses a page above this (MaxExportLimit in internal/usage/export.go). */
        public static final int MAX_PAGE_SIZE = 5000;

        public Usage {
            replicatedSources = replicatedSources == null ? List.of() : List.copyOf(replicatedSources);
            List<Source> each = new ArrayList<>(sources == null ? List.of() : sources);
            for (ReplicatedSource r : replicatedSources) {
                for (int i = 0; i < r.replicas(); i++) {
                    each.add(r.replica(i));
                }
            }
            // Two ledgers under one name would share a cursor, and each would read as a replacement of the other.
            Set<String> names = new HashSet<>();
            for (Source s : each) {
                if (s.name() != null && !names.add(s.name())) {
                    throw new IllegalArgumentException("control-api.usage names the source " + s.name() + " twice");
                }
            }
            // The same holds for a replica that does not run yet: scaled up into a taken name, it would never be read.
            for (ReplicatedSource r : replicatedSources) {
                for (Source s : each) {
                    if (s.name() != null && r.replicaNamed(s.name()).filter(own -> !own.equals(s)).isPresent()) {
                        throw new IllegalArgumentException("control-api.usage names the source " + s.name() + ", which is a replica of "
                                + r.name());
                    }
                }
            }
            sources = List.copyOf(each);
            if (pageSize <= 0) {
                pageSize = 1000;
            }
            // A larger page would be refused on every pull, and the copy would stop for good while looking configured.
            if (pageSize > MAX_PAGE_SIZE) {
                throw new IllegalArgumentException(
                        "control-api.usage.page-size is " + pageSize + "; the gateway serves at most " + MAX_PAGE_SIZE);
            }
        }

        public List<String> sourceNames() {
            return sources.stream().map(Source::name).toList();
        }
    }

    /**
     * One gateway ledger.
     *
     * @param name what the copied rows are labelled with; it must stay the same for the same gateway
     * @param url the gateway's metrics port, which serves /usage and /usage/records
     * @param tokenFile the file holding the bearer token those endpoints demand
     */
    public record Source(@NotBlank String name, @NotBlank String url, @NotBlank String tokenFile) {}

    /**
     * A gateway run as a StatefulSet, one ledger per replica.
     * Replica i is the source name-i, which is also its Pod's name.
     *
     * @param name the StatefulSet's name; it must stay the same, because the copied rows are labelled with it
     * @param replicas how many there are; more that exist are found and read too, and one removed keeps holding invoices
     *     until it is retired
     * @param url one replica's metrics port, with {replica} where its name goes, as in http://{replica}.gateway-replicas:8081
     * @param tokenFile the file holding the bearer token every replica demands
     */
    public record ReplicatedSource(@NotBlank String name, @Min(1) int replicas, @NotBlank String url, @NotBlank String tokenFile) {

        private static final String REPLICA = "{replica}";
        /** The replica's name is the first label, so that the rest is the Service whose addresses are all replicas. */
        private static final String REPLICA_LABEL = "://" + REPLICA + ".";

        public ReplicatedSource {
            // Without it every replica would be read at one address, and a Service there answers with any one's ledger.
            if (url != null && !url.contains(REPLICA_LABEL)) {
                throw new IllegalArgumentException(
                        "control-api.usage.replicated-sources url " + url + " has no host of the form " + REPLICA + ".service");
            }
        }

        public Source replica(int ordinal) {
            String pod = name + "-" + ordinal;
            return new Source(pod, url == null ? null : url.replace(REPLICA, pod), tokenFile);
        }

        /** The Service in front of every replica, only to be asked for its addresses. */
        public String service() {
            return url.replace(REPLICA_LABEL, "://");
        }

        /** The replica whose source is called source, or empty when that is not a name this StatefulSet gives. */
        public Optional<Source> replicaNamed(String source) {
            if (!source.startsWith(name + "-")) {
                return Optional.empty();
            }
            String ordinal = source.substring(name.length() + 1);
            return ordinal.matches("0|[1-9][0-9]{0,8}") ? Optional.of(replica(Integer.parseInt(ordinal))) : Optional.empty();
        }
    }
}
