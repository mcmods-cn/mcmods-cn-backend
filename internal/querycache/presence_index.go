package querycache

import (
	"container/heap"
	"time"
)

type presenceKey struct {
	id    int64
	token string
}
type presenceNode struct {
	key   presenceKey
	at    time.Time
	index int
}
type presenceHeap []*presenceNode

func (h presenceHeap) Len() int           { return len(h) }
func (h presenceHeap) Less(i, j int) bool { return h[i].at.Before(h[j].at) }
func (h presenceHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *presenceHeap) Push(x any)        { n := x.(*presenceNode); n.index = len(*h); *h = append(*h, n) }
func (h *presenceHeap) Pop() any {
	old := *h
	i := len(old) - 1
	n := old[i]
	old[i] = nil
	*h = old[:i]
	return n
}

// A heartbeat updates a single heap node. Expired populations are reclaimed
// in small batches on writes, or drained for an exact local count.
type presenceIndex struct {
	nodes map[presenceKey]*presenceNode
	times presenceHeap
}

func (p *presenceIndex) remove(k presenceKey) {
	if n := p.nodes[k]; n != nil {
		heap.Remove(&p.times, n.index)
		delete(p.nodes, k)
	}
}

func (p *presenceIndex) prune(before time.Time, limit int, drop func(presenceKey)) {
	for len(p.times) > 0 && limit > 0 && p.times[0].at.Before(before) {
		k := p.times[0].key
		p.remove(k)
		drop(k)
		limit--
	}
}

func (p *presenceIndex) touch(k presenceKey, at, before time.Time, drop func(presenceKey)) {
	p.prune(before, 16, drop)
	if n := p.nodes[k]; n != nil {
		n.at = at
		heap.Fix(&p.times, n.index)
		return
	}
	if len(p.times) >= maxLocalPresenceEntries {
		key := p.times[0].key
		p.remove(key)
		drop(key)
	}
	if p.nodes == nil {
		p.nodes = make(map[presenceKey]*presenceNode)
	}
	n := &presenceNode{key: k, at: at}
	p.nodes[k] = n
	heap.Push(&p.times, n)
}

func (c *Cache) dropSession(k presenceKey) {
	delete(c.userPresence[k.id], k.token)
	if len(c.userPresence[k.id]) == 0 {
		delete(c.userPresence, k.id)
	}
}

func (c *Cache) dropVisitor(k presenceKey) { delete(c.presence, k.token) }
