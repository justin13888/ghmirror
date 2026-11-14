//go:build unix

package cli

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/obs"
)

// events records what fake services did, in order.
type events struct {
	mu   sync.Mutex
	list []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, s)
}

func (e *events) String() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.list, ", ")
}

// fakeService is a well-behaved service: it records its start, runs until
// cancelled (or until fail delivers an error), and records its stop.
type fakeService struct {
	name     string
	ev       *events
	startErr error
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
		Start: func(context.Context) error {
			f.ev.add("start " + f.name)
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

func runFakes(ctx context.Context, grace time.Duration, fakes ...*fakeService) error {
	services := make([]Service, len(fakes))
	for i, f := range fakes {
		services[i] = f.service()
	}
	return runServices(ctx, obs.Discard(), services, grace)
}

func TestServicesStartInOrderAndStopInReverse(t *testing.T) {
	ev := &events{}
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	// A service that reports the cancellation itself is clean too.
	c.stopErr = context.Canceled
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runFakes(ctx, waitTimeout, a, b, c) }()
	<-a.running
	<-b.running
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
			ev := &events{}
			a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
			done := make(chan error, 1)
			go func() { done <- runFakes(context.Background(), waitTimeout, a, b, c) }()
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
	ev := &events{}
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	b.startErr = errors.New("address already in use")
	err := runFakes(context.Background(), waitTimeout, a, b, c)
	if err == nil || err.Error() != "start b: address already in use" || !errors.Is(err, b.startErr) {
		t.Fatalf("runServices = %v", err)
	}
	// b's Run is never called, c is never started, a is stopped.
	if got, want := ev.String(), "start a, start b, stop a"; got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
}

func TestServiceErrorDuringShutdownIsReported(t *testing.T) {
	ev := &events{}
	a, b := newFake(ev, "a"), newFake(ev, "b")
	a.stopErr = errors.New("flush failed")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runFakes(ctx, waitTimeout, a, b) }()
	<-b.running
	cancel()
	if err := <-done; err == nil || err.Error() != "a: flush failed" {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, start b, stop b, stop a"; got != want {
		t.Fatalf("events: %s", got)
	}
}

// A service that does not stop cannot hold the process: after the grace
// period the rest are cancelled without waiting and the result is an error.
func TestShutdownDeadline(t *testing.T) {
	ev := &events{}
	a, b, c := newFake(ev, "a"), newFake(ev, "b"), newFake(ev, "c")
	b.hang = make(chan struct{})
	defer close(b.hang)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runFakes(ctx, 20*time.Millisecond, a, b, c) }()
	<-c.running
	cancel()
	var err error
	select {
	case err = <-done:
	case <-time.After(waitTimeout):
		t.Fatal("runServices waited for a service that ignores its cancellation")
	}
	if err == nil || !strings.Contains(err.Error(), "b did not stop within 20ms") {
		t.Fatalf("runServices = %v", err)
	}
	if got := ev.String(); !strings.HasPrefix(got, "start a, start b, start c, stop c") {
		t.Fatalf("events: %s", got)
	}
}

// A signal that arrives during startup stops the startup: what has started
// is stopped, what has not is never started.
func TestShutdownRequestedWhileStarting(t *testing.T) {
	ev := &events{}
	a, b := newFake(ev, "a"), newFake(ev, "b")
	ctx, cancel := context.WithCancel(context.Background())
	first := a.service()
	start := first.Start
	first.Start = func(ctx context.Context) error {
		cancel()
		return start(ctx)
	}
	if err := runServices(ctx, obs.Discard(), []Service{first, b.service()}, waitTimeout); err != nil {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, stop a"; got != want {
		t.Fatalf("events:\n got %s\nwant %s", got, want)
	}
	// Nothing to run at all is a clean, immediate stop once asked.
	if err := runServices(ctx, obs.Discard(), nil, waitTimeout); err != nil {
		t.Fatalf("runServices without services = %v", err)
	}
}

// A service without Run is a wiring mistake, reported instead of panicking.
func TestServiceWithoutRun(t *testing.T) {
	ev := &events{}
	a := newFake(ev, "a")
	err := runServices(context.Background(), obs.Discard(), []Service{a.service(), {Name: "half-wired"}}, waitTimeout)
	if err == nil || !strings.Contains(err.Error(), "start half-wired: the service has no Run function") {
		t.Fatalf("runServices = %v", err)
	}
	if got, want := ev.String(), "start a, stop a"; got != want {
		t.Fatalf("events: %s", got)
	}
}
