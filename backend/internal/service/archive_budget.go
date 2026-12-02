package service

import (
	"sync"

	"light-oss/backend/internal/config"
)

type archiveBudget struct {
	limits    config.ArchiveLimits
	mu        sync.Mutex
	preparing int
	reserved  int
}

func newArchiveBudget(limits config.ArchiveLimits) *archiveBudget {
	if err := limits.Validate(); err != nil {
		panic(err)
	}
	return &archiveBudget{limits: limits}
}

// Bound concurrent manifest queries separately: a request does not know its
// weight until the bounded SELECT finishes. Admission never waits for a peer.
func (b *archiveBudget) beginPreparation() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reserved >= b.limits.MaxOpenFiles || b.preparing >= b.limits.MaxOpenFiles/b.limits.MaxEntries {
		return false
	}
	b.preparing++
	return true
}

func (b *archiveBudget) endPreparation() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.preparing--
}

func (b *archiveBudget) reserve(entries int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if entries > b.limits.MaxOpenFiles-b.reserved {
		return false
	}
	b.reserved += entries
	return true
}

func (b *archiveBudget) release(entries int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved -= entries
}
