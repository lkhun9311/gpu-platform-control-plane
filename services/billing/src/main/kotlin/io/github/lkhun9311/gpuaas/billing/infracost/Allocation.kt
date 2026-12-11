package io.github.lkhun9311.gpuaas.billing.infracost

import java.math.BigDecimal
import java.math.RoundingMode

/**
 * One tenant's use of a shared GPU over the period being allocated.
 * Only [reservedGpuSeconds] is read by the default rule; the other two are the alternatives' inputs, carried so that an
 * alternative rule can be swapped in without changing callers (see the billing design doc, "Allocation").
 */
data class TenantGpuUse(
    val tenant: String,
    val reservedGpuSeconds: BigDecimal,
    val deviceBusySeconds: BigDecimal? = null,
    val tokens: Long? = null,
)

/** Splits one cost among the tenants that shared the GPU; the shares always sum to the cost exactly. */
fun interface CostAllocator {
    fun allocate(costUsd: BigDecimal, uses: List<TenantGpuUse>): Map<String, BigDecimal>
}

/**
 * The default rule: each tenant pays in proportion to the GPU-seconds it reserved.
 *
 * Each share is first cut down to [SCALE] places, and the units the cuts left over are handed out one at a time to the
 * largest remainders, ties broken by tenant name, so the shares sum to the cost to the last unit and the result does
 * not depend on the input order.
 * Idle time nobody reserved is spread over the reservers in the same proportion, so the whole instance cost is
 * recovered; keeping it as a platform cost instead is a different rule, not a setting of this one.
 */
class ReservedGpuSecondsAllocator : CostAllocator {

    override fun allocate(costUsd: BigDecimal, uses: List<TenantGpuUse>): Map<String, BigDecimal> {
        require(costUsd.signum() >= 0) { "a cost to allocate cannot be negative: $costUsd" }
        require(uses.map { it.tenant }.toSet().size == uses.size) { "a tenant is listed twice" }
        require(uses.all { it.reservedGpuSeconds.signum() >= 0 }) { "reserved GPU-seconds cannot be negative" }
        val total = uses.fold(BigDecimal.ZERO) { a, u -> a + u.reservedGpuSeconds }
        require(total.signum() > 0) { "nobody reserved the GPU, so reserved time cannot divide its cost" }
        val cost = costUsd.setScale(SCALE, RoundingMode.UNNECESSARY)

        val exact = uses.associate { it.tenant to cost.multiply(it.reservedGpuSeconds) }
        val floor = exact.mapValues { (_, v) -> v.divide(total, SCALE, RoundingMode.DOWN) }
        val remainders = exact.mapValues { (t, v) -> v - floor.getValue(t).multiply(total) }
        val unit = BigDecimal.ONE.movePointLeft(SCALE)
        var left = (cost - floor.values.fold(BigDecimal.ZERO, BigDecimal::add)).divide(unit).intValueExact()
        val order = remainders.entries.sortedWith(compareByDescending<Map.Entry<String, BigDecimal>> { it.value }.thenBy { it.key })
        val shares = floor.toMutableMap()
        for (e in order) {
            if (left == 0) break
            shares[e.key] = shares.getValue(e.key) + unit
            left--
        }
        check(left == 0) { "allocation left $left units unassigned" }
        return shares
    }

    companion object {
        const val SCALE = InstanceTimeRater.COST_SCALE
    }
}
