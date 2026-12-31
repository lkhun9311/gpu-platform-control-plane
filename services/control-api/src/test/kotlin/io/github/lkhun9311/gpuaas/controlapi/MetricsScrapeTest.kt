package io.github.lkhun9311.gpuaas.controlapi

import com.fasterxml.jackson.databind.JsonNode
import com.fasterxml.jackson.databind.ObjectMapper
import java.nio.file.Files
import java.nio.file.Path
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test
import org.yaml.snakeyaml.Yaml

/**
 * The ServiceMonitor, the Service it selects, the Pod behind that and the port this service opens name each other.
 * A monitor that selects nothing is no error to Prometheus, so only a check like this one tells.
 *
 * Mutations that turn this red: rename the Service's label or port, move the management port, or put it in the Service
 * callers use.
 */
class MetricsScrapeTest {

    private val deployed = documents(Path.of("deploy/kind.yaml"))
    private val monitor = documents(PROMETHEUS.resolve("control_api_monitor.yaml")).single()

    private fun documents(file: Path): List<JsonNode> =
        Yaml().loadAll(Files.readString(file)).filterNotNull().map { ObjectMapper().valueToTree(it) }

    private fun JsonNode.name() = at("/metadata/name").asText()

    private fun JsonNode.holds(labels: JsonNode) = labels.properties().all { (k, v) -> path(k) == v }

    @Test
    fun `the monitor selects one Service that leads to the management port`() {
        assertThat(Files.readString(PROMETHEUS.resolve("kustomization.yaml"))).contains("\n- control_api_monitor.yaml\n")
        assertThat(monitor["kind"].asText()).isEqualTo("ServiceMonitor")
        val namespaces = monitor.at("/spec/namespaceSelector/matchNames").map { it.asText() }
        val wanted = monitor.at("/spec/selector/matchLabels")
        assertThat(wanted).isNotEmpty()
        val service = deployed.single {
            it["kind"].asText() == "Service" && it.at("/metadata/namespace").asText() in namespaces && it.at("/metadata/labels").holds(wanted)
        }
        val pod = deployed.single { it["kind"].asText() == "Deployment" && it.name() == "control-api" }.at("/spec/template")
        assertThat(pod.at("/metadata/labels").holds(service.at("/spec/selector"))).isTrue()

        val endpoint = monitor.at("/spec/endpoints").single()
        assertThat(endpoint["path"].asText()).isEqualTo("/actuator/prometheus")
        val servicePort = service.at("/spec/ports").single { it["name"] == endpoint["port"] }
        val ports = pod.at("/spec/containers").flatMap { it["ports"] }
        val containerPort = ports.single { it["name"] == servicePort["targetPort"] }["containerPort"].asInt()
        val setting = documents(Path.of("src/main/resources/application.yaml")).single().at("/management/server/port").asText()
        assertThat(setting).isEqualTo("\${CONTROL_API_MANAGEMENT_PORT:$containerPort}")
    }

    @Test
    fun `the Service callers use does not lead to the management port`() {
        val public = deployed.single { it["kind"].asText() == "Service" && it.name() == "control-api" }
        assertThat(public.at("/spec/ports").map { it["targetPort"].asText() }).containsExactlyInAnyOrder("http", "grpc")
    }

    companion object {
        private val PROMETHEUS: Path = Path.of("../../config/prometheus")
    }
}
