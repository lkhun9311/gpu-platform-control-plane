package io.github.lkhun9311.gpuaas.controlapi.maintenance;

import java.time.OffsetDateTime;
import java.util.UUID;

/**
 * One node's planned time out of service.
 *
 * @param nodeUid the node it was requested for; one made again under the same name has another
 * @param expectedGpus how many GPUs the node has to offer before it is given back
 * @param gpusGiven whether the caller named that number
 * @param blockedBy what keeps it in its phase, in words, or empty
 * @param checksSince since when every check of the return has held, or null while one does not
 * @param version what a transition is conditional on
 */
public record Maintenance(
        UUID id,
        String nodeName,
        String nodeUid,
        long expectedGpus,
        boolean gpusGiven,
        String reason,
        Phase phase,
        String blockedBy,
        OffsetDateTime checksSince,
        long version,
        String requestedBy,
        OffsetDateTime requestedAt,
        OffsetDateTime phaseAt) {}
