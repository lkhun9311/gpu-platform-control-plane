package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.nio.charset.Charset;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.HexFormat;
import java.util.regex.Pattern;

/**
 * The form of a caller's X-Request-Id that goes on log lines, the same one the gateway writes (StoredRequestID).
 *
 * <p>The id arrives before the caller is authenticated, so only a short plain one is kept and any other is hashed.
 */
public final class LoggedRequestId {

    private static final Pattern PLAIN = Pattern.compile("[A-Za-z0-9._-]{1,64}");
    /** What config/incident-logs/collector-config.yaml masks; a stored line could not be found by an id it masked. */
    public static final String MASKED_IN_LOGS =
            "(?i)bearer\\s+\\S+|gpk_[A-Za-z0-9_-]+|eyJ[A-Za-z0-9_-]+\\.[A-Za-z0-9_-]+\\.[A-Za-z0-9_-]*";
    private static final Pattern MASKED = Pattern.compile(MASKED_IN_LOGS);
    private static final Pattern HASH = Pattern.compile("sha256:[0-9a-f]{64}");

    private LoggedRequestId() {}

    /**
     * The form of an id read from the usage ledger.
     * The gateway keeps an id that fits no row as this same hash (LedgerRequestID), and never a caller's text of that form.
     */
    public static String ofLedger(String id) {
        return HASH.matcher(id).matches() ? id : of(id, StandardCharsets.UTF_8);
    }

    /**
     * @param sent the charset that gives back the bytes the caller sent, because the gateway hashes those
     */
    public static String of(String id, Charset sent) {
        if (PLAIN.matcher(id).matches() && !MASKED.matcher(id).find()) {
            return id;
        }
        try {
            byte[] hash = MessageDigest.getInstance("SHA-256").digest(id.getBytes(sent));
            return "sha256:" + HexFormat.of().formatHex(hash);
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("every Java runtime has SHA-256", e);
        }
    }
}
