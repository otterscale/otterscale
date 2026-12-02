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
// Answers sit on shelves, each with its own ceiling, so answers of one kind
// cannot crowd out another's: shelfOf says which shelf an answer goes on, and
// limits[i] is shelf i's ceiling. At the ceiling, an insert first clears what
// has lapsed and, if the shelf is still full, answers without remembering
// rather than evict live entries. Expiry needs no background sweeper: a lookup
// ignores lapsed entries (the AgentValuesStore pattern).
type reviewMemo[V any] struct {
	now     func() time.Time
	limits  []int
	shelfOf func(V) int

	mu      sync.Mutex
	entries map[string]reviewMemoEntry[V]
	counts  []int // entries per shelf
	flights singleflight.Group
}

type reviewMemoEntry[V any] struct {
	value     V
	shelf     int
	expiresAt time.Time
}

// newReviewMemo keeps every answer on one shelf of maxEntries.
func newReviewMemo[V any](now func() time.Time, maxEntries int) *reviewMemo[V] {
	return newShelvedReviewMemo(now, []int{maxEntries}, func(V) int { return 0 })
}

func newShelvedReviewMemo[V any](now func() time.Time, limits []int, shelfOf func(V) int) *reviewMemo[V] {
	return &reviewMemo[V]{
		now:     now,
		limits:  limits,
		shelfOf: shelfOf,
		entries: make(map[string]reviewMemoEntry[V]),
		counts:  make([]int, len(limits)),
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

	shelf := m.shelfOf(v)
	if old, ok := m.entries[key]; ok {
		m.counts[old.shelf]--
		delete(m.entries, key)
	}
	if m.counts[shelf] >= m.limits[shelf] {
		now := m.now()
		for k, e := range m.entries {
			if !now.Before(e.expiresAt) {
				m.counts[e.shelf]--
				delete(m.entries, k)
			}
		}
	}
	if m.counts[shelf] >= m.limits[shelf] {
		return
	}
	m.entries[key] = reviewMemoEntry[V]{value: v, shelf: shelf, expiresAt: expiresAt}
	m.counts[shelf]++
}

// len is for tests.
func (m *reviewMemo[V]) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}
