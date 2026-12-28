package mirror

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// blobScanTimeout bounds one search of a repository's history; the first one
// of a large repository reads every small file it ever had.
const blobScanTimeout = 2 * time.Hour

// Tips are where a repository's kept history starts from.
type Tips struct {
	// OIDs are the objects the live and the archive refs point to, sorted,
	// each once.
	OIDs []string
	// OldestArchive is the timestamp of the oldest archive ref; zero when
	// there is none. It goes up only when archived history expires.
	OldestArchive int64
}

// Tips reads the live and archive refs. It holds the repository mutex: an
// apply moves a tip from one ref to another, and a listing taken in between
// could miss it.
func (r *Repo) Tips(ctx context.Context) (Tips, error) {
	unlock, err := r.lock(ctx)
	if err != nil {
		return Tips{}, err
	}
	defer unlock()
	st, err := r.readState(ctx)
	if err != nil {
		return Tips{}, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	var t Tips
	for _, oid := range st.live {
		t.OIDs = append(t.OIDs, oid)
	}
	for _, a := range st.archives {
		t.OIDs = append(t.OIDs, a.OID)
		if t.OldestArchive == 0 || a.TS < t.OldestArchive {
			t.OldestArchive = a.TS
		}
	}
	slices.Sort(t.OIDs)
	t.OIDs = slices.Compact(t.OIDs)
	return t, nil
}

// Reaches reports whether everything reachable from old is reachable from tips
// too. False can be a false alarm, for a tag object that is gone while what it
// pointed to is not. An object that is not there any more is an error.
func (r *Repo) Reaches(ctx context.Context, tips, old []string) (bool, error) {
	if len(old) == 0 {
		return true, nil
	}
	var in strings.Builder
	for _, oid := range old {
		in.WriteString(oid + "\n")
	}
	for _, oid := range tips {
		in.WriteString("^" + oid + "\n")
	}
	// One commit is enough to know. The filter leaves out trees and blobs,
	// but not one that a ref pointed to itself.
	out, err := r.gitInput(ctx, []byte(in.String()),
		"rev-list", "--objects", "--no-object-names", "--filter=tree:0", "--max-count=1", "--stdin")
	if err != nil {
		return false, fmt.Errorf("mirror: compare history of repository %d: %w", r.id, err)
	}
	return len(out) == 0, nil
}

// SmallBlobs calls fn with the content of every blob smaller than limit
// bytes that is reachable from tips and not from known. It may also pass some
// that are reachable from known. The content is only valid during the call.
func (r *Repo) SmallBlobs(ctx context.Context, tips, known []string, limit int64, fn func([]byte) error) error {
	if len(tips) == 0 {
		return nil
	}
	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var in strings.Builder
	for _, oid := range tips {
		in.WriteString(oid + "\n")
	}
	for _, oid := range known {
		in.WriteString("^" + oid + "\n")
	}
	// rev-list names the blobs, cat-file prints them. Closing a pipe with the
	// error of one end stops the other.
	names, namesIn := io.Pipe()
	blobs, blobsIn := io.Pipe()
	listed, printed := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := r.store.git.Run(ctx, gitx.Cmd{
			Dir: r.dir,
			Args: []string{
				"rev-list", "--objects", "--no-object-names", "--filter=object:type=blob",
				"--filter=blob:limit=" + strconv.FormatInt(limit, 10), "--filter-provided-objects", "--stdin",
			},
			Stdin: strings.NewReader(in.String()), Stdout: namesIn, Timeout: blobScanTimeout,
		})
		_ = namesIn.CloseWithError(err)
		listed <- err
	}()
	go func() {
		_, err := r.store.git.Run(ctx, gitx.Cmd{
			Dir: r.dir, Args: []string{"cat-file", "--batch", "--buffer"},
			Stdin: names, Stdout: blobsIn, Timeout: blobScanTimeout,
		})
		_ = names.CloseWithError(errScanStopped)
		_ = blobsIn.CloseWithError(err)
		printed <- err
	}()
	err := readBlobs(blobs, limit, fn)
	if err != nil {
		cancel()
	}
	_ = blobs.CloseWithError(errScanStopped)
	errPrint, errList := <-printed, <-listed
	// Whichever failed first, the others only saw their pipe end: report all.
	if err = errors.Join(errList, errPrint, err); parent.Err() != nil {
		err = parent.Err()
	}
	if err != nil {
		return fmt.Errorf("mirror: read small files of repository %d: %w", r.id, err)
	}
	return nil
}

var errScanStopped = errors.New("the search has ended")

// readBlobs parses the output of `git cat-file --batch`:
//
//	<oid> <type> <size>\n<content>\n
func readBlobs(in io.Reader, limit int64, fn func([]byte) error) error {
	br := bufio.NewReader(in)
	buf := make([]byte, limit+1)
	for {
		line, err := br.ReadString('\n')
		if errors.Is(err, io.EOF) && line == "" {
			return nil
		}
		if err != nil {
			return err
		}
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "blob" {
			return errors.New("unexpected cat-file header")
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || size < 0 || size > limit {
			return errors.New("unexpected cat-file size")
		}
		if _, err := io.ReadFull(br, buf[:size+1]); err != nil { // and the newline after it
			return err
		}
		if err := fn(buf[:size]); err != nil {
			return err
		}
	}
}
