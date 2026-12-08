package io.github.lkhun9311.gpuaas.controlapi.key;

import io.fabric8.kubernetes.client.http.BasicBuilder;
import io.fabric8.kubernetes.client.http.HttpRequest;
import io.fabric8.kubernetes.client.http.Interceptor;
import io.micrometer.tracing.TraceContext;
import io.micrometer.tracing.Tracer;
import io.micrometer.tracing.propagation.Propagator;

/**
 * Writes the current trace context into every request the Kubernetes client sends.
 *
 * <p>The fabric8 client has no Micrometer instrumentation of its own, so without this the Secret write is the one
 * outbound call that would leave the trace.
 * It reads the span current on the thread that runs it, so a retry the client schedules on another thread may go
 * without the header; the test pins only the first attempt.
 */
final class TraceContextInterceptor implements Interceptor {

    static final String NAME = "trace-context";

    private final Tracer tracer;
    private final Propagator propagator;

    TraceContextInterceptor(Tracer tracer, Propagator propagator) {
        this.tracer = tracer;
        this.propagator = propagator;
    }

    @Override
    public void before(BasicBuilder builder, HttpRequest request, RequestTags tags) {
        TraceContext current = tracer.currentTraceContext().context();
        if (current != null) {
            propagator.inject(current, builder, BasicBuilder::setHeader);
        }
    }
}
