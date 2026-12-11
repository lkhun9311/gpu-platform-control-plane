package io.github.lkhun9311.gpuaas.controlapi.key;

import java.time.OffsetDateTime;
import java.util.List;
import java.util.UUID;

/** A key as listings show it; the secret is never in it. */
public record ApiKey(
        UUID id,
        String tenantId,
        String keyPrefix,
        List<String> scopes,
        int version,
        String status,
        OffsetDateTime createdAt,
        String createdBy,
        OffsetDateTime revokedAt,
        String revokedBy) {}
