package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.usage.UsageWindow;

/** How much of a tenant's input the engines read from their prefix caches, as far as the engines said. */
public interface CachedInputQuery {

    /**
     * The hit rate is cachedTokens over inputTokens, both of the reporting rows alone, because the input of a row that
     * says nothing of the cache would read as a miss.
     *
     * @param reportingRows the rows whose engine reported the count
     * @param silentRows the other rows of the window, those of refused requests included
     * @param inputTokens of the reporting rows, or null when there is none, and cachedTokens with it
     */
    record CachedInput(long reportingRows, long silentRows, Long inputTokens, Long cachedTokens) {}

    CachedInput cachedInput(String tenant, UsageWindow window);
}
