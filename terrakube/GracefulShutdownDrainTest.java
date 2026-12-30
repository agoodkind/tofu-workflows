package test;

import io.terrakube.executor.service.executor.ExecutorCapacityGate;
import io.terrakube.executor.service.executor.GracefulShutdownDrain;
import java.lang.reflect.Constructor;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import org.springframework.boot.availability.AvailabilityChangeEvent;
import org.springframework.boot.availability.ReadinessState;
import org.springframework.context.ApplicationEventPublisher;

public final class GracefulShutdownDrainTest {
    public static void main(String[] args) throws Exception {
        testIdleShutdownAcquiresGateImmediately();
        testBusyShutdownWaitsForActiveJobToFinish();
    }

    private static GracefulShutdownDrain newDrain(
            ExecutorCapacityGate gate,
            ApplicationEventPublisher publisher,
            Duration timeout,
            Duration poll) throws Exception {
        Constructor<GracefulShutdownDrain> ctor = GracefulShutdownDrain.class.getDeclaredConstructor(
                ExecutorCapacityGate.class, ApplicationEventPublisher.class, Duration.class, Duration.class);
        ctor.setAccessible(true);
        return ctor.newInstance(gate, publisher, timeout, poll);
    }

    private static void testIdleShutdownAcquiresGateImmediately() throws Exception {
        ExecutorCapacityGate gate = new ExecutorCapacityGate();
        List<Object> events = new ArrayList<>();
        GracefulShutdownDrain drain = newDrain(gate, events::add, Duration.ofSeconds(5), Duration.ofMillis(5));
        drain.start();
        drain.stop();

        if (gate.tryAcquire()) {
            throw new AssertionError("Shutdown drain must hold the capacity gate so new jobs are rejected.");
        }
        if (drain.isRunning()) {
            throw new AssertionError("Shutdown drain must report not running after stop.");
        }
        assertRefusingTrafficPublished(events);
    }

    private static void testBusyShutdownWaitsForActiveJobToFinish() throws Exception {
        ExecutorCapacityGate gate = new ExecutorCapacityGate();
        if (!gate.tryAcquire()) {
            throw new AssertionError("Expected idle capacity gate.");
        }
        List<Object> events = new ArrayList<>();
        GracefulShutdownDrain drain = newDrain(gate, events::add, Duration.ofSeconds(5), Duration.ofMillis(5));
        drain.start();

        CountDownLatch stopReturned = new CountDownLatch(1);
        Thread shutdownThread = new Thread(() -> {
            drain.stop();
            stopReturned.countDown();
        });
        shutdownThread.start();

        if (stopReturned.await(50, TimeUnit.MILLISECONDS)) {
            throw new AssertionError("Shutdown drain returned while an active job still held the capacity gate.");
        }

        gate.release();
        if (!stopReturned.await(2, TimeUnit.SECONDS)) {
            throw new AssertionError("Shutdown drain did not finish after the active job released the gate.");
        }
        if (gate.tryAcquire()) {
            throw new AssertionError("Shutdown drain must claim the gate after the active job finishes.");
        }
        assertRefusingTrafficPublished(events);
    }

    private static void assertRefusingTrafficPublished(List<Object> events) {
        boolean found = events.stream()
                .filter(AvailabilityChangeEvent.class::isInstance)
                .map(AvailabilityChangeEvent.class::cast)
                .anyMatch(event -> event.getState() == ReadinessState.REFUSING_TRAFFIC);
        if (!found) {
            throw new AssertionError("Shutdown drain must publish ReadinessState.REFUSING_TRAFFIC.");
        }
    }
}
