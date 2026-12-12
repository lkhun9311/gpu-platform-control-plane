package io.github.lkhun9311.gpuaas.billing.batch

import io.github.lkhun9311.gpuaas.billing.config.BillingProperties
import java.time.Clock
import java.time.LocalDateTime
import org.slf4j.LoggerFactory
import org.springframework.batch.core.BatchStatus
import org.springframework.batch.core.ExitStatus
import org.springframework.batch.core.Job
import org.springframework.batch.core.JobExecution
import org.springframework.batch.core.explore.JobExplorer
import org.springframework.batch.core.launch.JobLauncher
import org.springframework.batch.core.repository.JobRepository
import org.springframework.stereotype.Component

/**
 * Launches rateUsageJob, first releasing an execution that a dead runner left STARTED.
 *
 * A runner killed mid-step (an OOM kill, a lost node) never writes its end, so its execution stays STARTED and every
 * later launch with the same parameters is refused as already running, forever.
 * Such an execution is marked FAILED, which keeps its step's cursor and so lets the next launch restart from it.
 * ABANDONED would be wrong: Spring Batch never restarts an abandoned execution.
 *
 * It is marked FAILED only when no runner can still own it, and the condition relied on is this one:
 * every runner is a Pod of the billing-rate CronJob, whose pod-level activeDeadlineSeconds the kubelet enforces on the
 * node itself, so even a runner on a node cut off from the control plane is killed within that deadline of its start.
 * A runner creates its execution after it starts, so an execution created longer ago than
 * [BillingProperties.Run.staleAfter], a setting kept above that deadline, has no live runner.
 * concurrencyPolicy: Forbid is not what makes this safe: it does not cover a Pod still running on a lost node, nor a
 * Job created by hand.
 * A runner started any other way must honour the same deadline, or this condition does not hold for it.
 */
@Component
class RateLauncher(
    private val launcher: JobLauncher,
    private val rateUsageJob: Job,
    private val jobs: JobRepository,
    private val explorer: JobExplorer,
    private val props: BillingProperties,
    private val clock: Clock,
) {
    private val log = LoggerFactory.getLogger(javaClass)

    fun launch(params: RateParams): JobExecution {
        recoverStale(params)
        return launcher.run(rateUsageJob, params.toJobParameters())
    }

    /** @return the id of the execution marked FAILED, or null if there was none to release */
    fun recoverStale(params: RateParams): Long? {
        val last = jobs.getLastJobExecution(rateUsageJob.name, params.toJobParameters()) ?: return null
        if (!last.isRunning) {
            return null
        }
        // Batch stores its times as local date-times in the JVM's zone, so the cut-off is computed in the same zone.
        val cutoff = LocalDateTime.now(clock.withZone(java.time.ZoneId.systemDefault())).minus(props.run.staleAfter)
        if (!last.createTime.isBefore(cutoff)) {
            log.warn("rateUsageJob {} has execution {} running since {}; it may be live, so it is left alone", params, last.id, last.createTime)
            return null
        }
        val exec = explorer.getJobExecution(last.id) ?: return null
        val now = LocalDateTime.now(clock.withZone(java.time.ZoneId.systemDefault()))
        val why = "abandoned by a runner that died; released after ${props.run.staleAfter} with no live owner possible"
        for (s in exec.stepExecutions.filter { it.status.isRunning }) {
            s.status = BatchStatus.FAILED
            s.exitStatus = ExitStatus.FAILED.addExitDescription(why)
            s.setEndTime(now)
            jobs.update(s)
        }
        exec.status = BatchStatus.FAILED
        exec.exitStatus = ExitStatus.FAILED.addExitDescription(why)
        exec.setEndTime(now)
        jobs.update(exec)
        log.warn("rateUsageJob {}: execution {} created {} marked FAILED; the next launch restarts it", params, exec.id, exec.createTime)
        return exec.id
    }
}
