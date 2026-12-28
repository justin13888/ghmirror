package lfs

import (
	"context"
	"errors"
	"fmt"

	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
)

// Collected reports what Collect removed.
type Collected struct {
	Objects int
	Bytes   int64
}

// Collect removes the objects no repository references any more. Retention
// calls it after it has expired archived history and repositories. It first
// brings the references of every repository up to date, and removes nothing
// unless that worked for all of them: a missing reference must mean that
// there is none, not that nobody looked.
func (m *Mirror) Collect(ctx context.Context) (Collected, error) {
	var res Collected
	if err := m.refreshAll(ctx); err != nil {
		return res, fmt.Errorf("lfs: nothing removed: %w", err)
	}
	err := m.storage.Each(ctx, func(o state.LFSObject) error {
		if used, err := m.state.LFSReferenced(ctx, o.OID); err != nil || used {
			return err
		}
		removed, err := m.remove(ctx, o.OID)
		if removed {
			res.Objects++
			res.Bytes += o.Size
			m.metrics.LFSRemovedObjects.Inc()
			m.metrics.LFSRemovedBytes.Add(float64(o.Size))
		}
		return err
	})
	if err != nil {
		err = fmt.Errorf("lfs: remove objects: %w", err)
	}
	return res, errors.Join(err, m.report(ctx))
}

// remove deletes an object unless a reference to it has appeared.
func (m *Mirror) remove(ctx context.Context, oid string) (bool, error) {
	m.stored.Lock()
	defer m.stored.Unlock()
	if used, err := m.state.LFSReferenced(ctx, oid); err != nil || used {
		return false, err
	}
	// The record first: a file without one is found again, a record without
	// its file would be served as an error until the next start.
	if err := m.state.ForgetLFSObject(ctx, oid); err != nil {
		return false, err
	}
	if err := m.storage.Delete(ctx, oid); err != nil {
		return false, err
	}
	return true, nil
}

// Refresh brings the references of every mirrored repository up to date,
// synced any more or not, and forgets those of repositories that are gone.
func (m *Mirror) Refresh(ctx context.Context) error {
	return errors.Join(m.refreshAll(ctx), m.report(ctx))
}

func (m *Mirror) refreshAll(ctx context.Context) error {
	known, err := m.state.LFSRepoIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range known {
		if err := m.forgetRemoved(ctx, id); err != nil {
			return err
		}
	}
	ids, err := m.mirrors.IDs()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := m.refresh(ctx, id); err != nil && !errors.Is(err, mirror.ErrNotExist) {
			errs = append(errs, fmt.Errorf("repository %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// refresh brings the references of one repository up to date, and reports
// whether it had to search for them.
func (m *Mirror) refresh(ctx context.Context, id int64) (bool, error) {
	defer m.lockRepo(id)()
	row, err := m.state.LFSRepo(ctx, id)
	if err != nil {
		return false, err
	}
	return m.scan(ctx, id, row)
}

func (m *Mirror) forgetRemoved(ctx context.Context, id int64) error {
	defer m.lockRepo(id)()
	if _, err := m.mirrors.Open(id); !errors.Is(err, mirror.ErrNotExist) {
		return err
	}
	return m.state.ForgetLFSRepo(ctx, id)
}
