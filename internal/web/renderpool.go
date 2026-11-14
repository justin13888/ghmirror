package web

import (
	"container/list"
	"context"
	"html/template"
	"sync"
	"time"
)

const (
	// maxConcurrentRenders is how many markdown or highlighting jobs run
	// at once. Neither library can be interrupted, so this is the bound on
	// the CPU that hostile repository content can burn, whatever the
	// number of requests: a job that overruns its budget keeps its slot
	// until it really ends.
	maxConcurrentRenders = 2
	// renderBudget is how long a page waits for a render before it shows
	// the content as plain text instead.
	renderBudget = 2 * time.Second
	// renderCacheEntries and renderCacheBytes bound the cache of rendered
	// READMEs.
	renderCacheEntries = 256
	renderCacheBytes   = 16 << 20
)

// Kinds of render, the label values of ghmirror_render_fallbacks_total.
const (
	renderMarkdownKind  = "markdown"
	renderHighlightKind = "highlight"
)

// renderPool runs the two renderers that execute third-party parsers over
// repository content, bounded in concurrency and in how long a request
// waits for them.
type renderPool struct {
	slots  chan struct{}
	budget time.Duration
	// fallback is told each time content is shown plain instead.
	fallback func(kind string)

	mu    sync.Mutex
	cache map[string]*list.Element
	order *list.List // front: most recently used
	bytes int
}

type cacheEntry struct {
	key  string
	html template.HTML
}

func newRenderPool(fallback func(kind string)) *renderPool {
	return &renderPool{
		slots: make(chan struct{}, maxConcurrentRenders), budget: renderBudget, fallback: fallback,
		cache: map[string]*list.Element{}, order: list.New(),
	}
}

// run executes fn on a pool goroutine and returns its result, or false
// when there was no free slot, the budget ran out or the request ended.
// In the last two cases fn is still running: it finishes on its own and
// only then frees its slot.
func (p *renderPool) run(ctx context.Context, kind string, fn func() template.HTML) (template.HTML, bool) {
	select {
	case p.slots <- struct{}{}:
	default:
		p.fallback(kind)
		return "", false
	}
	done := make(chan template.HTML, 1)
	go func() {
		defer func() { <-p.slots }()
		done <- fn()
	}()
	timer := time.NewTimer(p.budget)
	defer timer.Stop()
	select {
	case out := <-done:
		return out, true
	case <-timer.C:
	case <-ctx.Done():
	}
	p.fallback(kind)
	return "", false
}

// cached returns the rendering stored under key.
func (p *renderPool) cached(key string) (template.HTML, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	el, ok := p.cache[key]
	if !ok {
		return "", false
	}
	p.order.MoveToFront(el)
	return el.Value.(*cacheEntry).html, true
}

// store keeps a rendering, evicting the least recently used ones to stay
// within the entry and byte bounds.
func (p *renderPool) store(key string, html template.HTML) {
	if len(html) > renderCacheBytes/8 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.cache[key]; ok {
		return
	}
	p.cache[key] = p.order.PushFront(&cacheEntry{key: key, html: html})
	p.bytes += len(html)
	for len(p.cache) > renderCacheEntries || p.bytes > renderCacheBytes {
		last := p.order.Back()
		entry := p.order.Remove(last).(*cacheEntry)
		delete(p.cache, entry.key)
		p.bytes -= len(entry.html)
	}
}
