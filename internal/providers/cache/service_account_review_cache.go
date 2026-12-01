package cache

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/otterscale/otterscale/internal/core"
)

// MaxConcurrentTokenReviews bounds the TokenReviews in flight to one cluster.
// The hub is open to the internet, and every token it has not seen costs that
// cluster's agent and API server a review; past this, a token the cache
// cannot answer is refused at once rather than queued. Answers the cache
// holds are unaffected.
const MaxConcurrentTokenReviews = 32

// Shelves of the TokenReview memo. Accepted and refused tokens are bounded
// apart, so a flood of made-up tokens cannot push out the real ones.
const (
	tokenAccepted = iota
	tokenRefused
)

// ServiceAccountReviewCache remembers a cluster's TokenReview and
// SubjectAccessReview answers for a TTL, yes and no alike, and collapses
// concurrent identical questions into one review, as AccessReviewCache does.
// It is a cache of its own because AccessReviewCache keys on the UserInfo in
// the context, the identity its SelfSubjectAccessReview impersonates, which a
// ServiceAccount never is.
//
// A token's answer lasts no longer than the token. Its key holds the cluster
// as well as a hash of the token: a token one cluster accepted says nothing
// about another, where a namesake ServiceAccount may hold other grants.
type ServiceAccountReviewCache struct {
	reviewer core.ServiceAccountReviewer
	ttl      time.Duration
	now      func() time.Time

	tokens *reviewMemo[tokenVerdict]
	access *reviewMemo[bool]

	mu       sync.Mutex
	inFlight map[string]int // TokenReviews running, per cluster
}

type tokenVerdict struct {
	sa core.ServiceAccount
	ok bool
}

var _ core.ServiceAccountReviewer = (*ServiceAccountReviewCache)(nil)

func NewServiceAccountReviewCache(reviewer core.ServiceAccountReviewer, ttl time.Duration, opts ...ReviewCacheOption) *ServiceAccountReviewCache {
	o := newReviewCacheOptions(opts)
	return &ServiceAccountReviewCache{
		reviewer: reviewer,
		ttl:      ttl,
		now:      o.now,
		tokens: newShelvedReviewMemo(o.now, []int{o.maxEntries, o.maxEntries}, func(v tokenVerdict) int {
			if v.ok {
				return tokenAccepted
			}
			return tokenRefused
		}),
		access:   newReviewMemo[bool](o.now, o.maxEntries),
		inFlight: make(map[string]int),
	}
}

func (c *ServiceAccountReviewCache) ReviewToken(ctx context.Context, cluster string, token core.ServiceAccountToken) (core.ServiceAccount, bool, error) {
	key := fmt.Sprintf("%q %x", cluster, sha256.Sum256([]byte(token.Raw())))
	v, err := c.tokens.answer(ctx, key, func(reviewCtx context.Context) (tokenVerdict, time.Time, error) {
		if !c.acquire(cluster) {
			return tokenVerdict{}, time.Time{}, &core.DomainError{
				Code:    core.ErrorCodeResourceExhausted,
				Message: fmt.Sprintf("%d TokenReviews already running on this cluster", MaxConcurrentTokenReviews),
			}
		}
		defer c.release(cluster)

		sa, ok, err := c.reviewer.ReviewToken(reviewCtx, cluster, token)
		if err != nil {
			slog.Warn("token review failed", "cluster", cluster, "error", err)
			return tokenVerdict{}, time.Time{}, err
		}
		expiresAt := c.now().Add(c.ttl)
		if exp := token.Expiry(); !exp.IsZero() && exp.Before(expiresAt) {
			expiresAt = exp
		}
		return tokenVerdict{sa: sa, ok: ok}, expiresAt, nil
	})
	return v.sa, v.ok, err
}

func (c *ServiceAccountReviewCache) Allowed(ctx context.Context, cluster string, sa core.ServiceAccount, attrs core.AccessAttributes) (bool, error) { //nolint:gocritic // hugeParam: signature fixed by core.ServiceAccountReviewer
	return c.access.answer(ctx, accessReviewKey(cluster, sa.Username, sa.Groups, attrs), func(reviewCtx context.Context) (bool, time.Time, error) {
		allowed, err := c.reviewer.Allowed(reviewCtx, cluster, sa, attrs)
		if err != nil {
			slog.Warn("ServiceAccount access review failed", "cluster", cluster, "resource", attrs.Resource, "namespace", attrs.Namespace, "error", err)
			return false, time.Time{}, err
		}
		return allowed, c.now().Add(c.ttl), nil
	})
}

// acquire takes one of the cluster's TokenReview slots without waiting.
func (c *ServiceAccountReviewCache) acquire(cluster string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inFlight[cluster] >= MaxConcurrentTokenReviews {
		return false
	}
	c.inFlight[cluster]++
	return true
}

func (c *ServiceAccountReviewCache) release(cluster string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inFlight[cluster]--
	if c.inFlight[cluster] == 0 {
		delete(c.inFlight, cluster)
	}
}
