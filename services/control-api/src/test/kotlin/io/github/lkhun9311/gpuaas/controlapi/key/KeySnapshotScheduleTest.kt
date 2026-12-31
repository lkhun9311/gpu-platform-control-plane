package io.github.lkhun9311.gpuaas.controlapi.key

import com.fasterxml.jackson.databind.ObjectMapper
import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import io.github.lkhun9311.gpuaas.controlapi.config.ControlApiProperties
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayLedger
import io.github.lkhun9311.gpuaas.controlapi.usage.GatewayUsageClient
import io.micrometer.observation.ObservationRegistry
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Semaphore
import java.util.concurrent.TimeUnit
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.AfterEach
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.context.TestConfiguration
import org.springframework.context.annotation.Bean
import org.springframework.context.annotation.Primary
import org.springframework.jdbc.core.simple.JdbcClient
import org.springframework.test.annotation.DirtiesContext
import org.springframework.test.context.TestPropertySource

/**
 * A usage pull that does not come back leaves the key snapshot's resync on its own time.
 *
 * It asks Spring's own timers and not the two methods, because the defect was in which thread the timers share.
 * The context is closed afterwards, or its timers would write to the suite's database under every later test.
 *
 * Mutations that turn this red: drop the scheduler from KeySnapshotSync.resync, or make its bean a default candidate,
 * which takes Spring Boot's own scheduler away and puts the usage pull on this one.
 */
@DirtiesContext(classMode = DirtiesContext.ClassMode.AFTER_CLASS)
@TestPropertySource(
    properties = [
        "control-api.key-snapshot.resync=200ms",
        "control-api.usage.sources[0].name=blocked-gw",
        "control-api.usage.sources[0].url=http://unused.invalid",
        "control-api.usage.sources[0].token-file=/unused",
    ],
)
class KeySnapshotScheduleTest : PostgresTest() {

    @TestConfiguration
    class Blocked {
        /** The first pull starts with the context, and it stays in its read until the test lets it go. */
        @Bean
        @Primary
        fun blockedGateway(json: ObjectMapper, observations: ObservationRegistry): GatewayUsageClient =
            object : GatewayUsageClient(json, observations) {
                override fun page(source: ControlApiProperties.Source, after: Long, limit: Int): GatewayLedger.Page {
                    READING.countDown()
                    RELEASE.await()
                    error("the test is over")
                }
            }

        @Bean
        @Primary
        fun countingPublisher(): KeySnapshotPublisher = KeySnapshotPublisher { version, _ ->
            RESYNCS.release()
            version
        }
    }

    @Autowired lateinit var jdbc: JdbcClient

    @AfterEach
    fun letGo() {
        RELEASE.countDown()
        // The suite shares one database, and a source this test met would hold every window in it.
        jdbc.sql("DELETE FROM usage_sources WHERE source = 'blocked-gw'").update()
    }

    @Test
    fun `the resync keeps its time while a usage read is blocked`() {
        assertThat(READING.await(30, TimeUnit.SECONDS)).describedAs("the usage pull is in its read").isTrue()
        // Those that ran before the read blocked prove nothing.
        RESYNCS.drainPermits()
        assertThat(RESYNCS.tryAcquire(3, 10, TimeUnit.SECONDS)).describedAs("three resyncs, one every 200ms").isTrue()
        assertThat(RELEASE.count).describedAs("the read is still blocked").isEqualTo(1)
    }

    companion object {
        val READING = CountDownLatch(1)
        val RELEASE = CountDownLatch(1)
        val RESYNCS = Semaphore(0)
    }
}
