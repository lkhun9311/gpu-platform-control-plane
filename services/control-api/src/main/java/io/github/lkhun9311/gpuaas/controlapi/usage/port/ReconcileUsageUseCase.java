package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import java.time.OffsetDateTime;
import java.util.List;

/** Compares a gateway's own report with this ledger's copy for one source and window. */
public interface ReconcileUsageUseCase {

    /** One tenant's figures on both sides; a row matches when all three agree. */
    record ReconciledTenant(
            String tenant,
            long gatewayRequests,
            long ledgerRequests,
            long gatewayInputTokens,
            long ledgerInputTokens,
            long gatewayOutputTokens,
            long ledgerOutputTokens,
            boolean matched) {}

    /**
     * The gateway's report against this ledger for one source and window.
     *
     * @param gatewayLostRecords records the gateway itself could not write, which neither side can count
     * @param conflicts entries that arrived twice with different content, over the source's whole history
     */
    record Reconciliation(
            String source,
            OffsetDateTime from,
            OffsetDateTime to,
            boolean matched,
            long gatewayLostRecords,
            long conflicts,
            List<ReconciledTenant> tenants) {}

    /**
     * Pulls the source first, so a row the gateway wrote a moment ago is not reported as missing.
     *
     * @throws io.github.lkhun9311.gpuaas.controlapi.usage.UnknownSourceException for a source not configured
     */
    Reconciliation reconcile(String source, OffsetDateTime from, OffsetDateTime to);
}
