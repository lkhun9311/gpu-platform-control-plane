package io.github.lkhun9311.gpuaas.controlapi.security;

import com.nimbusds.jose.JWSAlgorithm;
import com.nimbusds.jose.KeySourceException;
import com.nimbusds.jose.jwk.JWKSet;
import com.nimbusds.jose.jwk.source.JWKSource;
import com.nimbusds.jose.jwk.source.JWKSourceBuilder;
import com.nimbusds.jose.proc.JWSVerificationKeySelector;
import com.nimbusds.jose.proc.SecurityContext;
import com.nimbusds.jose.util.DefaultResourceRetriever;
import com.nimbusds.jose.util.Resource;
import com.nimbusds.jose.util.ResourceRetriever;
import com.nimbusds.jwt.JWTClaimsSet;
import com.nimbusds.jwt.JWTParser;
import com.nimbusds.jwt.proc.DefaultJWTProcessor;
import io.github.lkhun9311.gpuaas.controlapi.config.CallerKind;
import io.github.lkhun9311.gpuaas.controlapi.config.TokenProperties;
import java.io.IOException;
import java.net.URI;
import java.net.URL;
import java.nio.file.Path;
import java.text.ParseException;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.FutureTask;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.security.access.AccessDeniedException;
import org.springframework.security.authentication.AuthenticationServiceException;
import org.springframework.security.authentication.BadCredentialsException;
import org.springframework.security.oauth2.core.DelegatingOAuth2TokenValidator;
import org.springframework.security.oauth2.core.OAuth2Error;
import org.springframework.security.oauth2.core.OAuth2TokenValidator;
import org.springframework.security.oauth2.core.OAuth2TokenValidatorResult;
import org.springframework.security.oauth2.jwt.BadJwtException;
import org.springframework.security.oauth2.jwt.Jwt;
import org.springframework.security.oauth2.jwt.JwtAudienceValidator;
import org.springframework.security.oauth2.jwt.JwtClaimValidator;
import org.springframework.security.oauth2.jwt.JwtException;
import org.springframework.security.oauth2.jwt.JwtIssuerValidator;
import org.springframework.security.oauth2.jwt.JwtTimestampValidator;
import org.springframework.security.oauth2.jwt.NimbusJwtDecoder;
import org.springframework.stereotype.Component;

/**
 * Turns a signed bearer token into the {@link Caller} it was configured to act as.
 *
 * <p>The tenant is never read from the token.
 * A CI platform and a Kubernetes apiserver say who a workload is and know nothing of tenants, so the control API's own
 * configuration says which tenant that workload acts for, and {@link Caller#bound} checks the pair as it does for a
 * password account.
 */
@Component
public class TokenCallers {

    private static final Logger log = LoggerFactory.getLogger(TokenCallers.class);

    /** How far the issuer's clock and this one may disagree; a setting, not a measurement. */
    static final Duration CLOCK_SKEW = Duration.ofSeconds(30);

    /**
     * Asymmetric only, and never taken from the token: the keys are public, so an algorithm that signs with what it
     * verifies with would let anyone holding them issue a token.
     */
    private static final Set<JWSAlgorithm> ALGORITHMS = Set.of(JWSAlgorithm.RS256, JWSAlgorithm.ES256);

    /** For the connection and for each read; an issuer that drips its answer is held to {@link #FETCH_LIMIT} instead. */
    private static final int FETCH_TIMEOUT_MILLIS = 2_000;

    /**
     * The longest one fetch of an issuer's keys may take, and the longest a call waits for a fetch another has begun.
     * A call can meet both, so their sum stays below the 10 s a call may last by default.
     */
    private static final Duration FETCH_LIMIT = Duration.ofSeconds(3);

    private static final Duration WAIT_LIMIT = Duration.ofSeconds(4);

    private static final int REASON_LIMIT = 300;

    private final Map<String, Issuer> byName = new HashMap<>();

    @Autowired
    public TokenCallers(TokenProperties props) {
        this(props, new DefaultResourceRetriever(
                FETCH_TIMEOUT_MILLIS, FETCH_TIMEOUT_MILLIS, JWKSourceBuilder.DEFAULT_HTTP_SIZE_LIMIT));
    }

    /** With the fetch of a key set given, so a test can stand in for an issuer that answers over the network. */
    TokenCallers(TokenProperties props, ResourceRetriever fetch) {
        for (TokenProperties.Issuer i : props.issuers()) {
            // It separates the issuer from the subject in a caller's name, and no issuer URL may carry a fragment.
            if (i.issuer().contains("#")) {
                throw new IllegalStateException("token issuer " + i.issuer() + " contains a #");
            }
            if (byName.put(i.issuer(), new Issuer(i.kind(), decoder(i, bounded(fetch)), callers(i))) != null) {
                throw new IllegalStateException("token issuer " + i.issuer() + " is listed twice");
            }
        }
    }

    private record Issuer(CallerKind kind, NimbusJwtDecoder decoder, Map<String, Bound> bySubject) {}

