package fakeupstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

const (
	lfsBatchSuffix = "/info/lfs/objects/batch"
	// lfsStore is where downloads are, below no repository, as GitHub's are on
	// another host. It wants the signature the batch answer hands out and,
	// like an object store, no other authentication.
	lfsStore     = "/lfs-store/"
	lfsSignature = "fakesignature0123456789"
)

// lfsServer is the LFS half of a Server.
type lfsServer struct {
	mu        sync.Mutex
	objects   map[string][]byte // by repository name and OID
	served    map[string][]byte // content that replaces an object's own
	batches   int
	downloads map[string]int
	failBatch int
	onObject  func(oid string)
	leaked    []string
}

func (l *lfsServer) init() {
	if l.objects == nil {
		l.objects, l.served, l.downloads = map[string][]byte{}, map[string][]byte{}, map[string]int{}
	}
}

// Pointer returns the OID of an LFS object and the pointer file naming it.
func Pointer(content []byte) (oid string, pointer []byte) {
	sum := sha256.Sum256(content)
	oid = hex.EncodeToString(sum[:])
	return oid, fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(content))
}

// PutLFS gives the repository an LFS object, without a commit that points to
// it, and returns its OID.
func (r *Repo) PutLFS(content []byte) string {
	oid, _ := Pointer(content)
	l := &r.s.lfs
	l.mu.Lock()
	defer l.mu.Unlock()
	l.init()
	l.objects[r.name+" "+oid] = content
	return oid
}

// CommitLFS adds a commit with a pointer file to the branch and the object
// it names to the repository, and returns the object's OID.
func (r *Repo) CommitLFS(branch, msg string, content []byte) string {
	r.s.tb.Helper()
	_, pointer := Pointer(content)
	r.CommitContent(branch, msg, pointer)
	return r.PutLFS(content)
}

// DropLFS makes the repository lose an object.
func (r *Repo) DropLFS(oid string) {
	l := &r.s.lfs
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.objects, r.name+" "+oid)
}

// CorruptLFS makes downloads of an object send other content; nil ends it.
func (s *Server) CorruptLFS(oid string, content []byte) {
	s.lfs.mu.Lock()
	defer s.lfs.mu.Unlock()
	s.lfs.init()
	if content == nil {
		delete(s.lfs.served, oid)
		return
	}
	s.lfs.served[oid] = content
}

// FailLFS makes the batch API answer with the status; 0 ends it.
func (s *Server) FailLFS(status int) {
	s.lfs.mu.Lock()
	defer s.lfs.mu.Unlock()
	s.lfs.failBatch = status
}

// OnLFSObject installs fn, called before each download is answered. It may
// block, to act as a slow download.
func (s *Server) OnLFSObject(fn func(oid string)) {
	s.lfs.mu.Lock()
	defer s.lfs.mu.Unlock()
	s.lfs.onObject = fn
}

// LFSBatches is the number of batch requests answered.
func (s *Server) LFSBatches() int {
	s.lfs.mu.Lock()
	defer s.lfs.mu.Unlock()
	return s.lfs.batches
}

// LFSDownloads is how often an object was downloaded.
func (s *Server) LFSDownloads(oid string) int {
	s.lfs.mu.Lock()
	defer s.lfs.mu.Unlock()
	return s.lfs.downloads[oid]
}

// LFSLeaked returns the Authorization headers that downloads carried. There
// must be none: the download URL is not the remote the credentials are for.
func (s *Server) LFSLeaked() []string {
	s.lfs.mu.Lock()
	defer s.lfs.mu.Unlock()
	return append([]string(nil), s.lfs.leaked...)
}

// serveBatch answers the batch API of the repository in the path. The caller
// has authenticated the request.
func (l *lfsServer) serveBatch(w http.ResponseWriter, r *http.Request, body []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.init()
	l.batches++
	w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
	if l.failBatch != 0 {
		w.WriteHeader(l.failBatch)
		_, _ = w.Write([]byte(`{"message":"the fake was told to fail"}`))
		return
	}
	type object struct {
		OID     string         `json:"oid"`
		Size    int64          `json:"size"`
		Actions map[string]any `json:"actions,omitempty"`
		Error   map[string]any `json:"error,omitempty"`
	}
	var in struct {
		Operation string   `json:"operation"`
		Objects   []object `json:"objects"`
	}
	if err := json.Unmarshal(body, &in); err != nil || in.Operation != "download" {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"not a download batch request"}`))
		return
	}
	repo := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, ".git"+lfsBatchSuffix), "/")
	out := make([]object, 0, len(in.Objects))
	for _, o := range in.Objects {
		content, ok := l.objects[repo+" "+o.OID]
		if !ok {
			o.Error = map[string]any{"code": http.StatusNotFound, "message": "Object does not exist on the server"}
		} else {
			o.Size = int64(len(content))
			o.Actions = map[string]any{"download": map[string]any{
				"href":   "http://" + r.Host + lfsStore + repo + "/" + o.OID,
				"header": map[string]string{"X-Fake-Signature": lfsSignature},
			}}
		}
		out = append(out, o)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "objects": out})
}

// serveObject sends an object to whoever has the signature.
func (l *lfsServer) serveObject(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimPrefix(r.URL.Path, lfsStore)
	oid := repo[strings.LastIndex(repo, "/")+1:]
	repo = strings.TrimSuffix(repo, "/"+oid)
	l.mu.Lock()
	l.init()
	if auth := r.Header.Get("Authorization"); auth != "" {
		l.leaked = append(l.leaked, auth)
	}
	content, ok := l.objects[repo+" "+oid]
	if other, corrupt := l.served[oid]; corrupt {
		content = other
	}
	hook := l.onObject
	if ok {
		l.downloads[oid]++
	}
	l.mu.Unlock()
	switch {
	case r.Header.Get("X-Fake-Signature") != lfsSignature:
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	case !ok:
		http.NotFound(w, r)
		return
	}
	if hook != nil {
		hook(oid)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(content)
}
