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

// AccessReviewCache remembers SelfSubjectAccessReview answers, allowed and
// denied alike, for a TTL, and collapses concurrent identical questions into
// one. Failures are not remembered: no answer is not a "no" to keep. They are
// logged here, once per review, so an outage costs a line per review rather
// than one per query that waited on it.
type AccessReviewCache struct {
	reviewer core.AccessReviewer
	ttl      time.Duration
	now      func() time.Time

	memo *reviewMemo[bool]
}

var _ core.AccessReviewer = (*AccessReviewCache)(nil)

func NewAccessReviewCache(reviewer core.AccessReviewer, ttl time.Duration, opts ...ReviewCacheOption) *AccessReviewCache {
	o := newReviewCacheOptions(opts)
	return &AccessReviewCache{
		reviewer: reviewer,
		ttl:      ttl,
		now:      o.now,
		memo:     newReviewMemo[bool](o.now, o.maxEntries),
	}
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