    private record Bound(Caller caller, List<TokenProperties.RequiredClaim> claims) {}

    /** False when no token can be accepted, because no issuer is configured. */
    public boolean configured() {
        return !byName.isEmpty();
    }

    /** True when a token caller goes by this name, which a password account must then not share. */
    public boolean names(String caller) {
        return byName.values().stream().flatMap(i -> i.bySubject().values().stream())
                .anyMatch(b -> b.caller().name().equals(caller));
    }

    /**
     * The caller a token stands for.
     *
     * @throws BadCredentialsException when the token does not prove who sent it
     * @throws AccessDeniedException when it does, and that identity is no caller of this API
     * @throws AuthenticationServiceException when the issuer's keys cannot be read, so nothing can be said of the token
     */
    public Caller authenticate(String token) {
        return authenticate(token, null);
    }

    /**
     * {@link #authenticate(String)} for a port that serves one kind of caller.
     *
     * @param only the kind whose issuers are accepted, or null for every kind
     */
    Caller authenticate(String token, CallerKind only) {
        // Read before the signature is checked and used only to choose whose keys to check it with; the decoder then
        // compares the issuer again, on the verified claims.
        Issuer issuer = byName.get(claimedIssuer(token));
        if (issuer == null) {
            throw new BadCredentialsException("the token names no configured issuer");
        }
        if (only != null && issuer.kind() != only) {
            throw new BadCredentialsException("the token's issuer names no caller of this port");
        }
        Jwt jwt = verified(issuer, token);
        Bound bound = issuer.bySubject().get(jwt.getSubject());
        if (bound == null || !bound.claims().stream().allMatch(c -> c.value().equals(jwt.getClaims().get(c.name())))) {
            // An operator who has to bind a workload needs its subject, which names an account of the cluster.
            // The subject of a person, or of a repository under someone's own name, says who it is and stays out.
            if (issuer.kind() == CallerKind.WORKLOAD) {
                log.warn("a valid token of {} for subject {} is bound to no caller", jwt.getClaimAsString("iss"), jwt.getSubject());
            } else {
                log.warn("a valid token of {} is bound to no caller; its subject is not logged", jwt.getClaimAsString("iss"));
            }
            throw new AccessDeniedException("this identity is bound to no caller");
        }
        return bound.caller();
    }

    /**
     * Why a token was refused, on one line of bounded length.
     * The JWT library quotes the token's header, which is read before the signature is checked, so this text can be
     * anything the sender chose.
     */
    public static String reason(Throwable refusal) {
        Set<String> messages = new LinkedHashSet<>();
        for (Throwable t = refusal; t != null; t = t.getCause()) {
            if (t.getMessage() != null) {
                messages.add(t.getMessage());
            }
        }
        // Everything but plain ASCII goes, because a log viewer may break a line at more than a line feed.
        String line = String.join(": ", messages).replaceAll("[^\\x20-\\x7e]", "?");
        return line.substring(0, Math.min(line.length(), REASON_LIMIT));
    }

    private static String claimedIssuer(String token) {
        try {
            JWTClaimsSet claims = JWTParser.parse(token).getJWTClaimsSet();
            return claims == null ? null : claims.getIssuer();
        } catch (ParseException | IllegalArgumentException e) {
            throw new BadCredentialsException("the token is not a JWT", e);
        }
    }

    private static Jwt verified(Issuer issuer, String token) {
        try {
            return issuer.decoder().decode(token);
        } catch (BadJwtException e) {
            throw new BadCredentialsException(e.getMessage(), e);
        } catch (JwtException e) {
            // A fetch held back by the rate limit ends here too: the key may be one the issuer has just begun to use.
            throw new AuthenticationServiceException("the issuer's keys cannot be read", e);
        }
    }

    private static NimbusJwtDecoder decoder(TokenProperties.Issuer i, ResourceRetriever fetch) {
        DefaultJWTProcessor<SecurityContext> processor = new DefaultJWTProcessor<>();
        processor.setJWSKeySelector(new JWSVerificationKeySelector<>(ALGORITHMS, keys(i, fetch)));
        // Nimbus checks times with a tolerance of its own; the validators below are the one place that decides.
        processor.setJWTClaimsSetVerifier((claims, context) -> {});
        NimbusJwtDecoder decoder = new NimbusJwtDecoder(processor);
        List<OAuth2TokenValidator<Jwt>> checks = new ArrayList<>(List.of(
                new JwtTimestampValidator(CLOCK_SKEW),
                // The timestamp validator accepts a token that carries no expiry, which would be good for ever.
                new JwtClaimValidator<>("exp", Objects::nonNull),
                new JwtIssuerValidator(i.issuer()),
                new JwtAudienceValidator(i.audience())));
        if (i.kind() == CallerKind.PERSON) {
            checks.add(jwt -> madeFor(i.audience(), jwt) ? OAuth2TokenValidatorResult.success()
                    : OAuth2TokenValidatorResult.failure(new OAuth2Error("invalid_token", "the token was not made for this client alone", null)));
        }
        decoder.setJwtValidator(new DelegatingOAuth2TokenValidator<>(checks));
        return decoder;
    }

