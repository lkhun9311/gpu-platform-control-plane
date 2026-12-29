package io.github.lkhun9311.gpuaas.controlapi

import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.util.Base64
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test
import org.springframework.boot.test.autoconfigure.actuate.observability.AutoConfigureObservability
import org.springframework.boot.test.context.SpringBootTest
import org.springframework.boot.test.web.server.LocalManagementPort
import org.springframework.boot.test.web.server.LocalServerPort

/**
 * The metrics are read on a port of their own, which the Service callers use does not name.
 *
 * It runs a real server, because MockMvc has one port only.
 *
 * Mutations that turn this red: drop the Prometheus registry, drop the management port, expose another endpoint, or let
 * the metrics path through without a credential by its name alone.
 */
@SpringBootTest(webEnvironment = SpringBootTest.WebEnvironment.RANDOM_PORT)
@AutoConfigureObservability(tracing = false)
class MetricsPortTest : PostgresTest() {

    @LocalServerPort var port = 0

    @LocalManagementPort var managementPort = 0

    private fun get(port: Int, path: String, user: String? = null): HttpResponse<String> = HttpClient.newHttpClient().use { client ->
        val request = HttpRequest.newBuilder(URI("http://127.0.0.1:$port$path"))
        user?.let { request.header("Authorization", "Basic " + Base64.getEncoder().encodeToString("$it:$it-pw".toByteArray())) }
        client.send(request.build(), HttpResponse.BodyHandlers.ofString())
    }

    @Test
    fun `a scrape without a credential returns the HTTP request series`() {
        assertThat(get(port, "/api/v1/tenants/no-such-tenant/usage", "root").statusCode()).isEqualTo(404)
        val series = Regex("""http_server_requests_seconds_count\{[^}]*status="404"[^}]*uri="/api/v1/tenants/\{tenant}/usage"[^}]*}""")
        // The request is counted once its response has been sent, so the first scrape may come before it.
        val scraped = generateSequence { Thread.sleep(100); get(managementPort, "/actuator/prometheus") }.take(50)
            .first { it.statusCode() != 200 || series.containsMatchIn(it.body()) }
        assertThat(scraped.statusCode()).isEqualTo(200)
        // A name a caller chose would make a series of its own each time.
        assertThat(scraped.body()).doesNotContain("no-such-tenant")
    }

    @Test
    fun `the port callers use has no metrics and no anonymous route to them`() {
        assertThat(get(port, "/actuator/prometheus").statusCode()).isEqualTo(401)
        assertThat(get(port, "/actuator/prometheus", "root").statusCode()).isEqualTo(404)
        // The probes stay on it, because a management port that answers says nothing about this one.
        for (path in listOf("/livez", "/readyz")) {
            assertThat(get(port, path).statusCode()).describedAs(path).isEqualTo(200)
        }
    }

    @Test
    fun `the management port answers health and metrics and no other endpoint`() {
        assertThat(get(managementPort, "/actuator/health").statusCode()).isEqualTo(200)
        for (path in listOf("env", "beans", "metrics", "configprops", "heapdump", "threaddump", "loggers", "scheduledtasks", "mappings")) {
            assertThat(get(managementPort, "/actuator/$path").statusCode()).describedAs(path).isEqualTo(401)
            assertThat(get(managementPort, "/actuator/$path", "root").statusCode()).describedAs(path).isEqualTo(404)
        }
        assertThat(get(managementPort, "/api/v1/tenants", "root").statusCode()).isEqualTo(404)
    }
}
