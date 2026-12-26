package io.github.lkhun9311.gpuaas.controlapi.release;

import io.github.lkhun9311.gpuaas.controlapi.error.InvalidRequestException;
import java.util.regex.Pattern;

/**
 * A tenant's gateway key on its way from a caller to the gateway.
 * It is a type of its own so that a log line or an exception that names it shows no key.
 */
public final class TenantApiKey {

    /** Printable ASCII without spaces, so a key can be sent as a header and an error about it never quotes it. */
    private static final Pattern FORM = Pattern.compile("[\\x21-\\x7e]{1,512}");

    private final String secret;

    private TenantApiKey(String secret) {
        this.secret = secret;
    }

    /** @param value the key as sent, or empty when the caller sent none */
    public static TenantApiKey of(String value) {
        if (!value.isEmpty() && !FORM.matcher(value).matches()) {
            throw new InvalidRequestException("tenant_api_key is not a gateway API key");
        }
        return new TenantApiKey(value);
    }

    public boolean absent() {
        return secret.isEmpty();
    }

    /** The key itself, for the one header it goes into. */
    public String reveal() {
        return secret;
    }

    @Override
    public String toString() {
        return absent() ? "no tenant key" : "a tenant key";
    }
}
