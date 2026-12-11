package io.github.lkhun9311.gpuaas.billing.infracost

import java.math.BigDecimal

/**
 * One line of the authoritative bill for a session, as Cost Explorer or the Cost and Usage Report states it.
 *
 * @param service the bill's service name, such as "Amazon Elastic Compute Cloud - Compute"
 */
data class ActualCostLine(val service: String, val usd: BigDecimal)

/** The authoritative cost of a session, imported after the bill settles, which is a day or more after the session. */
data class ActualCost(val session: String, val source: String, val lines: List<ActualCostLine>)

/** Where the authoritative cost comes from; nothing in this service calls AWS, so every implementation reads a record. */
fun interface ActualCostSource {
    /** The session's actual cost, or null if it has not been imported yet. */
    fun actual(session: String): ActualCost?
}

/**
 * The instance-time estimate set beside the bill.
 * Only [computeActualUsd] is comparable to the estimate, since the estimate rates instance time and nothing else.
 * [otherUsd] is what the estimate does not cover at all: the EKS control plane, NAT, EBS, data transfer.
 */
data class EstimateVsActual(
    val session: String,
    val estimateUsd: BigDecimal,
    val computeActualUsd: BigDecimal,
    val otherUsd: Map<String, BigDecimal>,
) {
    /** Actual instance cost less the estimate; positive when the estimate was low. */
    val computeDifferenceUsd: BigDecimal get() = computeActualUsd - estimateUsd

    val actualTotalUsd: BigDecimal get() = otherUsd.values.fold(computeActualUsd, BigDecimal::add)
}

object EstimateReconciliation {
    /** The Cost Explorer SERVICE value that holds EC2 instance hours; EBS and NAT are billed under other names. */
    const val EC2_COMPUTE = "Amazon Elastic Compute Cloud - Compute"

    fun compare(estimate: SessionCost, actual: ActualCost, computeService: String = EC2_COMPUTE): EstimateVsActual {
        require(estimate.session == actual.session) { "estimate is for ${estimate.session}, the bill for ${actual.session}" }
        val byService = actual.lines.groupBy({ it.service }, { it.usd }).mapValues { (_, v) -> v.fold(BigDecimal.ZERO, BigDecimal::add) }
        // A bill with no compute line is refused rather than read as zero, because zero would show the estimate as all error.
        val compute = byService[computeService]
            ?: throw IllegalArgumentException("the bill for ${actual.session} has no '$computeService' line")
        return EstimateVsActual(estimate.session, estimate.usd, compute, byService - computeService)
    }
}
