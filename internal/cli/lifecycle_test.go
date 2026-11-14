//go:build unix

package cli

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/obs"
)

// events records what fake services did, in order.
type events struct {
	mu      sync.Mutex
	list    []string
	changed chan struct{}
}

func newEvents() *events { return &events{changed: make(chan struct{}, 1)} }

func (e *events) add(s string) {
	e.mu.Lock()
	e.list = append(e.list, s)
	e.mu.Unlock()
	select {
	case e.changed <- struct{}{}:
	default:
	}
}

func (e *events) String() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.list, ", ")
}

// waitFor blocks until the event has been recorded.
func (e *events) waitFor(t *testing.T, event string) {
	t.Helper()
	timeout := time.After(waitTimeout)
	for !strings.Contains(", "+e.String()+",", ", "+event+",") {
		select {
		case <-e.changed:
		case <-timeout:
			t.Fatalf("event %q never happened: %s", event, e.String())
		}
	}
}

// fakeService is a well-behaved service: it records its start, runs until
// cancelled (or until fail delivers an error), and records its stop.
type fakeService struct {
	name     string
	ev       *events
	startErr error
	// blockStart makes Start wait for its context to end and return its
	// error, as a slow start that honours cancellation does.
	blockStart bool
	// fail makes Run return what is sent on it, before any cancellation.
	fail chan error
	// stopErr is what Run returns after cancellation.
	stopErr error
	// hang makes Run ignore its cancellation until released.
	hang chan struct{}
	// running is closed when Run has begun.
	running chan struct{}
}

func newFake(ev *events, name string) *fakeService {
	return &fakeService{name: name, ev: ev, fail: make(chan error, 1), running: make(chan struct{})}
}

func (f *fakeService) service() Service {
	return Service{
		Name: f.name,
		Start: func(ctx context.Context) error {
			f.ev.add("start " + f.name)
			if f.blockStart {
				<-ctx.Done()
				f.ev.add("start of " + f.name + " cancelled")
				return ctx.Err()
			}
			return f.startErr
		},
		Run: func(ctx context.Context) error {
			close(f.running)
			select {
			case err := <-f.fail:
				f.ev.add("exit " + f.name)
				return err
			case <-ctx.Done():
			}
			if f.hang != nil {
				<-f.hang
			}
			f.ev.add("stop " + f.name)
			return f.stopErr
		},
	}
}

// runServices is the whole lifecycle for a fixed list: start every service,
// then wait.
func runServices(ctx context.Context, log *slog.Logger, services []Service, grace time.Duration, after func(time.Duration) <-chan time.Time) error {
	s := newSupervisor(ctx, log, grace, after)
	for _, svc := range services {
		if !s.Start(svc) { //nolint:contextcheck // the supervisor holds the context
			break
		}
	}
	s.Ready()
	return s.Wait()
}

// never is a grace period that does not end.
func never(time.Duration) <-chan time.Time { return nil }

func runFakes(ctx context.Context, after func(time.Duration) <-chan time.Time, fakes ...*fakeService) error {
	services := make([]Service, len(fakes))
	for i, f := range fakes {
		services[i] = f.service()
	}
	return runServices(ctx, obs.Discard(), services, time.Minute, after)
}

func TestServicesStartInOrderAndStopInReverse(t *testing.T) {
	ev := newEvents()
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	// A service that reports the cancellation itself is clean too.
	c.stopErr = context.Canceled
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runFakes(ctx, never, a, b, c) }()
	<-c.running
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("a requested shutdown returned %v", err)
	}
	// Each service stops only after the ones started later have stopped.
	if got, want := ev.String(), "start a, start b, start c, stop c, stop b, stop a"; got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
}

func TestServiceFailureStopsTheRest(t *testing.T) {
	boom := errors.New("listener closed")
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"error", boom, "b: listener closed"},
		{"nil return", nil, "b stopped unexpectedly"},
		{"cancelled on its own", context.Canceled, "b: context canceled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ev := newEvents()
			a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
			done := make(chan error, 1)
			go func() { done <- runFakes(context.Background(), never, a, b, c) }()
			<-c.running
			b.fail <- tt.err
			err := <-done
			if err == nil || err.Error() != tt.want {
				t.Fatalf("runServices = %v, want %q", err, tt.want)
			}
			if tt.err != nil && !errors.Is(err, tt.err) {
				t.Fatalf("the cause is not wrapped: %v", err)
			}
			if got, want := ev.String(), "start a, start b, start c, exit b, stop c, stop a"; got != want {
				t.Fatalf("events:\n got %s\nwant %s", got, want)
			}
		})
	}
}

