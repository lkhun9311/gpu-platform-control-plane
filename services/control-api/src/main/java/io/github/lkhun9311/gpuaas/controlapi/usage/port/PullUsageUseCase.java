package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsagePuller;

/** Copies a gateway's new ledger rows now, rather than at the next scheduled pass. */
public interface PullUsageUseCase {

    /** @throws io.github.lkhun9311.gpuaas.controlapi.usage.UnknownSourceException for a source not configured */
    UsagePuller.Pass pull(String source);
}
