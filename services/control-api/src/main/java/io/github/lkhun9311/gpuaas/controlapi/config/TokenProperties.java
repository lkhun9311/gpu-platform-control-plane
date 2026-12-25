package io.github.lkhun9311.gpuaas.controlapi.config;

import jakarta.validation.Valid;
import jakarta.validation.constraints.NotBlank;
import jakarta.validation.constraints.NotNull;
import java.util.List;
import org.springframework.boot.context.properties.ConfigurationProperties;
import org.springframework.validation.annotation.Validated;

/**
 * Whose signed tokens name a caller, and which caller each names.
 *
 * @param issuers none refuses every token
 */
@Validated
@ConfigurationProperties(prefix = "control-api.tokens")
public record TokenProperties(@Valid List<Issuer> issuers) {

    public TokenProperties {
        issuers = issuers == null ? List.of() : List.copyOf(issuers);
    }

    /**
     * One issuer and the callers it may speak for.
     * The callers sit under their issuer because a subject is unique only within one, and an issuer trusted for a CI
     * pipeline must not be able to name a tenant's administrator from another.
     *
     * @param issuer the exact {@code iss} its tokens carry
     * @param kind what its callers are; a binding of another shape stops the start
     * @param audience the {@code aud} a token must carry, so one minted for another service is not accepted here
     * @param jwkSetUri where the issuer publishes its keys, https only; empty when they are read from a file
     * @param jwkSetFile a JWK set on disk, for an issuer whose keys the control API cannot fetch, such as a kind
     *     cluster's; empty when they are fetched
     */
    public record Issuer(
            @NotBlank String issuer,
            @NotNull CallerKind kind,
            @NotBlank String audience,
            String jwkSetUri,
            String jwkSetFile,
            @Valid List<TokenCaller> callers) {

        public Issuer {
            callers = callers == null ? List.of() : List.copyOf(callers);
        }
    }

    /**
     * What one subject may act as.
     *
     * @param subject the exact {@code sub}; there are no patterns, so a new branch or account is a deliberate entry
     * @param tenant the one tenant a tenant-admin or viewer acts on; empty for a role that acts across tenants
     * @param claims further claims the token must carry, each with exactly this value
     */
    public record TokenCaller(@NotBlank String subject, @NotNull Role role, String tenant, @Valid List<RequiredClaim> claims) {

        public TokenCaller {
            claims = claims == null ? List.of() : List.copyOf(claims);
        }
    }

    /** A pair and not a map entry, because relaxed binding drops the underscore of a map key such as job_workflow_ref. */
    public record RequiredClaim(@NotBlank String name, @NotBlank String value) {}
}
