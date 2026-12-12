package io.github.lkhun9311.gpuaas.billing.batch

import java.io.File
import java.time.Duration
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test
import org.springframework.boot.convert.DurationStyle
import org.yaml.snakeyaml.Yaml

/**
 * RateLauncher releases a STARTED execution only once it is older than billing.run.stale-after, and that is safe only
 * because every runner is killed by its Pod's activeDeadlineSeconds first.
 * The two numbers live in different files, so this test reads both, as shipped, and fails unless
 * stale-after > activeDeadlineSeconds + [MARGIN].
 *
 * The margin is 5 minutes, a setting chosen here, not a measurement.
 * It covers the kubelet noticing the deadline and the Pod's termination grace period (30 s by default) before the
 * runner is really gone, and a skew between the runner's clock, which stamps the execution's create time, and the
 * releasing runner's clock.
 *
 * Mutation that turns this red: set the CronJob's activeDeadlineSeconds to 2400, or stale-after's default to 30m.
 */
class StaleAfterDeadlineTest {

    @Test
    fun `stale-after exceeds the runner Pod's active deadline by the margin`() {
        val deadline = activeDeadline(File(MANIFEST))
        val staleAfter = staleAfter(File(APPLICATION), File(MANIFEST))

        assertThat(deadline).describedAs("activeDeadlineSeconds in $MANIFEST").isPositive()
        assertThat(staleAfter)
            .describedAs("stale-after $staleAfter against activeDeadlineSeconds $deadline plus $MARGIN")
            .isGreaterThan(deadline.plus(MARGIN))
    }

    /**
     * The longest activeDeadlineSeconds in the billing-rate CronJob, of the Job and of its Pod.
     * A missing one fails rather than reads as no deadline, because no deadline is exactly the unsafe case.
     */
    private fun activeDeadline(manifest: File): Duration {
        val cron = documents(manifest).single { it["kind"] == "CronJob" && (it["metadata"] as Map<*, *>)["name"] == "billing-rate" }
        val job = (cron["spec"] as Map<*, *>)["jobTemplate"].child("spec")
        val pod = job["template"].child("spec")
        val seconds = listOfNotNull(job["activeDeadlineSeconds"], pod["activeDeadlineSeconds"]).map { (it as Number).toLong() }
        assertThat(pod["activeDeadlineSeconds"]).describedAs("the Pod's own activeDeadlineSeconds, which the kubelet enforces").isNotNull()
        return Duration.ofSeconds(seconds.max())
    }

    /**
     * The stale-after a runner uses: the manifest's BILLING_RUN_STALE_AFTER if it sets one, otherwise the default in the
     * application config's placeholder.
     */
    private fun staleAfter(application: File, manifest: File): Duration {
        val env = documents(manifest).asSequence()
            .filter { it["kind"] == "CronJob" }
            .flatMap { c -> ((c["spec"] as Map<*, *>)["jobTemplate"].child("spec")["template"].child("spec")["containers"] as List<*>).asSequence() }
            .flatMap { ((it as Map<*, *>)["env"] as List<*>? ?: emptyList<Any>()).asSequence() }
            .map { it as Map<*, *> }
            .firstOrNull { it["name"] == "BILLING_RUN_STALE_AFTER" }
        if (env != null) {
            return DurationStyle.detectAndParse(env["value"].toString())
        }
        val run = (Yaml().load<Map<String, Any>>(application.readText())["billing"] as Map<*, *>)["run"] as Map<*, *>
        val placeholder = run["stale-after"].toString()
        val default = Regex("""^\$\{BILLING_RUN_STALE_AFTER:([^}]+)}$""").find(placeholder)?.groupValues?.get(1) ?: placeholder
        return DurationStyle.detectAndParse(default)
    }

    private fun documents(f: File): List<Map<*, *>> = Yaml().loadAll(f.readText()).filterIsInstance<Map<*, *>>()

    private fun Any?.child(key: String): Map<*, *> = (this as Map<*, *>)[key] as Map<*, *>

    companion object {
        /** Gradle runs the tests from services/billing. */
        const val MANIFEST = "../control-api/deploy/billing-kind.yaml"
        const val APPLICATION = "src/main/resources/application.yaml"
        val MARGIN: Duration = Duration.ofMinutes(5)
    }
}
