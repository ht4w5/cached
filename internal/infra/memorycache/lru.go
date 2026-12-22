package memorycache

import (
	"container/list"

	"github.com/ht4w5/cached/internal/domain"
)

// lru is the temporary retention policy of the cache-core slice: it
// admits every candidate and evicts least-recently-used entries first.
// Ticket 04 replaces it at the domain.Policy seam with W-TinyLFU
// (sketch admission, window, and segmented LRU) — accounting and
// sharding are unaffected by the swap.
type lru struct {
	order *list.List // front = most recently used
	elems map[*domain.Entry]*list.Element
}

// compile-time interface checks.
var (
	_ domain.AdmissionPolicy = (*lru)(nil)
	_ domain.Evictor         = (*lru)(nil)
	_ domain.Policy          = (*lru)(nil)
)

func newLRU() *lru {
	return &lru{
		order: list.New(),
		elems: make(map[*domain.Entry]*list.Element),
	}
}

// Admit always reports true: the real admission test arrives with the
// retention slice.
func (p *lru) Admit(string, int64) bool { return true }

func (p *lru) Insert(e *domain.Entry, _ int64) {
	p.elems[e] = p.order.PushBack(e)
}

func (p *lru) Touch(e *domain.Entry) {
	if el, ok := p.elems[e]; ok {
		p.order.MoveToFront(el)
	}
}

func (p *lru) Remove(e *domain.Entry) {
	if el, ok := p.elems[e]; ok {
		p.order.Remove(el)
		delete(p.elems, e)
	}
}

// Victim returns the least recently used entry, or nil when empty.
func (p *lru) Victim() *domain.Entry {
	el := p.order.Back()
	if el == nil {
		return nil
	}
	return el.Value.(*domain.Entry)
}
