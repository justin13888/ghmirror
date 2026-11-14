package mirror

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// Bundle streams a git bundle of the ref map at time t to w, with refs
// named as they were at t.
//
// `git bundle create` can only name refs that exist in the repository, so
// using it would mean writing the historical refs into the mirror first.
// Instead the bundle is assembled here: the v2 bundle format is a text
// header ("# v2 git bundle", one "<oid> <refname>" line per ref, a blank
// line) followed by a packfile, and `git pack-objects --revs --stdout`
// produces that packfile from object IDs alone. Nothing is written to the
// repository, and no lock is taken.
//
// Nothing is written to w when the snapshot cannot be bundled
// (ErrBeforeFirstSnapshot, ErrSnapshotExpired, ErrEmptySnapshot). An error
// after that means w holds a truncated bundle.
func (r *Repo) Bundle(ctx context.Context, w io.Writer, t time.Time) error {
	refs, snap, err := r.RefsAt(ctx, t)
	if err != nil {
		return err
	}
	if snap.Expired {
		return ErrSnapshotExpired
	}
	if len(refs.Refs) == 0 {
		return ErrEmptySnapshot
	}

	var header, revs bytes.Buffer
	header.WriteString("# v2 git bundle\n")
	// HEAD first, as `git bundle create` does; `git clone` uses it to pick
	// the branch to check out.
	if oid, ok := refs.Refs[refs.Head]; ok {
		fmt.Fprintf(&header, "%s HEAD\n", oid)
	}
	seen := map[string]bool{}
	for _, name := range refs.Names() {
		oid := refs.Refs[name]
		fmt.Fprintf(&header, "%s %s\n", oid, name)
		if !seen[oid] {
			seen[oid] = true
			revs.WriteString(oid)
			revs.WriteByte('\n')
		}
	}
	header.WriteByte('\n')
	if _, err := w.Write(header.Bytes()); err != nil {
		return fmt.Errorf("mirror: write bundle header: %w", err)
	}
	_, err = r.store.git.Run(ctx, gitx.Cmd{
		Dir:     r.dir,
		Args:    []string{"pack-objects", "--quiet", "--revs", "--stdout", "--delta-base-offset"},
		Stdin:   &revs,
		Stdout:  w,
		Timeout: repackTimeout,
	})
	if err != nil {
		return fmt.Errorf("mirror: bundle repository %d: %w", r.id, err)
	}
	return nil
}
