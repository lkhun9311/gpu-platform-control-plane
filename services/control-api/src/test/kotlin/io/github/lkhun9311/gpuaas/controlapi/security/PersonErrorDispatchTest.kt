package io.github.lkhun9311.gpuaas.controlapi.security

import io.github.lkhun9311.gpuaas.controlapi.PostgresTest
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.util.Base64
import org.assertj.core.api.Assertions.assertThat
import org.junit.jupiter.api.Test
import org.springframework.boot.test.context.SpringBootTest
import org.springframework.boot.test.web.server.LocalServerPort
import org.springframework.context.annotation.Import
import org.springframework.web.bind.annotation.GetMapping
import org.springframework.web.bind.annotation.RestController

/**
 * A failure of this API is a failure to a person too, and not a refusal of who they are.
 * The console ends a session on a 401, so an outage told as one would sign everyone out.
 *
 * It runs a real server, because MockMvc makes no error dispatch, and that dispatch is where the caller was lost.
 *
 * Mutation that turns this red: do not save the context in [PersonTokenFilter].
 */
@SpringBootTest(webEnvironment = SpringBootTest.WebEnvironment.RANDOM_PORT)
@Import(PersonErrorDispatchTest.Broken::class)
class PersonErrorDispatchTest : PostgresTest() {

    @RestController
    class Broken {
        @GetMapping("/broken")
        fun broken(): String = throw IllegalStateException("an outage")
    }

    @LocalServerPort var port = 0

    private fun status(authorization: String): Int = HttpClient.newHttpClient().use { client ->
        val request = HttpRequest.newBuilder(URI("http://127.0.0.1:$port/broken")).header("Authorization", authorization)
        client.send(request.build(), HttpResponse.BodyHandlers.discarding()).statusCode()
    }

    @Test
    fun aFailureIsNotTurnedIntoARefusal() {
        val basic = Base64.getEncoder().encodeToString("root:root-pw".toByteArray())
        assertThat(status("Basic $basic")).describedAs("an account").isEqualTo(500)
        assertThat(status("Bearer ${TestIssuer.person()}")).describedAs("a person").isEqualTo(500)
        assertThat(status("Bearer ${TestIssuer.person { audience("another-client") }}")).isEqualTo(401)
    }
}
