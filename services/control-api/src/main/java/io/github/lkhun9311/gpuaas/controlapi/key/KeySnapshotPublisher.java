package io.github.lkhun9311.gpuaas.controlapi.key;

import java.util.Map;

/** Where the key set goes for the gateway to read. */
public interface KeySnapshotPublisher {

    /**
     * Writes the key set at version.
     *
     * @param entries hex SHA-256 of each published key to its tenant
     * @return the version now in the target, which is higher than version when a newer writer got there first
     */
    long publish(long version, Map<String, String> entries);

    /** False when nothing is written anywhere, so no version may be recorded as published. */
    default boolean enabled() {
        return true;
    }

    /** The publisher used when publishing is switched off. */
    KeySnapshotPublisher DISABLED = new KeySnapshotPublisher() {
        @Override
        public long publish(long version, Map<String, String> entries) {
            throw new IllegalStateException("key snapshot publishing is off");
        }

        @Override
        public boolean enabled() {
            return false;
        }
    };
}
