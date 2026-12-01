package cache

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/otterscale/otterscale/internal/core"
)

// AccessReviewTTL is how long one answer about one caller stands. A dashboard
// page sends dozens of metric queries; this turns them into one review per
// (user, attribute) per half minute, and bounds how long a revoked
// RoleBinding keeps working through the hub.
const AccessReviewTTL = 30 * time.Second

// defaultMaxAccessReviewEntries bounds the cache. Keys include the namespace a
// caller asks about, so a caller cycling through made-up namespaces would
// otherwise grow it without limit.
const defaultMaxAccessReviewEntries = 10000

// AccessReviewCache remembers SelfSubjectAccessReview answers, allowed and
// denied alike, for a TTL, and collapses concurrent identical questions into
// one. Failures are not remembered: no answer is not a "no" to keep. They are
// logged here, once per review, so an outage costs a line per review rather
// than one per query that waited on it.
type AccessReviewCache struct {
	reviewer   core.AccessReviewer
	ttl        time.Duration
	now        func() time.Time
	maxEntries int

	memo *reviewMemo[bool]
}

var _ core.AccessReviewer = (*AccessReviewCache)(nil)

type AccessReviewOption func(*AccessReviewCache)

// WithAccessReviewClock injects a time source for deterministic tests.
func WithAccessReviewClock(now func() time.Time) AccessReviewOption {
	return func(c *AccessReviewCache) { c.now = now }
}

func WithMaxAccessReviewEntries(n int) AccessReviewOption {
	return func(c *AccessReviewCache) {
		if n > 0 {
			c.maxEntries = n
		}
	}
}

func NewAccessReviewCache(reviewer core.AccessReviewer, ttl time.Duration, opts ...AccessReviewOption) *AccessReviewCache {
	c := &AccessReviewCache{
		reviewer:   reviewer,
		ttl:        ttl,
		now:        time.Now,
		maxEntries: defaultMaxAccessReviewEntries,
	}
	for _, o := range opts {
		o(c)
	}
	c.memo = newReviewMemo[bool](c.now, c.maxEntries)
	return c
}

func (c *AccessReviewCache) Allowed(ctx context.Context, cluster string, attrs core.AccessAttributes) (bool, error) { //nolint:gocritic // hugeParam: signature fixed by core.AccessReviewer
	user, ok := core.UserInfoFromContext(ctx)
	if !ok || user.Subject == "" {
		// Nothing to key on. The reviewer refuses such a context itself.
		return c.reviewer.Allowed(ctx, cluster, attrs)
	}

	return c.memo.answer(ctx, accessReviewKey(cluster, user.Subject, user.Groups, attrs), func(reviewCtx context.Context) (bool, time.Time, error) {
		allowed, err := c.reviewer.Allowed(reviewCtx, cluster, attrs)
		if err != nil {
			slog.Warn("access review failed", "cluster", cluster, "resource", attrs.Resource, "namespace", attrs.Namespace, "error", err)
			return false, time.Time{}, err
		}
		return allowed, c.now().Add(c.ttl), nil
	})
}

// len is for tests.
func (c *AccessReviewCache) len() int {
	return c.memo.len()
}

// accessReviewKey quotes every part, so no subject, group or namespace can be
// crafted to collide with another key. Groups are sorted: the same set in
// another order is the same identity.
func accessReviewKey(cluster, subject string, groups []string, attrs core.AccessAttributes) string { //nolint:gocritic // hugeParam: attrs is a small value type, copied once per call
	groups = slices.Clone(groups)
	slices.Sort(groups)
	return fmt.Sprintf("%q %q %q %q", cluster, subject, groups, attrs)
}
