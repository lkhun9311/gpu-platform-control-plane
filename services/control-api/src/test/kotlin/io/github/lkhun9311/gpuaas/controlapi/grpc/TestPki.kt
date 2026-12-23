package io.github.lkhun9311.gpuaas.controlapi.grpc

import java.nio.file.Files
import java.nio.file.Path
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

    fun issue(name: String = SERVER_NAME): HeldCertificate =
        HeldCertificate.Builder().commonName(name).addSubjectAlternativeName(name).signedBy(ca).build()

    /** Writes the pair under the names a Kubernetes TLS Secret is mounted with. */
    fun write(to: Path, cert: HeldCertificate, key: HeldCertificate = cert) {
        Files.writeString(to.resolve("tls.crt"), cert.certificatePem())
        Files.writeString(to.resolve("tls.key"), key.privateKeyPkcs8Pem())
    }

    private fun authority(name: String) = HeldCertificate.Builder().commonName(name).certificateAuthority(0).build()

    private fun file(name: String, content: String) = Files.writeString(dir.resolve(name), content).toFile()
}
