package io.github.lkhun9311.gpuaas.billing.config

import java.time.Duration
import java.time.LocalDate
import org.springframework.boot.context.properties.ConfigurationProperties

enum class Role { ADMIN, TENANT_ADMIN, VIEWER }

/**
 * Every value here is a setting chosen for this service, not a measurement.
 *
 * @param users the REST accounts, with the control API's roles: an admin reads every tenant, anyone else only theirs
 */
@ConfigurationProperties("billing")
data class BillingProperties(
    val users: List<User> = emptyList(),
    val controlApi: ControlApi,
    val rating: Rating = Rating(),
    val fx: Fx = Fx(),
    val run: Run = Run(),
    val gpuMeter: GpuMeter = GpuMeter(),
) {
    /**
     * The operator's GPU meter export, from which GPU time is rated.
     *
     * @param url the export's base URL, such as http://gpu-meter.platform-system.svc:8090; empty turns GPU rating off,
     *   and invoices then carry no GPU figure at all
     * @param tokenFile the bearer token the export demands; rating does not start with a URL and no token file
     * @param deadline connecting, and the whole of one read
     */
    data class GpuMeter(val url: String = "", val tokenFile: String = "", val deadline: Duration = Duration.parse("PT15S")) {
        init {
            // A URL without a token could only ever be answered 401, on every night, after the job had started.
            require(url.isBlank() || tokenFile.isNotBlank()) { "billing.gpu-meter names a url and no token-file" }
        }
    }

    data class User(val name: String, val password: String, val role: Role, val tenant: String? = null)

    /**
     * @param tokenFile the signed token billing calls with; its subject is bound to USAGE_READER at the control API,
     *   which reads every tenant's usage and nothing else
     * @param user the control API account whose password is sent instead of a token, for local development against a
     *   control API that accepts passwords
     * @param streamDeadline the whole StreamUsageRecords call, from open to the last row
     * @param callDeadline one GetTenantUsage call
     * @param caFile the PEM CA that signed the control API's certificate; billing does not start without it unless
     *   [plaintext] is on
     * @param plaintext true sends the credentials unencrypted, for local development against a plaintext control API
     */
    data class ControlApi(
        val target: String,
        val user: String = "",
        val password: String = "",
        val streamDeadline: Duration = Duration.ofMinutes(5),
        val callDeadline: Duration = Duration.ofSeconds(10),
        val caFile: String = "",
        val plaintext: Boolean = false,
        val tokenFile: String = "",
    ) {
        init {
            // One of the two would silently lose, and a caller would be known by an identity nobody chose.
            require(tokenFile.isBlank() || password.isBlank()) {
                "billing.control-api names a token-file and a password; set one of them"
            }
        }
    }

    /**
     * @param chunkSize rows per committed chunk, which is also how far a restart may have to re-read
     * @param settleAfter how long after a window ends before it may be rated, so rows the control API is still pulling
     *   from the gateways are in the ledger by then; a row that arrives before the job reconciles shows up as a MISMATCH,
     *   and one that arrives after the invoice is final is not looked for again
     */
    data class Rating(val chunkSize: Int = 500, val settleAfter: Duration = Duration.ofHours(2))

    /** @param maxRateAge how far back a stored rate may be carried forward to a date with none (weekends, holidays) */
    data class Fx(val maxRateAge: Duration = Duration.ofDays(7))

    /**
     * What the CronJob's run rates: the previous whole UTC day for each tenant, at one price version.
     *
     * @param staleAfter how old a STARTED execution must be before it is taken to have no live runner; it must exceed
     *   the CronJob Pod's activeDeadlineSeconds (see RateLauncher for why that is the condition relied on), which
     *   StaleAfterDeadlineTest checks against the shipped manifest with a 5-minute margin
     * @param retryOpenFor how far back a scheduled run looks for windows whose invoice an earlier run left not final,
     *   which it rates again after its own day; zero turns that off, and it is a setting, not a measurement
     * @param startDay the first UTC day billed for a tenant that has no stored start day yet; it is written once per
     *   tenant and the stored day is what later runs read, so changing it afterwards moves nothing
     */
    data class Run(
        val enabled: Boolean = false,
        val tenants: List<String> = emptyList(),
        val priceVersion: Long = 0,
        val staleAfter: Duration = Duration.ofMinutes(40),
        val retryOpenFor: Duration = Duration.ofDays(7),
        val startDay: LocalDate? = null,
    )
}
