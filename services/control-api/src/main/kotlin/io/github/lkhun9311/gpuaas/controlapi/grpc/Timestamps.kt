package io.github.lkhun9311.gpuaas.controlapi.grpc

import com.google.protobuf.Timestamp
import java.time.Instant
import java.time.OffsetDateTime
import java.time.ZoneOffset

fun OffsetDateTime.toTimestamp(): Timestamp {
    val i = toInstant()
    return Timestamp.newBuilder().setSeconds(i.epochSecond).setNanos(i.nano).build()
}

fun Timestamp.toOffsetDateTime(): OffsetDateTime =
    OffsetDateTime.ofInstant(Instant.ofEpochSecond(seconds, nanos.toLong()), ZoneOffset.UTC)
