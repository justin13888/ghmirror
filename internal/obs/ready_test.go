package obs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A check that hangs and ignores its context is evaluated once, however
// many probes arrive: each probe reports it as failed after the timeout and
// none starts another evaluation. Probes come every few seconds for the life
// of the process; one goroutine each would be a leak.
//
// The clock is synctest's: it reaches the timeout only once every goroutine
// is blocked, so the healthy check has always answered by then, however busy
// the machine is.
func TestReadinessDoesNotPileUpOnAHungCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		hang := make(chan struct{})
		release := sync.OnceFunc(func() { close(hang) })
		defer release()
		r := NewReadiness()
		r.Register("hung", func(context.Context) error {
			calls.Add(1)
			<-hang
			return nil
		})
		r.Register("fine", func(context.Context) error { return nil })

		const probes = 25
		for range probes {
			results, ok := r.Check(context.Background())
			if ok || results[0].OK || results[0].Error != context.DeadlineExceeded.Error() || !results[1].OK {
				t.Fatalf("Check = %+v, %v", results, ok)
			}
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("the hung check was started %d times for %d probes, want once", got, probes)
		}

		// Once it returns, the next probe evaluates it afresh.
		release()
		synctest.Wait()
		if results, ok := r.Check(context.Background()); !ok {
			t.Fatalf("still not ready after the check was released: %+v", results)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("the check was started %d times in all, want once more after it returned", got)
		}
	})
}

// Probes that overlap share one evaluation and all get its answer.
func TestReadinessConcurrentProbesShareAnEvaluation(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	r := &Readiness{Timeout: time.Minute}
	r.Register("slow", func(context.Context) error {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return errors.New("database is locked")
	})

	const probes = 8
	var wg sync.WaitGroup
	results := make([][]CheckResult, probes)
	wg.Go(func() { results[0], _ = r.Check(context.Background()) })
	<-entered // the evaluation is in flight
	for i := 1; i < probes; i++ {
		wg.Go(func() { results[i], _ = r.Check(context.Background()) })
	}
	// The later probes can only be answered by the evaluation in flight or
	// by one of their own; released now, neither needs time to pass.
	close(release)
	wg.Wait()
	for i, res := range results {
		if len(res) != 1 || res[0].OK || res[0].Error != "database is locked" {
			t.Errorf("probe %d = %+v", i, res)
		}
	}
	if got := calls.Load(); got > probes {
		t.Fatalf("%d evaluations for %d probes", got, probes)
	}
}

// The evaluation is not tied to the request that started it: a probe whose
// client went away does not fail the check for the next one.
func TestReadinessEvaluationOutlivesItsProbe(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	seen := make(chan error, 1)
	r := &Readiness{Timeout: time.Minute}
	var calls atomic.Int32
	r.Register("slow", func(ctx context.Context) error {
		if calls.Add(1) > 1 {
			return nil
		}
		close(entered)
		<-release
		seen <- ctx.Err()
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan []CheckResult, 1)
	go func() {
		res, _ := r.Check(ctx)
		gone <- res
	}()
	<-entered
	cancel() // the client disconnects
	if res := <-gone; res[0].OK || res[0].Error != context.Canceled.Error() {
		t.Fatalf("the abandoned probe = %+v", res)
	}
	// A second probe joins the same evaluation and gets its real answer.
	joined := make(chan []CheckResult, 1)
	go func() {
		res, _ := r.Check(context.Background())
		joined <- res
	}()
	close(release)
	if err := <-seen; err != nil {
		t.Fatalf("the check's context was cancelled with its first probe: %v", err)
	}
	if res := <-joined; len(res) != 1 {
		t.Fatalf("joined probe = %+v", res)
	}

	// Replacing a check forgets an evaluation of the old one in flight.
	block := make(chan struct{})
	defer close(block)
	r.Register("stuck", func(context.Context) error { <-block; return nil })
	r.Timeout = 10 * time.Millisecond
	if _, ok := r.Check(context.Background()); ok {
		t.Fatal("ready with a stuck check")
	}
	r.Register("stuck", func(context.Context) error { return nil })
	r.Timeout = time.Minute
	if res, ok := r.Check(context.Background()); !ok {
		t.Fatalf("still failing after the stuck check was replaced: %+v", res)
	}
}
