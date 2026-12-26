package io.github.lkhun9311.gpuaas.controlapi.security;

import io.github.lkhun9311.gpuaas.controlapi.config.CallerKind;
import jakarta.servlet.FilterChain;
import jakarta.servlet.ServletException;
import jakarta.servlet.http.HttpServletRequest;
import jakarta.servlet.http.HttpServletResponse;
import java.io.IOException;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.http.HttpHeaders;
import org.springframework.http.HttpStatus;
import org.springframework.security.access.AccessDeniedException;
import org.springframework.security.authentication.AuthenticationServiceException;
import org.springframework.security.authentication.UsernamePasswordAuthenticationToken;
import org.springframework.security.core.AuthenticationException;
import org.springframework.security.core.context.SecurityContext;
import org.springframework.security.core.context.SecurityContextHolder;
import org.springframework.security.web.context.RequestAttributeSecurityContextRepository;
import org.springframework.security.web.context.SecurityContextRepository;
import org.springframework.web.filter.OncePerRequestFilter;

/**
 * Lets a person's sign-in token name the caller of a REST request.
 *
 * <p>Only a {@link CallerKind#PERSON} is accepted here.
 * REST can issue keys, which gRPC cannot, so taking a pipeline's token would give it a right nobody decided on.
 *
 * <p>A request with any other credential passes untouched, and what follows this filter authenticates or refuses it.
 */
class PersonTokenFilter extends OncePerRequestFilter {

    private static final Logger log = LoggerFactory.getLogger(PersonTokenFilter.class);

    private static final String SCHEME = "Bearer ";

    private final TokenCallers tokens;

    /** On the request alone, as the Basic filter keeps it, so no session is made. */
    private final SecurityContextRepository contexts = new RequestAttributeSecurityContextRepository();

    PersonTokenFilter(TokenCallers tokens) {
        this.tokens = tokens;
    }

    @Override
    protected void doFilterInternal(HttpServletRequest request, HttpServletResponse response, FilterChain chain)
            throws ServletException, IOException {
        String header = request.getHeader(HttpHeaders.AUTHORIZATION);
        if (header == null || !header.regionMatches(true, 0, SCHEME, 0, SCHEME.length())) {
            chain.doFilter(request, response);
            return;
        }
        Caller caller;
        try {
            caller = tokens.authenticate(header.substring(SCHEME.length()).trim(), CallerKind.PERSON);
        } catch (AuthenticationServiceException e) {
            // Nothing was learned about the caller, so it is told to try again and not that its token is bad.
            log.warn("a REST request could not be authenticated: {}", TokenCallers.reason(e));
            response.setStatus(HttpStatus.SERVICE_UNAVAILABLE.value());
            return;
        } catch (AuthenticationException e) {
            log.info("a REST request was refused: {}", TokenCallers.reason(e));
            response.setStatus(HttpStatus.UNAUTHORIZED.value());
            return;
        } catch (AccessDeniedException e) {
            // A proven person whom nobody has bound: signing in again would not help, which is what 403 says and 401 does not.
            response.setStatus(HttpStatus.FORBIDDEN.value());
            return;
        }
        SecurityContext context = SecurityContextHolder.createEmptyContext();
        context.setAuthentication(UsernamePasswordAuthenticationToken.authenticated(caller, null, caller.getAuthorities()));
        SecurityContextHolder.setContext(context);
        // A failure is answered by a second dispatch that this filter does not see.
        // Without the saved caller that dispatch would be anonymous, and an outage would be told as a 401.
        contexts.saveContext(context, request, response);
        chain.doFilter(request, response);
    }
}
