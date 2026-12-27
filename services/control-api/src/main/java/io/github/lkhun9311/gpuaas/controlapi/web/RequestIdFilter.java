package io.github.lkhun9311.gpuaas.controlapi.web;

import io.github.lkhun9311.gpuaas.controlapi.usage.LoggedRequestId;
import jakarta.servlet.FilterChain;
import jakarta.servlet.ServletException;
import jakarta.servlet.http.HttpServletRequest;
import jakarta.servlet.http.HttpServletResponse;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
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

    @Override
    protected void doFilterInternal(HttpServletRequest req, HttpServletResponse res, FilterChain chain)
            throws ServletException, IOException {
        String id = req.getHeader(HEADER);
        if (id == null || id.isEmpty()) {
            id = UUID.randomUUID().toString();
        }
        // The caller gets its own id back; only the lines hold the bounded form.
        res.setHeader(HEADER, id);
        // The container reads header bytes as ISO 8859-1.
        String logged = LoggedRequestId.of(id, StandardCharsets.ISO_8859_1);
        try (MDC.MDCCloseable ignored = MDC.putCloseable(FIELD, logged)) {
            chain.doFilter(req, res);
        }
    }
}
