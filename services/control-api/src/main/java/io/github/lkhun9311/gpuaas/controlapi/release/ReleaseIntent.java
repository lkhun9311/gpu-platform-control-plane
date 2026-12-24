package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import java.util.Objects;
import java.util.regex.Pattern;

/**
 * What a write was decided on, and which operation it is.
 *
 * @param expectedUid the UID of the object the caller read, or empty when it names none
 * @param expectedGeneration the generation the caller read, or 0 when it names none
 * @param operationId the caller's name for this operation, or empty; the same one sent again is the same operation
 */
public record ReleaseIntent(String expectedUid, long expectedGeneration, String operationId) {

    /** A write guarded only against a change during the call. */
    public static final ReleaseIntent NONE = new ReleaseIntent("", 0, "");

    private static final Pattern OPERATION_ID = Pattern.compile("[A-Za-z0-9._:-]{1,128}");

    public ReleaseIntent {
        expectedUid = Objects.requireNonNullElse(expectedUid, "");
        operationId = Objects.requireNonNullElse(operationId, "");
    }

    public boolean namesOperation() {
        return !operationId.isEmpty();
    }

    /**
     * Refuses an intent that would be checked less than its caller believes.
     * An operation ID needs the whole precondition, because IDs are forgotten after a while and the precondition is
     * then the only thing that refuses the retry.
     *
     * @param partialAllowed whether half a precondition without an operation ID is accepted, as rollbacks always did
     */
    void requireUsable(boolean partialAllowed) {
        // A rollback without an ID has always been compared with whatever it was sent, and a negative one matches nothing.
        if (expectedGeneration < 0 && (namesOperation() || !partialAllowed)) {
            throw new InvalidRequestException("the expected generation must not be negative");
        }
        if (namesOperation() && !OPERATION_ID.matcher(operationId).matches()) {
            throw new InvalidRequestException(
                    "operation_id must be 1 to 128 letters, digits, dots, underscores, colons or hyphens");
        }
        boolean uid = !expectedUid.isEmpty();
        boolean generation = expectedGeneration != 0;
        if (namesOperation() && !(uid && generation)) {
            throw new InvalidRequestException("operation_id needs the expected UID and generation");
        }
        if (uid != generation && !partialAllowed) {
            throw new InvalidRequestException("the expected UID and generation come together or not at all");
        }
    }

    /** Whether the object is still the one named; what is not named is not compared. */
    boolean matches(RolloutStatus at) {
        return (expectedUid.isEmpty() || expectedUid.equals(at.uid()))
                && (expectedGeneration == 0 || expectedGeneration == at.generation());
    }
}
