package cache

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// reviewTimeout bounds a review, which runs under context.WithoutCancel so
// one caller giving up does not fail everyone waiting on the same flight.
const reviewTimeout = 10 * time.Second

// reviewMemo remembers the answers a cluster gave, until each one's expiry,
// and collapses concurrent identical questions into one review. Failures are
// not remembered: no answer is not a "no" to keep.
//
// Expiry needs no background sweeper: a lookup ignores lapsed entries and an
// insert at the ceiling clears them first (the AgentValuesStore pattern).
type reviewMemo[V any] struct {
	now        func() time.Time
	maxEntries int

	mu      sync.Mutex
	entries map[string]reviewMemoEntry[V]
	flights singleflight.Group
}

type reviewMemoEntry[V any] struct {
	value     V
	expiresAt time.Time
}

func newReviewMemo[V any](now func() time.Time, maxEntries int) *reviewMemo[V] {
	return &reviewMemo[V]{
		now:        now,
		maxEntries: maxEntries,
		entries:    make(map[string]reviewMemoEntry[V]),
	}
}

// answer returns the remembered answer to key, or asks review once for every
// caller waiting on key. review gets a context of its own, bounded by
// reviewTimeout, and returns the answer with the time it lapses.
func (m *reviewMemo[V]) answer(ctx context.Context, key string, review func(context.Context) (V, time.Time, error)) (V, error) {
	if v, ok := m.lookup(key); ok {
		return v, nil
	}

	v, err, _ := m.flights.Do(key, func() (any, error) {
		// A flight that landed between the lookup above and this one being
		// started has already stored the answer; asking again would be a
		// second review of the same question inside its lifetime.
		if v, ok := m.lookup(key); ok {
			return v, nil
		}

		reviewCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewTimeout)
		defer cancel()

		v, expiresAt, err := review(reviewCtx)
		if err != nil {
			return v, err
		}
		m.store(key, v, expiresAt)
		return v, nil
	})
	answer, _ := v.(V)
	return answer, err
}

// lookup reports a stored answer that has not lapsed.
func (m *reviewMemo[V]) lookup(key string) (V, bool) {
	m.mu.Lock()
	entry, hit := m.entries[key]
	m.mu.Unlock()
	return entry.value, hit && m.now().Before(entry.expiresAt)
}

func (m *reviewMemo[V]) store(key string, v V, expiresAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.entries) >= m.maxEntries {
		now := m.now()
		for k, e := range m.entries {
			if !now.Before(e.expiresAt) {
				delete(m.entries, k)
			}
		}
	}
	// Still full: answer without remembering rather than evict live entries.
	if len(m.entries) >= m.maxEntries {
		return
	}
	m.entries[key] = reviewMemoEntry[V]{value: v, expiresAt: expiresAt}
}

// len is for tests.
func (m *reviewMemo[V]) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}
