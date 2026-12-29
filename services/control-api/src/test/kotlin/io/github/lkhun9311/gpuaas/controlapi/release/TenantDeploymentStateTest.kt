package io.github.lkhun9311.gpuaas.controlapi.release

import io.github.lkhun9311.gpuaas.controlapi.release.TenantDeploymentsService.Verdict
import java.nio.file.Files
import java.nio.file.Path
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test
import org.junit.jupiter.params.ParameterizedTest
import org.junit.jupiter.params.provider.CsvSource

/** What each word of the controller becomes for a tenant. */
class TenantDeploymentStateTest {

    private fun observed(
        reason: String,
        status: String = "False",
        ready: Int = 0,
        capacity: String = "",
        generation: Long = 3,
        observed: Long = 3,
        condition: Long = 3,
    ) = ObservedDeployment(
        "chat", "m", generation, observed, ready, 1, false, AvailableCondition(status, reason, "", condition), capacity, null,
    )

    @ParameterizedTest
    @CsvSource(
        "MinimumReplicasAvailable, True, 1, '', READY",
        "MinimumReplicasAvailable, Unknown, 1, '', UNKNOWN",
        "ScaledToZero, True, 0, '', SCALED_TO_ZERO",
        "RolloutInProgress, False, 0, '', STARTING",
        "RolloutInProgress, False, 1, '', ROLLING_OUT",
        "CapacityBlocked, False, 0, NoSpareGPU, NO_FREE_GPU",
        "CapacityBlocked, False, 0, '', NO_FREE_GPU",
        "CapacityBlocked, False, 0, QuotaExceeded, QUOTA_USED_UP",
        "CapacityBlocked, False, 0, AwaitingQuotaAdmission, QUOTA_USED_UP",
        "ProgressDeadlineExceeded, False, 0, '', DID_NOT_START",
        "KServeModelLoadFailed, False, 0, '', DID_NOT_START",
        "KServeBackendDisabled, False, 0, '', PLATFORM_SETUP",
        "ModelFetchRefused, False, 0, '', MODEL_NOT_DOWNLOADED",
        "SomethingNew, False, 0, '', UNKNOWN",
        "'', False, 0, '', UNKNOWN",
    )
    fun aReasonBecomesWhatTheTenantCanUse(reason: String, status: String, ready: Int, capacity: String, want: String) {
        assertThat(TenantDeploymentsService.verdict(observed(reason, status, ready, capacity)).name).isEqualTo(want)
    }

    @Test
    fun aStatusOfAnEarlierSpecIsNotBelieved() {
        val ready = "MinimumReplicasAvailable"
        assertThat(TenantDeploymentsService.verdict(observed(ready, "True", 1, observed = 2))).isEqualTo(Verdict.CHANGE_NOT_PICKED_UP)
        assertThat(TenantDeploymentsService.verdict(observed(ready, "True", 1, condition = 2))).isEqualTo(Verdict.CHANGE_NOT_PICKED_UP)
        assertThat(TenantDeploymentsService.verdict(ObservedDeployment("chat", "m", 1, 0, 0, 1, false, null, "", null)))
            .isEqualTo(Verdict.NOT_STARTED_YET)
    }

    /** A reason the controller gains is noticed here and not by a tenant who reads that nobody can explain it. */
    @Test
    fun everyReasonOfTheControllerIsKnown() {
        // These stand on other conditions than Available.
        val elsewhere = setOf(
            "HoldCapInForce", "NotRequested", "RenderedEngineInForce", "RenderedEngineRolloutInProgress", "Degraded",
            "EngineCertificateNotReady", "EngineTransportRolloutInProgress", "MTLSInForce",
        )
        val constant = Regex("""\binfdReason\w+\s*=\s*"(\w+)"""")
        val reasons = Files.list(Path.of("../../internal/controller")).use { files ->
            files.filter { it.toString().endsWith(".go") && !it.toString().endsWith("_test.go") }.toList()
        }.flatMap { f -> constant.findAll(Files.readString(f)).map { it.groupValues[1] } }.toSet() + "ServiceConflict"
        assertThat(reasons).contains("CapacityBlocked", "RolloutInProgress").containsAll(elsewhere)
        for (reason in reasons - elsewhere) {
            val status = if (reason == "MinimumReplicasAvailable") "True" else "False"
            assertThat(TenantDeploymentsService.verdict(observed(reason, status))).describedAs(reason).isNotEqualTo(Verdict.UNKNOWN)
        }
    }
}
