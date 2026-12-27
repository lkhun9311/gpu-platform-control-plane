package io.github.lkhun9311.gpuaas.controlapi.usage;

import java.nio.charset.Charset;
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

    private LoggedRequestId() {}

    /**
     * @param sent the charset that gives back the bytes the caller sent, because the gateway hashes those
     */
    public static String of(String id, Charset sent) {
        if (PLAIN.matcher(id).matches()) {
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
