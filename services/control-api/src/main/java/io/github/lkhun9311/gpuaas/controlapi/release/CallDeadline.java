package io.github.lkhun9311.gpuaas.controlapi.release;

import java.util.OptionalLong;
import java.util.concurrent.TimeUnit;
import java.util.function.Supplier;

/**
 * The time by which the call running on this thread must end, for a request to the cluster that must not outlive it.
 *
 * <p>The caller's deadline interrupts the thread that waits for the apiserver, and that interrupt stops only the wait.
 * A write still being sent goes on without it, so the write itself has to carry what is left of the deadline.
 * It is kept per thread because the blocking call runs on one worker thread from start to end, and the port the use
 * case calls the adapter through has no place for a transport's deadline.
 */
public final class CallDeadline {

    private static final ThreadLocal<Long> DEADLINE = new ThreadLocal<>();

    private CallDeadline() {
    }

    /**
     * Runs the block with the deadline set for this thread, and clears it afterwards.
     *
     * @param deadlineNanos the deadline on the {@link System#nanoTime()} clock
     */
    public static <T> T within(long deadlineNanos, Supplier<T> block) {
        Long outer = DEADLINE.get();
        DEADLINE.set(deadlineNanos);
        try {
            return block.get();
        } finally {
            if (outer == null) {
                DEADLINE.remove();
            } else {
                DEADLINE.set(outer);
            }
        }
    }

    /** What is left of this thread's deadline in milliseconds, never below 0, or empty when no deadline is set. */
    public static OptionalLong remainingMillis() {
        Long deadline = DEADLINE.get();
        if (deadline == null) {
            return OptionalLong.empty();
        }
        return OptionalLong.of(Math.max(0, TimeUnit.NANOSECONDS.toMillis(deadline - System.nanoTime())));
    }
}
