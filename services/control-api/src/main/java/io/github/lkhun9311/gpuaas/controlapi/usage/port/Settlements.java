package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import io.github.lkhun9311.gpuaas.controlapi.usage.Settlement;
import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow;
import io.github.lkhun9311.gpuaas.controlapi.usage.port.SettleUsageUseCase.Decision;
import java.util.List;
import java.util.Optional;

/** Where the decisions are kept. */
public interface Settlements {

    /** Stores the decision, or answers empty when this tenant and window already have one on the same thing. */
    Optional<Settlement> add(Caller by, String tenant, UsageWindow window, Decision decision);

    /** The tenant's decisions for exactly this window, in the order they were made. */
    List<Settlement> of(String tenant, UsageWindow window);
}
