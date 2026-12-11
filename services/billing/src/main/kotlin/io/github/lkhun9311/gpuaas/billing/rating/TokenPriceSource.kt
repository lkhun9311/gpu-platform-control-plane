package io.github.lkhun9311.gpuaas.billing.rating

/**
 * Where token prices come from: one of the two price sources this service rates against.
 * The other is [io.github.lkhun9311.gpuaas.billing.infracost.InstancePriceSource], for instance time.
 */
interface TokenPriceSource {
    /** Every model's price in [version]; an unknown version is refused, never answered empty. */
    fun prices(version: Long): List<TokenPrice>
}

class UnknownPriceVersionException(version: Long) : RuntimeException("no token price table version $version")
