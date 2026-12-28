package web

import "github.com/justin13888/ghmirror/internal/state"

// lfsReasons says in words why LFS objects are not stored.
var lfsReasons = map[state.LFSProblem]string{
	state.LFSPending:  "waiting to be fetched",
	state.LFSTooLarge: "larger than the limit on one object",
	state.LFSBudget:   "waiting for space below the limit on all objects",
	state.LFSDisk:     "waiting for free space on the volume",
	state.LFSError:    "not delivered by GitHub; asked for again",
}

type lfsReason struct {
	Text  string
	Count int
}

// lfsView is what the summary and the status page say about LFS objects.
type lfsView struct {
	Objects   int
	Size      string
	Missing   []lfsReason
	LastError string
}

// lfsView is nil when there is nothing to say: nothing uses LFS, or it is
// off. The state DB then still has what was stored before, but nothing is
// served or fetched any more.
func (h *Handler) lfsView(sum state.LFSSummary) *lfsView {
	if !h.lfs || !sum.Any() {
		return nil
	}
	v := &lfsView{Objects: sum.Objects, Size: humanSize(sum.Bytes), LastError: truncate(sum.LastError, maxErrorShown)}
	for _, p := range state.LFSProblems() {
		if n := sum.Missing[p]; n > 0 {
			v.Missing = append(v.Missing, lfsReason{Text: lfsReasons[p], Count: n})
		}
	}
	return v
}
