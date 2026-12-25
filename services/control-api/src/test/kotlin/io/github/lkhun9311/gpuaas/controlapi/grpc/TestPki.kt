package io.github.lkhun9311.gpuaas.controlapi.grpc

import java.nio.file.Files
import java.nio.file.Path
import java.time.Duration
import java.time.Instant
import okhttp3.tls.HeldCertificate

/** A serving CA made for this test run, and the certificate files the control API reads as it would read a mounted Secret. */
object TestPki {

    /** The name the serving certificate carries, as the Service's DNS name does in a cluster. */
    const val SERVER_NAME = "control-api.test"

    private val ca = authority("the serving CA")

    val dir: Path = Files.createTempDirectory("control-api-tls").also { it.toFile().deleteOnExit() }

    @JvmStatic
    val certificateFile: String = dir.resolve("tls.crt").toString()

    @JvmStatic
    val privateKeyFile: String = dir.resolve("tls.key").toString()

    /** What a client is given to trust. */
    val caFile = file("ca.crt", ca.certificatePem())

    /** A CA of the same shape that signed nothing the server presents. */
    val otherCaFile = file("other-ca.crt", authority("another CA").certificatePem())

    init {
        write(dir, issue())
    }

    /** @param age how long ago the certificate's one day of validity began; negative for one that begins later */
    fun issue(age: Duration = Duration.ofMinutes(1)): HeldCertificate {
        val from = Instant.now().minus(age)
        return HeldCertificate.Builder().commonName(SERVER_NAME).addSubjectAlternativeName(SERVER_NAME).signedBy(ca)
            .validityInterval(from.toEpochMilli(), from.plus(Duration.ofDays(1)).toEpochMilli()).build()
    }

    /** Writes the pair under the names a Kubernetes TLS Secret is mounted with. */
    fun write(to: Path, cert: HeldCertificate, key: HeldCertificate = cert) {
        Files.writeString(to.resolve("tls.crt"), cert.certificatePem())
        Files.writeString(to.resolve("tls.key"), key.privateKeyPkcs8Pem())
    }

    private fun authority(name: String) = HeldCertificate.Builder().commonName(name).certificateAuthority(0).build()

    private fun file(name: String, content: String) = Files.writeString(dir.resolve(name), content).toFile()
}