    /**
     * Whether a sign-in token was made for this client and no other, as OpenID Connect asks (Core, "ID Token Validation").
     * A token of several audiences can be presented here by each of them, and {@code azp} says which client asked for it.
     * It is asked of people's tokens only, because an apiserver or a CI platform has no client and writes no {@code azp}.
     */
    private static boolean madeFor(String client, Jwt jwt) {
        Object party = jwt.getClaims().get("azp");
        return party == null ? jwt.getAudience().size() == 1 : client.equals(party);
    }

    private static JWKSource<SecurityContext> keys(TokenProperties.Issuer i, ResourceRetriever fetch) {
        boolean uri = i.jwkSetUri() != null && !i.jwkSetUri().isBlank();
        boolean file = i.jwkSetFile() != null && !i.jwkSetFile().isBlank();
        if (uri == file) {
            throw new IllegalStateException(
                    "token issuer " + i.issuer() + " needs a jwk-set-uri or a jwk-set-file, and not both");
        }
        if (file) {
            Path path = Path.of(i.jwkSetFile());
            JWKSource<SecurityContext> source = (selector, context) -> selector.select(load(path));
            try {
                load(path);
            } catch (KeySourceException e) {
                throw new IllegalStateException("token issuer " + i.issuer() + ": " + e.getMessage(), e);
            }
            return source;
        }
        // Keys fetched in plaintext could be replaced on the way, and with them every identity they vouch for.
        if (!i.jwkSetUri().startsWith("https://")) {
            throw new IllegalStateException("token issuer " + i.issuer() + ": jwk-set-uri must be https");
        }
        // Cached, and fetched again for a key ID it does not hold, so a rotation at the issuer needs nothing here.
        // The refresh ahead of expiry is off, because it runs on a thread of its own that nothing here would stop.
        // An issuer that is down is asked twice in 30 s, whatever the calls: a retry within one call would double both
        // that and the time the call is held.
        return JWKSourceBuilder.<SecurityContext>create(url(i), fetch)
                .cache(JWKSourceBuilder.DEFAULT_CACHE_TIME_TO_LIVE, WAIT_LIMIT.toMillis())
                .refreshAheadCache(false).retrying(false).build();
    }

    /**
     * The fetch, given up on after {@link #FETCH_LIMIT}.
     * The connection's own timeouts bound each read and not their number, and the fetch runs under a lock that every call
     * needing these keys waits for.
     */
    private static ResourceRetriever bounded(ResourceRetriever fetch) {
        return url -> {
            FutureTask<Resource> task = new FutureTask<>(() -> fetch.retrieveResource(url));
            Thread.ofVirtual().name("token-issuer-keys").start(task);
            try {
                return task.get(FETCH_LIMIT.toMillis(), TimeUnit.MILLISECONDS);
            } catch (TimeoutException e) {
                task.cancel(true);
                throw new IOException("no answer within " + FETCH_LIMIT, e);
            } catch (ExecutionException e) {
                throw new IOException(e.getCause());
            } catch (InterruptedException e) {
                task.cancel(true);
                Thread.currentThread().interrupt();
                throw new IOException("interrupted while fetching", e);
            }
        };
    }

    private static URL url(TokenProperties.Issuer i) {
        try {
            return URI.create(i.jwkSetUri()).toURL();
        } catch (IOException | IllegalArgumentException e) {
            throw new IllegalStateException("token issuer " + i.issuer() + ": jwk-set-uri is not a URL", e);
        }
    }

    /** Read for every token: the set is small, and a rotated file then needs neither a restart nor a watcher. */
    private static JWKSet load(Path path) throws KeySourceException {
        try {
            return JWKSet.load(path.toFile());
        } catch (IOException | ParseException e) {
            throw new KeySourceException("the key set " + path + " cannot be read", e);
        }
    }

    private static Map<String, Bound> callers(TokenProperties.Issuer i) {
        Map<String, Bound> bySubject = new HashMap<>();
        for (int n = 0; n < i.callers().size(); n++) {
            TokenProperties.TokenCaller c = i.callers().get(n);
            // By place and not by subject, because these messages are logged and a subject can be a person's.
            String entry = "token issuer " + i.issuer() + " callers[" + n + "]";
            String refusal = i.kind().refusal(c);
            if (refusal != null) {
                throw new IllegalStateException(entry + ": " + refusal);
            }
            // The issuer is part of the name, because the audit log must say which of two equal subjects it was, and a
            // subject must not pass for a password account of the same name.
            Caller caller = Caller.bound(entry, i.issuer() + "#" + c.subject(), null, c.role(), c.tenant());
            if (bySubject.put(c.subject(), new Bound(caller, c.claims())) != null) {
                throw new IllegalStateException(entry + " is listed twice");
            }
        }
        return bySubject;
    }
}
