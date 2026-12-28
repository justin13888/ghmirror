package lfs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// batchObjects and batchBytes bound what is asked for at once: download
	// URLs are only good for a while.
	batchObjects = 100
	batchBytes   = 4 << 30
	// transfers is how many objects of one repository download at once.
	transfers = 4
)

// fetch gets what the repository references and is not stored, as far as the
// caps and the volume allow. An object upstream does not deliver is recorded
// and does not stop the others; the error is one that did stop them.
func (m *Mirror) fetch(ctx context.Context, id int64, remote Remote) (changed bool, err error) {
	missing, err := m.state.MissingLFS(ctx, id)
	if err != nil || len(missing) == 0 {
		return false, err
	}
	now := m.clock.Now()
	var want []state.LFSRef
	var tooLarge []state.LFSObject
	for _, ref := range missing {
		have, err := m.adopt(ctx, ref.LFSObject)
		switch {
		case err != nil:
			return changed, err
		case have:
			changed = true
		case m.maxObject > 0 && ref.Size > m.maxObject:
			if ref.Problem != state.LFSTooLarge {
				tooLarge = append(tooLarge, ref.LFSObject)
			}
		case due(ref.NextAttemptAt, now):
			want = append(want, ref)
		}
	}
	if len(tooLarge) > 0 {
		changed = true
		if err := m.state.SetLFSProblem(ctx, id, state.LFSTooLarge, tooLarge); err != nil {
			return changed, err
		}
	}
	job := &job{m: m, id: id, remote: remote}
	for len(want) > 0 && ctx.Err() == nil {
		var batch []state.LFSRef
		batch, want, err = m.next(ctx, id, want, &changed)
		if err != nil {
			return changed, err
		}
		if len(batch) == 0 {
			break
		}
		changed = true
		if err := job.run(ctx, batch); err != nil {
			return changed, err
		}
	}
	if job.stored+job.failed > 0 {
		m.log.InfoContext(ctx, "lfs: objects fetched", "repo_id", id, "objects", job.stored, "bytes", job.bytes, "failed", job.failed)
	}
	return changed, ctx.Err()
}

// next takes the next batch off want and reserves the space it needs. What
// there is no room for is recorded as waiting and left out.
func (m *Mirror) next(ctx context.Context, id int64, want []state.LFSRef, changed *bool) (batch, rest []state.LFSRef, err error) {
	waiting := map[state.LFSProblem][]state.LFSObject{}
	var size int64
	i := 0
	for ; i < len(want) && len(batch) < batchObjects; i++ {
		ref := want[i]
		if len(batch) > 0 && size+ref.Size > batchBytes {
			break
		}
		if problem := m.reserve(ref.Size); problem != "" {
			if ref.Problem != problem {
				waiting[problem] = append(waiting[problem], ref.LFSObject)
			}
			continue
		}
		size += ref.Size
		batch = append(batch, ref)
	}
	for problem, objects := range waiting {
		*changed = true
		if err := m.state.SetLFSProblem(ctx, id, problem, objects); err != nil {
			m.unreserve(size)
			return nil, nil, err
		}
	}
	return batch, want[i:], nil
}

// reserve sets space aside for an object about to be fetched; the answer is
// why there is none, or "".
func (m *Mirror) reserve(size int64) state.LFSProblem {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maxTotal > 0 && m.used+m.reserved+size > m.maxTotal {
		return state.LFSBudget
	}
	// What is reserved may partly be on the volume already; counting it
	// twice errs on the side of leaving room.
	if !m.guard.Room(uint64(m.reserved) + uint64(size)) { //nolint:gosec // G115: neither is ever negative
		return state.LFSDisk
	}
	m.reserved += size
	return ""
}

func (m *Mirror) unreserve(size int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reserved -= size
}

// claim marks an object as being fetched; false when it already is, for
// another repository. That one's file is adopted at the next sync.
func (m *Mirror) claim(oid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fetching[oid] {
		return false
	}
	m.fetching[oid] = true
	return true
}

func (m *Mirror) release(oid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.fetching, oid)
}