func TestServiceStartFailureAbortsStartup(t *testing.T) {
	ev := newEvents()
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	b.startErr = errors.New("address already in use")
	err := runFakes(context.Background(), never, a, b, c)
	if err == nil || err.Error() != "start b: address already in use" || !errors.Is(err, b.startErr) {
		t.Fatalf("runServices = %v", err)
	}
	// b's Run is never called, c is never started, a is stopped.
	if got, want := ev.String(), "start a, start b, stop a"; got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
}

func TestServiceErrorDuringShutdownIsReported(t *testing.T) {
	ev := newEvents()
	a, b := newFake(ev, "a"), newFake(ev, "b")
	a.stopErr = errors.New("flush failed")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runFakes(ctx, never, a, b) }()
	<-b.running
	cancel()
	if err := <-done; err == nil || err.Error() != "a: flush failed" {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, start b, stop b, stop a"; got != want {
		t.Fatalf("events: %s", got)
	}
}

// A service that does not stop cannot hold the process: when the grace
// period ends the rest are cancelled without waiting and the result is an
// error that says services are still running. The test ends the grace
// period itself, once the well-behaved service has stopped: no real timer
// races anything.
func TestShutdownDeadline(t *testing.T) {
	ev := newEvents()
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	b.hang = make(chan struct{})
	defer close(b.hang)
	grace := make(chan time.Time)
	var asked time.Duration
	after := func(d time.Duration) <-chan time.Time {
		asked = d
		return grace
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runFakes(ctx, after, a, b, c) }()
	<-c.running
	cancel()
	ev.waitFor(t, "stop c") // c stopped in time; b is now being waited for
	select {
	case err := <-done:
		t.Fatalf("runServices returned %v while a service was still inside its grace period", err)
	case grace <- time.Now():
	}
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "b did not stop within 1m0s") || !errors.Is(err, errStillRunning) {
		t.Fatalf("runServices = %v", err)
	}
	if asked != time.Minute {
		t.Fatalf("the grace timer was armed for %v", asked)
	}
	// a was cancelled, not waited for.
	ev.waitFor(t, "stop a")
}

// A signal that arrives during startup stops the startup: what has started
// is stopped, what has not is never started.
func TestShutdownRequestedWhileStarting(t *testing.T) {
	ev := newEvents()
	a, b := newFake(ev, "a"), newFake(ev, "b")
	ctx, cancel := context.WithCancel(context.Background())
	first := a.service()
	start := first.Start
	first.Start = func(ctx context.Context) error {
		cancel()
		return start(ctx)
	}
	if err := runServices(ctx, obs.Discard(), []Service{first, b.service()}, time.Minute, never); err != nil {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, stop a"; got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	// Nothing to run at all is a clean, immediate stop once asked.
	if err := runServices(ctx, obs.Discard(), nil, time.Minute, nil); err != nil {
		t.Fatalf("runServices without services = %v", err)
	}
}

// Start gets a context the first signal cancels, so a slow start (a long
// recovery, a listener that waits) is abandoned instead of sitting out the
// signal. An interrupted start is a clean stop, not a failure.
func TestSignalCancelsAStartInProgress(t *testing.T) {
	ev := newEvents()
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	b.blockStart = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runFakes(ctx, never, a, b, c) }()
	ev.waitFor(t, "start b")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, start b, start of b cancelled, stop a"; got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
}

// A service that dies while a later one is still starting aborts that
// start, and is reported as the cause.
func TestServiceDyingAbortsAStartInProgress(t *testing.T) {
	ev := newEvents()
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	b.blockStart = true
	done := make(chan error, 1)
	go func() { done <- runFakes(context.Background(), never, a, b, c) }()
	ev.waitFor(t, "start b")
	boom := errors.New("listener closed")
	a.fail <- boom
	err := <-done
	if err == nil || err.Error() != "a: listener closed" || !errors.Is(err, boom) {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, start b, exit a, start of b cancelled"; got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
}

// A service without Run is a wiring mistake, reported instead of panicking.
func TestServiceWithoutRun(t *testing.T) {
	ev := newEvents()
	a := newFake(ev, "a")
	err := runServices(context.Background(), obs.Discard(), []Service{a.service(), {Name: "half-wired"}}, time.Minute, never)
	if err == nil || !strings.Contains(err.Error(), "start half-wired: the service has no Run function") {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, stop a"; got != want {
		t.Fatalf("events: %s", got)
	}
}
