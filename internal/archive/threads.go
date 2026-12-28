package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/state"
)

// same reports whether two documents say the same: everything but when they
// were fetched, and upstream's time of the last change, which moves without
// one that is archived.
func same(a, b *Document) bool {
	content := func(d Document) []byte {
		d.FetchedAt = time.Time{}
		if d.Thread != nil {
			t := *d.Thread
			t.UpdatedAt = time.Time{}
			d.Thread = &t
		}
		raw, err := json.Marshal(d)
		if err != nil {
			return nil
		}
		return raw
	}
	x := content(*a)
	return x != nil && bytes.Equal(x, content(*b))
}

// threads reads the issues, or the pull requests. The listings come with the
// last change first, so they are read back to the last read; an edited
// comment does not move its issue, so those have listings of their own. A
// full read goes to the end of each, and what it does not find there, or with
// another number of comments, is asked for.
func (r *reader) threads(ctx context.Context) error {
	pulls := r.kind == state.ArchivePull
	seen := map[int64]bool{}
	err := r.gh.Threads(ctx, r.ref, pulls, func(page []github.ThreadRef) (bool, error) {
		for _, t := range page {
			if t.UpdatedAt.Before(r.since) {
				return false, nil
			}
			if t.Pull != pulls || seen[t.Number] {
				continue
			}
			seen[t.Number] = true
			item, err := r.known(ctx, t.Number)
			if err != nil {
				return false, err
			}
			if item.Version > 0 && item.DeletedAt.IsZero() && item.UpdatedAt.Equal(t.UpdatedAt) && item.FetchedAt.Sub(t.UpdatedAt) >= settled {
				continue
			}
			if err := r.fetch(ctx, t.Number); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	var api *github.APIError
	if errors.As(err, &api) && api.Status == http.StatusGone {
		return errOff // github.com lists the pull requests instead; see deleted
	}
	if pulls && api != nil && api.Status == http.StatusNotFound {
		return r.unlisted(ctx, err)
	}
	if err != nil {
		return err
	}
	comments, err := r.comments(ctx, false)
	if err != nil {
		return err
	}
	onDiffs := map[int64]int{}
	if pulls {
		if onDiffs, err = r.comments(ctx, true); err != nil {
			return err
		}
	}
	if !r.full {
		return nil
	}
	items, err := r.state.ArchiveItems(ctx, r.repoID, r.kind, "", 0, -1)
	if err != nil {
		return err
	}
	for _, i := range items {
		if !i.DeletedAt.IsZero() || (seen[i.Number] && i.Comments == comments[i.Number] && i.ReviewComments == onDiffs[i.Number]) {
			continue
		}
		if err := r.fetch(ctx, i.Number); err != nil {
			return err
		}
	}
	return nil
}

// unlisted tells why the listing of pull requests is not there: errOff when
// the repository has turned them off, else the listing's own error.
func (r *reader) unlisted(ctx context.Context, err error) error {
	now, asked := r.gh.Features(ctx, r.ref)
	switch {
	case asked != nil:
		return fmt.Errorf("%w; nor can the repository be asked for: %w", err, asked)
	case now.ID == r.repoID && !now.Pulls:
		return errOff
	}
	return err
}

// known returns what is stored of a thread; its version is zero when nothing
// is.
func (r *reader) known(ctx context.Context, number int64) (state.ArchiveItem, error) {
	item, err := r.state.ArchiveItem(ctx, r.repoID, r.kind, number)
	if errors.Is(err, state.ErrNotFound) {
		return state.ArchiveItem{}, nil
	}
	return item, err
}

// comments fetches the threads whose comments have changed, and returns how
// many comments each has, as far as the listing was read.
func (r *reader) comments(ctx context.Context, onDiffs bool) (map[int64]int, error) {
	counts, fetched := map[int64]int{}, map[int64]bool{}
	err := r.gh.CommentRefs(ctx, r.ref, onDiffs, func(page []github.CommentRef) (bool, error) {
		for _, c := range page {
			if c.UpdatedAt.Before(r.since) {
				return false, nil
			}
			if c.Pull != (r.kind == state.ArchivePull) {
				continue
			}
			counts[c.Thread]++
			if fetched[c.Thread] {
				continue
			}
			item, err := r.known(ctx, c.Thread)
			if err != nil {
				return false, err
			}
			if item.Version > 0 && !c.UpdatedAt.After(item.ActivityAt) && item.FetchedAt.Sub(c.UpdatedAt) >= settled {
				continue
			}
			fetched[c.Thread] = true
			if err := r.fetch(ctx, c.Thread); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return counts, err
}

// fetch stores a thread as it is now, or notes that it is gone. It returns an
// error only when the read cannot go on.
func (r *reader) fetch(ctx context.Context, number int64) error {
	what := fmt.Sprintf("%s %d", r.kind, number)
	t, err := r.gh.Thread(ctx, r.ref, r.kind == state.ArchivePull, number)
	if errors.Is(err, github.ErrGone) {
		return r.deleted(ctx, number)
	}
	if err != nil {
		return r.tolerate(ctx, what, err)
	}
	doc := threadOf(t, r.kind == state.ArchivePull)
	return r.tolerate(ctx, what, r.put(ctx, &Document{Thread: doc}))
}