// job fetches objects for one repository.
type job struct {
	m      *Mirror
	id     int64
	remote Remote
	creds  *gitx.Credentials

	mu             sync.Mutex
	stored, failed int
	bytes          int64
}

// run fetches one batch, whose space is reserved.
func (j *job) run(ctx context.Context, batch []state.LFSRef) error {
	answers, err := j.ask(ctx, batch)
	if err != nil {
		for _, ref := range batch {
			j.m.unreserve(ref.Size)
		}
		return err
	}
	slots := make(chan struct{}, transfers)
	errs := make([]error, len(batch))
	var wg sync.WaitGroup
	for i, ref := range batch {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			defer j.m.unreserve(ref.Size)
			errs[i] = j.object(ctx, ref, answers)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// ask sends the batch request, with new credentials once if the first ones
// are refused.
func (j *job) ask(ctx context.Context, batch []state.LFSRef) (map[string]BatchObject, error) {
	objects := make([]state.LFSObject, len(batch))
	for i, ref := range batch {
		objects[i] = ref.LFSObject
	}
	var err error
	if j.creds == nil {
		if j.creds, err = j.remote.Credentials(ctx, nil); err != nil {
			return nil, err
		}
	}
	answers, err := j.m.client.batch(ctx, j.remote.URL, j.creds, objects)
	var status *statusError
	if errors.As(err, &status) && status.code == http.StatusUnauthorized {
		if j.creds, err = j.remote.Credentials(ctx, j.creds); err != nil {
			return nil, err
		}
		answers, err = j.m.client.batch(ctx, j.remote.URL, j.creds, objects)
	}
	return answers, err
}

// object fetches one object and records how that went. The error is a failure
// to record it.
func (j *job) object(ctx context.Context, ref state.LFSRef, answers map[string]BatchObject) error {
	if ctx.Err() != nil {
		return nil //nolint:nilerr // the caller reports the cancellation
	}
	if !j.m.claim(ref.OID) {
		return nil
	}
	defer j.m.release(ref.OID)
	// Another repository may have finished fetching it since it was found to
	// be missing.
	if have, err := j.m.adopt(ctx, ref.LFSObject); err != nil || have {
		return err
	}
	err := j.m.transfer(ctx, j.remote.URL, ref.LFSObject, answers[ref.OID])
	outcome := "ok"
	switch {
	case err == nil:
	case ctx.Err() != nil:
		outcome = "canceled"
	default:
		outcome = "error"
	}
	j.m.metrics.LFSFetches.WithLabelValues(outcome).Inc()
	j.mu.Lock()
	defer j.mu.Unlock()
	switch outcome {
	case "ok":
		j.stored++
		j.bytes += ref.Size
		j.m.metrics.LFSFetchedBytes.Add(float64(ref.Size))
	case "error":
		j.failed++
		next := j.m.clock.Now().Add(j.m.backoff(ref.FailCount+1, err))
		j.m.log.DebugContext(ctx, "lfs: object not fetched", "repo_id", j.id, "oid", ref.OID, "error", err.Error())
		return j.m.state.RecordLFSFailure(ctx, j.id, ref.LFSObject, err.Error(), next)
	}
	return nil
}

// transfer downloads one object to where the batch answer says, verifies it
// and stores it.
func (m *Mirror) transfer(ctx context.Context, remote string, o state.LFSObject, answer BatchObject) error {
	if e := answer.Error; e != nil {
		return fmt.Errorf("upstream does not have object %.12s: %d %s", o.OID, e.Code, shorten(e.Message))
	}
	action, ok := answer.Actions["download"]
	if !ok {
		return fmt.Errorf("upstream does not say where object %.12s is", o.OID)
	}
	body, err := m.client.download(ctx, remote, action)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	staged, err := m.storage.Stage(ctx, o, body)
	if err != nil {
		return err
	}
	defer staged.Discard()
	m.stored.RLock()
	defer m.stored.RUnlock()
	if err := staged.Commit(); err != nil {
		return err
	}
	// It is on the volume: record it even if a shutdown has begun.
	return m.record(context.WithoutCancel(ctx), o)
}
