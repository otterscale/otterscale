package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// ServiceAccountUsernamePrefix starts every Kubernetes ServiceAccount's
// username, "system:serviceaccount:<namespace>:<name>", and the sub claim of
// its tokens.
const ServiceAccountUsernamePrefix = "system:serviceaccount:"

// ServiceAccountToken is a bearer token whose payload, read without checking
// its signature, claims a ServiceAccount and has not expired. Only a
// cluster's TokenReview says whose it really is; reading it first spares the
// cluster the tokens that cannot be a ServiceAccount's.
type ServiceAccountToken struct {
	raw    string
	expiry time.Time
}

// ParseServiceAccountToken reports whether raw is a JWT whose sub starts with
// "system:serviceaccount:" and whose exp, if it has one, is after now. Tokens
// from a ServiceAccount token Secret carry no exp.
func ParseServiceAccountToken(raw string, now time.Time) (ServiceAccountToken, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return ServiceAccountToken{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ServiceAccountToken{}, false
	}
	var claims struct {
		Subject string   `json:"sub"`
		Expiry  *float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || !strings.HasPrefix(claims.Subject, ServiceAccountUsernamePrefix) {
		return ServiceAccountToken{}, false
	}

	token := ServiceAccountToken{raw: raw}
	if claims.Expiry != nil {
		token.expiry = time.Unix(int64(*claims.Expiry), 0)
		if !now.Before(token.expiry) {
			return ServiceAccountToken{}, false
		}
	}
	return token, true
}

// Raw is the token as the caller sent it.
func (t ServiceAccountToken) Raw() string { return t.raw }

// Expiry is the token's exp, or the zero time when it has none.
func (t ServiceAccountToken) Expiry() time.Time { return t.expiry }

// ServiceAccount is who a cluster's TokenReview says a token belongs to.
//
// It is deliberately not a UserInfo: whatever reads UserInfo impersonates it
// on the cluster, and the agent may impersonate users and groups only, not
// ServiceAccounts — nor should it be given that. A ServiceAccount reaches
// ServiceAccountReviewer and nothing else.
type ServiceAccount struct {
	Username string
	UID      string
	Groups   []string
	Extra    map[string][]string
}

// ServiceAccountReviewer asks a cluster the two questions a ServiceAccount
// token needs, as that cluster's agent rather than as any caller. Those two
// are all it asks: the agent's own identity may impersonate anyone, so it
// outranks every user, and is no general-purpose client.
//
// Errors are no answer: callers must treat them as neither allowed nor
// denied.
type ServiceAccountReviewer interface {
	// ReviewToken sends a TokenReview with no audience, so the API server's
	// own audience applies. ok is false when the cluster does not accept the
	// token, or accepts it as someone who is not a ServiceAccount.
	ReviewToken(ctx context.Context, cluster string, token ServiceAccountToken) (sa ServiceAccount, ok bool, err error)
	// Allowed sends a SubjectAccessReview about sa.
	Allowed(ctx context.Context, cluster string, sa ServiceAccount, attrs AccessAttributes) (bool, error)
}
