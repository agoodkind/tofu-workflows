package io.terrakube.executor.service.executor;

import java.time.Duration;
import java.util.Objects;
import java.util.concurrent.atomic.AtomicBoolean;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.beans.factory.annotation.Value;
import org.springframework.boot.availability.AvailabilityChangeEvent;
import org.springframework.boot.availability.ReadinessState;
import org.springframework.context.ApplicationEventPublisher;
import org.springframework.context.SmartLifecycle;
import org.springframework.stereotype.Component;

/** Wait for an active Terrakube job to finish before Spring stops web and storage beans on SIGTERM. */
@Component
public final class GracefulShutdownDrain implements SmartLifecycle {
    private static final Logger log = LoggerFactory.getLogger(GracefulShutdownDrain.class);
    private static final Duration DEFAULT_POLL_INTERVAL = Duration.ofMillis(500);

    private final ExecutorCapacityGate capacityGate;
    private final ApplicationEventPublisher eventPublisher;
    private final Duration maxDrainDuration;
    private final Duration pollInterval;
    private final AtomicBoolean running = new AtomicBoolean(false);

    @Autowired
    public GracefulShutdownDrain(
            ExecutorCapacityGate capacityGate,
            ApplicationEventPublisher eventPublisher,
            @Value("${io.terrakube.executor.shutdown.drainTimeoutSeconds:1500}") long drainTimeoutSeconds) {
        this(capacityGate, eventPublisher, Duration.ofSeconds(drainTimeoutSeconds), DEFAULT_POLL_INTERVAL);
    }

    GracefulShutdownDrain(
            ExecutorCapacityGate capacityGate,
            ApplicationEventPublisher eventPublisher,
            Duration maxDrainDuration,
            Duration pollInterval) {
        this.capacityGate = Objects.requireNonNull(capacityGate, "capacityGate must not be null");
        this.eventPublisher = Objects.requireNonNull(eventPublisher, "eventPublisher must not be null");
        this.maxDrainDuration = Objects.requireNonNull(maxDrainDuration, "maxDrainDuration must not be null");
        this.pollInterval = Objects.requireNonNull(pollInterval, "pollInterval must not be null");
    }

    @Override
    public void start() {
        running.set(true);
    }

    @Override
    public void stop() {
        if (!running.compareAndSet(true, false)) {
            return;
        }
        AvailabilityChangeEvent.publish(eventPublisher, this, ReadinessState.REFUSING_TRAFFIC);
        if (capacityGate.tryAcquire()) {
            log.info("Executor is idle; proceeding with shutdown");
            return;
        }
        log.info("Waiting up to {}s for active Terrakube job to finish before shutdown", maxDrainDuration.toSeconds());
        long deadlineNanos = System.nanoTime() + maxDrainDuration.toNanos();
        while (!capacityGate.tryAcquire()) {
            long remainingNanos = deadlineNanos - System.nanoTime();
            if (remainingNanos <= 0) {
                log.warn("Active Terrakube job did not finish within {}s; continuing shutdown", maxDrainDuration.toSeconds());
                return;
            }
            long sleepMillis = Math.min(pollInterval.toMillis(), Math.max(1L, remainingNanos / 1_000_000L));
            try {
                Thread.sleep(sleepMillis);
            } catch (InterruptedException interrupted) {
                Thread.currentThread().interrupt();
                log.warn("Interrupted while waiting for active Terrakube job to finish; continuing shutdown");
                return;
            }
        }
        log.info("Active Terrakube job finished; continuing shutdown");
    }

    @Override
    public boolean isRunning() {
        return running.get();
    }

    @Override
    public int getPhase() {
        return Integer.MAX_VALUE;
    }
}
