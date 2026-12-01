package cache

import "time"

// defaultMaxReviewEntries bounds a review cache's memo, and each shelf of
// ServiceAccountReviewCache's. Keys include the namespace a caller asks about,
// or a hash of the token, so a caller cycling through made-up ones would
// otherwise grow it without limit.
const defaultMaxReviewEntries = 10000

// ReviewCacheOption configures AccessReviewCache and ServiceAccountReviewCache.
type ReviewCacheOption func(*reviewCacheOptions)

type reviewCacheOptions struct {
	now        func() time.Time
	maxEntries int
}

// WithReviewClock injects a time source for deterministic tests.
func WithReviewClock(now func() time.Time) ReviewCacheOption {
	return func(o *reviewCacheOptions) { o.now = now }
}

// WithMaxReviewEntries bounds AccessReviewCache's memo, and each shelf of
// ServiceAccountReviewCache's: accepted tokens, refused tokens, and access
// answers.
func WithMaxReviewEntries(n int) ReviewCacheOption {
	return func(o *reviewCacheOptions) {
		if n > 0 {
			o.maxEntries = n
		}
	}
}

func newReviewCacheOptions(opts []ReviewCacheOption) reviewCacheOptions {
	o := reviewCacheOptions{now: time.Now, maxEntries: defaultMaxReviewEntries}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}
