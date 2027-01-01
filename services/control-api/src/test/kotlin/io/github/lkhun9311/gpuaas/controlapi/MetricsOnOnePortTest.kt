package io.github.lkhun9311.gpuaas.controlapi

import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test
import org.springframework.beans.factory.annotation.Autowired
import org.springframework.boot.test.autoconfigure.actuate.observability.AutoConfigureObservability
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc
import org.springframework.security.test.web.servlet.request.SecurityMockMvcRequestPostProcessors.httpBasic
import org.springframework.test.context.TestPropertySource
import org.springframework.test.web.servlet.MockMvc
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get

/**
 * A deployment that puts the management endpoints back on the port callers use gets no metrics there.
 *
 * Mutation that turns this red: let the metrics through on any port.
 */
@AutoConfigureMockMvc
@AutoConfigureObservability(tracing = false)
@TestPropertySource(properties = ["server.port=8080", "management.server.port=8080"])
class MetricsOnOnePortTest : PostgresTest() {

    @Autowired lateinit var mvc: MockMvc

    @Test
    fun `metrics on the port callers use are refused to everyone`() {
        assertThat(mvc.perform(get("/actuator/prometheus")).andReturn().response.status).isEqualTo(401)
        for (user in listOf("root", "alice")) {
            val answer = mvc.perform(get("/actuator/prometheus").with(httpBasic(user, "$user-pw"))).andReturn().response
            assertThat(answer.status).describedAs(user).isEqualTo(403)
        }
    }
}
