package core

import (
	"context"
	"slices"
)

// UserInfo holds the authenticated user's identity and group memberships.
type UserInfo struct {
	Subject string
	Groups  []string
}

// OIDCGroupPrefix is what the OIDC middleware puts in front of every group
// and client role a token carries, so that none of them can name a
// Kubernetes-native group such as "system:masters". Anything that names such a
// group outside the middleware has to build it from this, or the two would
// drift apart and the binding would match nobody.
const OIDCGroupPrefix = "oidc:"

// adminGroup is what the dashboard client's "admin" client role becomes once
// the OIDC middleware prefixes it. Holding that role is required to perform
// privileged operations such as issuing a join token (which authorizes
// claiming a cluster, and thereby cluster-admin on it).
const adminGroup = OIDCGroupPrefix + "admin"

// IsAdmin reports whether the given group list contains the admin group.
func IsAdmin(groups []string) bool {
	return slices.Contains(groups, adminGroup)
}

// userInfoKey is unexported, so it cannot collide with other packages' keys.
type userInfoKey struct{}

// WithUserInfo is how the auth middleware publishes the caller's identity, so
// infrastructure adapters can read it without knowing the transport's context
// conventions.
func WithUserInfo(ctx context.Context, u UserInfo) context.Context {
	return context.WithValue(ctx, userInfoKey{}, u)
}

// UserInfoFromContext reports false when the context carries no UserInfo.
func UserInfoFromContext(ctx context.Context) (UserInfo, bool) {
	u, ok := ctx.Value(userInfoKey{}).(UserInfo)
	return u, ok
}
