package io.github.lkhun9311.gpuaas.controlapi.key;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.security.SecureRandom;
import java.util.Base64;
import java.util.HexFormat;

/** Minting and hashing of API keys. */
public final class KeyMaterial {

    /** Marks a key as one this service issued, so a leaked one is recognisable in a log or a scanner. */
    public static final String KEY_PREFIX = "gpk_";

    /**
     * The gateway's Secret entry prefix for a key stored by its hash.
     * It must match HashedKeyPrefix in internal/gateway/tenant.go, which is why a test pins both to the same vector.
     */
    public static final String ENTRY_PREFIX = "sha256-";

    private static final SecureRandom RANDOM = new SecureRandom();

    private KeyMaterial() {}

    /** A new key with 256 bits of randomness. */
    public static String mint() {
        byte[] b = new byte[32];
        RANDOM.nextBytes(b);
        return KEY_PREFIX + Base64.getUrlEncoder().withoutPadding().encodeToString(b);
    }

    /** The lowercase hex SHA-256 of the key, which is all the database and the Secret ever hold. */
    public static String hash(String key) {
        try {
            byte[] d = MessageDigest.getInstance("SHA-256").digest(key.getBytes(StandardCharsets.UTF_8));
            return HexFormat.of().formatHex(d);
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 is missing from this JVM", e);
        }
    }

    /** The part of a key shown in listings: enough to tell keys apart, far too little to use. */
    public static String displayPrefix(String key) {
        return key.substring(0, Math.min(key.length(), KEY_PREFIX.length() + 6));
    }
}
