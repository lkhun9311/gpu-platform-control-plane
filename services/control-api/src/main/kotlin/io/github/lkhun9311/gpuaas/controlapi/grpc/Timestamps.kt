package io.github.lkhun9311.gpuaas.controlapi.grpc

import com.google.protobuf.Timestamp
import com.google.protobuf.util.Timestamps
import io.grpc.Status
import io.grpc.StatusException
import java.time.Instant
import java.time.OffsetDateTime
import java.time.ZoneOffset

fun OffsetDateTime.toTimestamp(): Timestamp {
    val i = toInstant()
    return Timestamp.newBuilder().setSeconds(i.epochSecond).setNanos(i.nano).build()
}

/**
 * A caller's Timestamp as a time, or INVALID_ARGUMENT when it is outside what a Timestamp may hold.
 * Without the check, nanos of a second or more would be carried into the seconds and an out-of-range second would be
 * accepted as a year past 9999, so a malformed window would be answered as if it were a real one.
 *
 * @param field the request field, named in the refusal so the caller can find it
 */
fun Timestamp.toOffsetDateTime(field: String): OffsetDateTime {
    if (!Timestamps.isValid(seconds, nanos)) {
        throw StatusException(
            Status.INVALID_ARGUMENT.withDescription(
                "$field is not a valid Timestamp: seconds must fall in 0001-01-01..9999-12-31 and nanos in 0..999999999",
            ),
        )
    }
    return OffsetDateTime.ofInstant(Instant.ofEpochSecond(seconds, nanos.toLong()), ZoneOffset.UTC)
}
