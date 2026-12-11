package io.github.lkhun9311.gpuaas.billing.infracost

import io.github.lkhun9311.gpuaas.billing.infracost.aws.OpenIntervalException
import io.github.lkhun9311.gpuaas.billing.infracost.aws.SessionEvidence
import java.nio.file.Files
import java.nio.file.Path
import java.time.Instant
import java.util.concurrent.TimeUnit
import org.assertj.core.api.Assertions.assertThat
import org.assertj.core.api.Assertions.assertThatThrownBy
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.io.TempDir

/**
 * Runs record_instance_time, taken from hack/eks-gitops-session.sh as committed, against a stub `aws`, and reads what it
 * writes with the parser billing rates from.
 * The producer and the consumer of instances.tsv are tested together, so neither can drift to a format the other
 * does not hold; no AWS API is called.
 */
class SessionRecordingTest {

    private val script: Path = Path.of("../../hack/eks-gitops-session.sh")

    private fun function(): String {
        val lines = Files.readAllLines(script)
        val start = lines.indexOf("record_instance_time() {")
        check(start >= 0) { "record_instance_time is no longer in $script" }
        val end = (start until lines.size).first { lines[it] == "}" }
        return lines.subList(start, end + 1).joinToString("\n")
    }

    @Test
    fun `only instances EC2 reports terminated get an end, and billing refuses to rate an open one`(@TempDir dir: Path) {
        val bin = Files.createDirectories(dir.resolve("bin"))
        val ex = Files.createDirectories(dir.resolve("ex"))
        val calls = dir.resolve("calls")
        Files.writeString(
            bin.resolve("aws"),
            """
            #!/usr/bin/env bash
            echo "${'$'}*" >> "${'$'}CALLS"
            case "${'$'}*" in
              *describe-instances*i-aaa*) printf 'g5.xlarge\tap-northeast-2d\tspot\t2026-12-07T05:55:52+00:00\tterminated\tUser initiated (2026-12-07 07:20:15 GMT)\n';;
              *describe-instances*i-bbb*) printf 'g5.xlarge\tap-northeast-2a\tspot\t2026-12-07T06:00:00+00:00\trunning\t\n';;
              *describe-instances*i-ccc*) echo "An error occurred (RequestLimitExceeded)"; exit 254;;
              *describe-instances*i-ddd*) printf 'g5.xlarge\tap-northeast-2d\tNone\t2026-12-07T06:10:00+00:00\tterminated\tServer.SpotInstanceTermination\n';;
              *describe-spot-price-history*) echo '{"SpotPriceHistory": []}';;
            esac
            """.trimIndent() + "\n",
        )
        bin.resolve("aws").toFile().setExecutable(true)
        Files.writeString(
            dir.resolve("run.sh"),
            "set -uo pipefail\nEXDIR=\"$ex\"\nREGION=ap-northeast-2\nlog() { echo \"LOG: \$*\"; }\n" + function() +
                "\nrecord_instance_time i-aaa i-bbb i-ccc i-ddd\n",
        )
        val p = ProcessBuilder("bash", dir.resolve("run.sh").toString())
            .redirectErrorStream(true)
            .also {
                it.environment()["PATH"] = "$bin:" + System.getenv("PATH")
                it.environment()["CALLS"] = calls.toString()
            }
            .start()
        val out = p.inputStream.bufferedReader().readText()
        check(p.waitFor(30, TimeUnit.SECONDS)) { "record_instance_time did not finish: $out" }
        assertThat(p.exitValue()).describedAs(out).isEqualTo(0)

        val tsv = Files.readString(ex.resolve(SessionEvidence.INSTANCES))
        val rows = tsv.lines().filter { it.isNotBlank() }
        assertThat(rows).hasSize(5)
        assertThat(tsv).doesNotContain("i-aaa", "i-bbb", "i-ccc", "i-ddd")
        // Running and unreadable instances are open: no end time, end_source "open".
        assertThat(rows[2].split('\t').takeLast(2)).containsExactly("", "open")
        assertThat(rows[3].split('\t').takeLast(2)).containsExactly("", "open")
        // The whole file is refused, because two of its instances may still be billing.
        assertThatThrownBy { SessionEvidence.parseInstances(tsv) }.isInstanceOf(OpenIntervalException::class.java)
        // The closed ones are what a rating may use: EC2's own end for gpu-1, an upper bound after termination for gpu-4.
        val closed = SessionEvidence.parseInstances(listOf(rows[0], rows[1], rows[4]).joinToString("\n"))
        assertThat(closed.map { it.label }).containsExactly("gpu-1", "gpu-4")
        assertThat(closed[0].end).isEqualTo(Instant.parse("2026-12-07T07:20:15Z"))
        assertThat(closed[1].lifecycle).isEqualTo(Lifecycle.ON_DEMAND)
        assertThat(rows[4].split('\t').last()).isEqualTo("observed-after")
        // The price history spans the closed Spot instance only.
        assertThat(Files.readAllLines(calls).single { "describe-spot-price-history" in it })
            .contains("--start-time 2026-12-07T05:55:52+00:00 --end-time 2026-12-07T07:20:15+00:00")
    }

    @Test
    fun `both cleanup paths write the instance record, before a failed scale-down can return`() {
        val lines = Files.readAllLines(script)
        // Serving sessions end in gpu_down, training and study sessions in train_down; either alone leaves paid runs unrated.
        for (name in listOf("gpu_down", "train_down")) {
            val start = lines.indexOf("$name() {")
            check(start >= 0) { "$name is no longer in $script" }
            val body = lines.subList(start, (start until lines.size).first { lines[it] == "}" })
            val record = body.indexOfFirst { "record_instance_time \$ids" in it }
            assertThat(record).describedAs("$name calls record_instance_time").isGreaterThanOrEqualTo(0)
            val failed = body.indexOfFirst { "bad \"S6" in it }
            val earlyReturn = (maxOf(failed, 0) until body.size).firstOrNull { body[it].trim() == "return 0" }
            if (failed >= 0 && earlyReturn != null) {
                assertThat(record).describedAs("$name records before returning on a failed scale-down").isLessThan(earlyReturn)
            }
        }
    }
}
