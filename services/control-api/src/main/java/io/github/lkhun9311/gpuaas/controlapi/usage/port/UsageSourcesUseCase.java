package io.github.lkhun9311.gpuaas.controlapi.usage.port;

import io.github.lkhun9311.gpuaas.controlapi.security.Caller;
import java.time.OffsetDateTime;
import java.util.List;

/** The gateway replicas this service reads usage from, and the decision that one of them is gone. */
public interface UsageSourcesUseCase {

    /**
     * One source.
     *
     * @param configured whether the configuration names it
     * @param holdsInvoices whether a window stays open until this source has been read past its end
     * @param caughtUp rows of it that ended before this are all in the ledger; null when it never caught up
     * @param stoppedAt when an administrator said it stopped; null when nobody has
     */
    record UsageSource(String source, boolean configured, boolean holdsInvoices, OffsetDateTime caughtUp, OffsetDateTime stoppedAt) {}

    /**
     * That a removed replica will give no more rows.
     *
     * @param stoppedAt the time after which it served nothing
     * @param reason one line for the audit log
     */
    record Retirement(OffsetDateTime stoppedAt, String reason) {}

    List<UsageSource> sources();

    /**
     * Retires a source that is no longer configured.
     * Windows after stoppedAt are no longer held by it, and the span between its last read and stoppedAt becomes a gap
     * that needs a decision of its own.
     *
     * @throws io.github.lkhun9311.gpuaas.controlapi.error.NotFoundException for a source this service never met
     * @throws io.github.lkhun9311.gpuaas.controlapi.usage.SourceConflictException for one that is configured, still
     *     has a name, is already retired, or gave a row that ended after stoppedAt
     */
    UsageSource retire(Caller caller, String source, Retirement retirement);
}
