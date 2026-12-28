package fakegithub

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SetQuota makes every response report a primary limit with so much left.
func (s *Server) SetQuota(left, limit int, reset time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.quota = http.Header{
		"X-Ratelimit-Remaining": {strconv.Itoa(left)}, "X-Ratelimit-Limit": {strconv.Itoa(limit)},
		"X-Ratelimit-Reset": {strconv.FormatInt(reset.Unix(), 10)},
	}
}

func (s *Server) reportQuota(h http.Header) {
	h.Set("X-RateLimit-Remaining", strconv.Itoa(RateLimitRemaining))
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.quota {
		h[k] = v
	}
}

// AssetSignature is part of the URLs assets are downloaded from: whoever has
// one can use it, so it may appear nowhere.
const AssetSignature = "ghsig_f00d"

// serveStorage is the host assets are downloaded from. It is not GitHub's
// API, and a request that brings a credential is refused.
func (s *Server) serveStorage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/signed/"), 10, 64)
	if r.Header.Get("Authorization") != "" || r.URL.Query().Get("signature") != AssetSignature {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, c := range s.contents {
		for _, rel := range c.releases {
			for _, a := range rel.Assets {
				if a.ID != id {
					continue
				}
				content := slices.Clone(a.Content)
				if a.Corrupt {
					content[0]++
				}
				_, _ = w.Write(content)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNotFound)
}
