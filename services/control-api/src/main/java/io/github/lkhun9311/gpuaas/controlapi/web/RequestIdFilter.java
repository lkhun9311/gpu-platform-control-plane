package io.github.lkhun9311.gpuaas.controlapi.web;

import jakarta.servlet.FilterChain;
import jakarta.servlet.ServletException;
import jakarta.servlet.http.HttpServletRequest;
import jakarta.servlet.http.HttpServletResponse;
import java.io.IOException;
import java.util.UUID;
import org.slf4j.MDC;
import org.springframework.core.Ordered;
import org.springframework.core.annotation.Order;
import org.springframework.stereotype.Component;
import org.springframework.web.filter.OncePerRequestFilter;

/**
 * Puts the call's request id on every line logged while it is served, under the name the gateway uses.
 * It runs before the security filters, so a refused call's line has the id too.
 */
@Component
@Order(Ordered.HIGHEST_PRECEDENCE + 10)
public class RequestIdFilter extends OncePerRequestFilter {

    static final String HEADER = "X-Request-Id";
    static final String FIELD = "request_id";
    // The gateway's own bound, so one id is cut the same way in both services.
    private static final int LONGEST = 256;

    @Override
    protected void doFilterInternal(HttpServletRequest req, HttpServletResponse res, FilterChain chain)
            throws ServletException, IOException {
        String id = req.getHeader(HEADER);
        if (id == null || id.isEmpty()) {
            id = UUID.randomUUID().toString();
        } else if (id.length() > LONGEST) {
            id = id.substring(0, LONGEST);
        }
        res.setHeader(HEADER, id);
        try (MDC.MDCCloseable ignored = MDC.putCloseable(FIELD, id)) {
            chain.doFilter(req, res);
        }
    }
}
