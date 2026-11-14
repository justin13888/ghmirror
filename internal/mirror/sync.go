package mirror

import (
	"bytes"
	"context"
	"fmt"
	"maps"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// Step names a point between two sync steps where a crash can happen.
type Step string

// Crash points, in the order a sync passes them.
const (
	// StepListed: upstream was listed and differs; nothing fetched yet.
	StepListed Step = "listed"
	// StepFetched: upstream's refs are staged; live refs untouched.
	StepFetched Step = "fetched"
	// StepArchived: batch (a) done; discarded tips have archive refs.
	StepArchived Step = "archived"
	// StepDeleted: batch (b) done; deleted live refs are gone.
	StepDeleted Step = "deleted"
	// StepUpdated: batch (c) done; live refs equal staged, HEAD not moved.
	StepUpdated Step = "updated"
	// StepHead: HEAD follows upstream; the log is not appended yet.
	StepHead Step = "head"
	// StepLogged: the snapshot log was appended.
	StepLogged Step = "logged"
)

// SyncResult reports what one sync did.
type SyncResult struct {
	// Changed is true when a live ref or HEAD changed.
	Changed bool
	// Changes are the applied ref changes, sorted by ref name.
	Changes []Change
	// ArchiveRefs are the archive refs created for discarded tips.
	ArchiveRefs []string
	// Snapshot is the snapshot log commit appended by this sync, or "".
	Snapshot string
	// Repoll is true when upstream moved between the listing and the
	// fetch: the caller should sync again at once, without backoff.
	Repoll bool
}

// at runs the test hook for a crash point; a no-op in production.
func (r *Repo) at(step Step) error {
	if r.hook == nil {
		return nil
	}
	return r.hook(step)
}

// Sync makes the live refs equal to upstream's, following docs/spec.md
// section 3 steps 2 to 8. Every tip it overwrites or deletes is archived
// before the live ref changes, so a kill at any point loses nothing.
func (r *Repo) Sync(ctx context.Context, remoteURL string, creds *gitx.Credentials) (SyncResult, error) {
	if err := checkRemoteURL(remoteURL); err != nil {
		return SyncResult{}, err
	}
	var res SyncResult
	err := r.mutate(ctx, func() error {
		var err error
		if res, err = r.sync(ctx, remoteURL, scopedTo(creds, remoteURL)); err != nil {
			return fmt.Errorf("mirror: sync repository %d: %w", r.id, err)
		}
		return nil
	})
	if err != nil {
		return SyncResult{}, err
	}
	return res, nil
}

func (r *Repo) sync(ctx context.Context, remoteURL string, creds *gitx.Credentials) (SyncResult, error) {
	// Before anything else, make the log say what the live refs are. An
	// earlier sync may have applied its changes and then failed to log
	// them; if this sync moved the refs again first, that state would
	// never be recorded and its discarded tips never named. The check is
	// against a cached log tip, so it normally starts no git.
	st, err := r.readState(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	caughtUp, err := r.reconcile(ctx, st, nil)
	if err != nil {
		return SyncResult{}, err
	}
	if caughtUp != "" {
		st.logTip = caughtUp
	}

	// Step 2: list upstream.
	remote, err := r.lsRemote(ctx, remoteURL, creds)
	if err != nil {
		return SyncResult{}, err
	}
	// Step 3: compare with our own refs, never with the state DB.
	if maps.Equal(remote.refs, st.live) && (remote.head == "" || remote.head == st.head) {
		return SyncResult{Snapshot: caughtUp}, nil
	}
	if err := r.at(StepListed); err != nil {
		return SyncResult{}, err
	}

	// Step 4: stage.
	if err := r.fetch(ctx, remoteURL, creds); err != nil {
		return SyncResult{}, err
	}
	if err := r.at(StepFetched); err != nil {
		return SyncResult{}, err
	}
	if st, err = r.readState(ctx); err != nil {
		return SyncResult{}, err
	}

	// Step 5: plan from what is staged, not from the listing.
	changes, err := r.diff(ctx, st.live, st.staged, nil)
	if err != nil {
		return SyncResult{}, err
	}
	head := st.head
	if remote.head != "" {
		head = remote.head
	}
	res := SyncResult{
		Changed: len(changes) > 0 || head != st.head,
		// Step 8: staged differs from the listing, so upstream moved.
		Repoll: !maps.Equal(st.staged, remote.refs),
	}

	// Step 6: apply.
	if res.ArchiveRefs, err = r.apply(ctx, st, changes, head); err != nil {
		return SyncResult{}, err
	}
	res.Changes = changes
	for _, c := range changes {
		r.store.metrics.RefChanges.WithLabelValues(string(c.Kind)).Inc()
	}

	// Step 7: log.
	if st, err = r.readState(ctx); err != nil {
		return SyncResult{}, err
	}
	if res.Snapshot, err = r.reconcile(ctx, st, changes); err != nil {
		return SyncResult{}, err
	}
	if res.Snapshot == "" {
		res.Snapshot = caughtUp
	}
	if err := r.at(StepLogged); err != nil {
		return SyncResult{}, err
	}
	return res, nil
}

// apply runs the update-ref batches. Each is one transaction with
// old-value checks, and the whole sequence can be repeated after a crash at
// any point: the plan is recomputed from the refs as they then are. It
// fills in Change.Archive and returns the archive refs it created.
func (r *Repo) apply(ctx context.Context, st *refState, changes []Change, head string) ([]string, error) {
	// (a) Archive every tip about to be discarded, under a timestamp no
	// archive ref of this repository has used.
	stale, err := r.unloggedArchives(ctx, st, changes)
	if err != nil {
		return nil, err
	}
	ts := max(r.store.clock.Now().Unix(), st.maxArchiveTS()+1)
	var batch refBatch
	var created []string
	for i := range changes {
		c := &changes[i]
		if !c.needsArchive() {
			continue
		}
		c.Archive = archiveRefName(ts, c.Ref)
		batch.create(c.Archive, c.Old)
		created = append(created, c.Archive)
	}
	// An archive ref for the same name and tip that no snapshot mentions
	// is left over from an interrupted apply. Replace it in the same
	// transaction: a re-run does not duplicate, and the tip is never
	// without a ref.
	for _, a := range stale {
		batch.delete(a.Ref, a.OID)
	}
	if err := r.updateRefs(ctx, &batch); err != nil {
		return nil, fmt.Errorf("archive batch: %w", err)
	}
	r.store.metrics.ArchiveRefsCreated.Add(float64(len(created)))
	if err := r.at(StepArchived); err != nil {
		return nil, err
	}

	// (b) Delete. Separate from (c) because git rejects replacing `a` with
	// `a/b` (or the reverse) inside one transaction.
	batch = refBatch{}
	for _, c := range changes {
		if c.Kind == KindDelete {
			batch.delete(c.Ref, c.Old)
		}
	}
	if err := r.updateRefs(ctx, &batch); err != nil {
		return nil, fmt.Errorf("delete batch: %w", err)
	}
	if err := r.at(StepDeleted); err != nil {
		return nil, err
	}

	// (c) Create and update.
	batch = refBatch{}
	for _, c := range changes {
		switch c.Kind {
		case KindCreate:
			batch.create(c.Ref, c.New)
		case KindUpdate, KindForce:
			batch.update(c.Ref, c.New, c.Old)
		case KindDelete:
		}
	}
	if err := r.updateRefs(ctx, &batch); err != nil {
		return nil, fmt.Errorf("update batch: %w", err)
	}
	if err := r.at(StepUpdated); err != nil {
		return nil, err
	}

	// (d) Point HEAD at upstream's default branch. Its own transaction:
	// git rejects one that updates both HEAD and the branch HEAD points at.
	batch = refBatch{}
	if head != st.head {
		batch.symref("HEAD", head, st.head)
	}
	if err := r.updateRefs(ctx, &batch); err != nil {
		return nil, fmt.Errorf("HEAD update: %w", err)
	}
	if err := r.at(StepHead); err != nil {
		return nil, err
	}
	return created, nil
}

// refBatch builds NUL-delimited input for `git update-ref --stdin -z`. The
// -z form needs no quoting, whatever bytes a ref name contains.
type refBatch struct {
	buf bytes.Buffer
	n   int
}

func (b *refBatch) cmd(verb string, fields ...string) {
	b.buf.WriteString(verb)
	b.buf.WriteByte(' ')
	for _, f := range fields {
		b.buf.WriteString(f)
		b.buf.WriteByte(0)
	}
	b.n++
}

// create fails if the ref exists.
func (b *refBatch) create(ref, oid string) { b.cmd("create", ref, oid) }

// update fails unless the ref currently points at old.
func (b *refBatch) update(ref, oid, old string) { b.cmd("update", ref, oid, old) }

// delete fails unless the ref currently points at old.
func (b *refBatch) delete(ref, old string) { b.cmd("delete", ref, old) }

// symref repoints a symbolic ref, failing unless it currently points at old
// (when old is known).
func (b *refBatch) symref(ref, target, old string) {
	if old == "" {
		b.cmd("symref-update", ref, target)
		return
	}
	b.cmd("symref-update", ref, target, "ref", old)
}

// updateRefs applies a batch as one transaction; an empty batch is skipped.
// --no-deref makes symref-update act on HEAD itself; without it git follows
// HEAD to the branch and rejects the command.
func (r *Repo) updateRefs(ctx context.Context, b *refBatch) error {
	if b.n == 0 {
		return nil
	}
	_, err := r.gitInput(ctx, b.buf.Bytes(), "update-ref", "--no-deref", "--stdin", "-z")
	return err
}
