package io.github.lkhun9311.gpuaas.controlapi.grpc

import io.github.lkhun9311.gpuaas.controlapi.release.ReleaseReconciler
import java.time.Duration
import java.util.concurrent.Executors
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.TimeUnit
import org.slf4j.LoggerFactory
import org.springframework.context.SmartLifecycle

/**
 * Runs the release reconciler for as long as the Spring context runs, on a thread of its own.
 * Spring's scheduler has one thread, which the usage pull and the key snapshot share, and a backlog of intents read
 * from a slow apiserver would hold both up.
 */
class ReleaseReconcilerLifecycle(
    private val reconciler: ReleaseReconciler,
    private val interval: Duration,
) : SmartLifecycle {

    private val log = LoggerFactory.getLogger(ReleaseReconcilerLifecycle::class.java)

    @Volatile
    private var executor: ScheduledExecutorService? = null

    override fun start() {
        val e = Executors.newSingleThreadScheduledExecutor { r -> Thread(r, "release-reconciler").apply { isDaemon = true } }
        e.scheduleWithFixedDelay(::pass, interval.toMillis(), interval.toMillis(), TimeUnit.MILLISECONDS)
        executor = e
    }

    private fun pass() {
        try {
            reconciler.reconcile()
        } catch (e: Exception) {
            // The executor drops a task that throws, so a database outage would otherwise end reconciliation for good.
            log.warn("release reconciliation failed; the next pass tries again", e)
        }
    }

    /** A pass cut short leaves its intents open, and any replica's next pass finds them. */
    override fun stop() {
        executor?.shutdownNow()
        executor = null
    }

    override fun isRunning(): Boolean = executor != null
}
