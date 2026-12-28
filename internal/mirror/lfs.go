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
	var in strings.Builder
	for _, oid := range tips {
		in.WriteString(oid + "\n")
	}
	for _, oid := range known {
		in.WriteString("^" + oid + "\n")
	}
	list := []string{
		"rev-list", "--objects", "--no-object-names", "--filter=object:type=blob",
		"--filter=blob:limit=" + strconv.FormatInt(limit, 10), "--filter-provided-objects", "--stdin",
	}
	err := r.catObjects(ctx, in.String(), list, []string{"cat-file", "--batch", "--buffer"},
		func(out io.Reader) error { return readBlobs(out, limit, fn) })
	if err != nil {
		return fmt.Errorf("mirror: read small files of repository %d: %w", r.id, err)
	}
	return nil
}

// catObjects gives in to the git command list, which names objects, has the
// git command cat print them, and calls read with what that prints. Without a
// list, in names the objects itself. It ends the commands when read fails.
func (r *Repo) catObjects(parent context.Context, in string, list, cat []string, read func(io.Reader) error) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// Closing a pipe with the error of one end stops the other.
	names, namesIn := io.Pipe()
	objects, objectsIn := io.Pipe()
	listed, printed := make(chan error, 1), make(chan error, 1)
	var stdin io.Reader = names
	if list == nil {
		stdin = strings.NewReader(in)
		listed <- nil
	} else {
		go func() {
			_, err := r.store.git.Run(ctx, gitx.Cmd{
				Dir: r.dir, Args: list, Stdin: strings.NewReader(in), Stdout: namesIn, Timeout: blobScanTimeout,
			})
			_ = namesIn.CloseWithError(err)
			listed <- err
		}()
	}
	go func() {
		_, err := r.store.git.Run(ctx, gitx.Cmd{
			Dir: r.dir, Args: cat, Stdin: stdin, Stdout: objectsIn, Timeout: blobScanTimeout,
		})
		_ = names.CloseWithError(errScanStopped)
		_ = objectsIn.CloseWithError(err)
		printed <- err
	}()
	err := read(objects)
	if err != nil {
		cancel()
	}
	_ = objects.CloseWithError(errScanStopped)
	errPrint, errList := <-printed, <-listed
	if parent.Err() != nil {
		return parent.Err()
	}
	// Whichever failed first, the others only saw their pipe end: report all.
	return errors.Join(errList, errPrint, err)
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
