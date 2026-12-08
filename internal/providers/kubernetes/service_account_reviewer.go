package kubernetes

import (
	"context"
	"strings"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/otterscale/otterscale/internal/core"
)

// serviceAccountReviewer implements core.ServiceAccountReviewer with a
// TokenReview and a SubjectAccessReview sent as the agent itself. Neither can
// be sent as the ServiceAccount: the agent may not impersonate one. The agent
// needs create on both, which system:auth-delegator grants.
type serviceAccountReviewer struct {
	kubernetes *Kubernetes
}

func NewServiceAccountReviewer(kubernetes *Kubernetes) core.ServiceAccountReviewer {
	return &serviceAccountReviewer{kubernetes: kubernetes}
}

var _ core.ServiceAccountReviewer = (*serviceAccountReviewer)(nil)

// ReviewToken asks for no audience, which leaves the API server's own: a
// token from a ServiceAccount token Secret then passes too, as Grafana's
// long-lived one must.
func (r *serviceAccountReviewer) ReviewToken(ctx context.Context, cluster string, token core.ServiceAccountToken) (core.ServiceAccount, bool, error) {
	clientset, err := r.clientset(ctx, cluster)
	if err != nil {
		return core.ServiceAccount{}, false, err
	}

	review := &authenticationv1.TokenReview{Spec: authenticationv1.TokenReviewSpec{Token: token.Raw()}}
	result, err := clientset.AuthenticationV1().TokenReviews().Create(ctx, review, metav1.CreateOptions{})
	if err != nil {
		return core.ServiceAccount{}, false, wrapK8sError(err)
	}

	user := result.Status.User
	if !result.Status.Authenticated || !strings.HasPrefix(user.Username, core.ServiceAccountUsernamePrefix) {
		return core.ServiceAccount{}, false, nil
	}
	sa := core.ServiceAccount{Username: user.Username, UID: user.UID, Groups: user.Groups}
	if len(user.Extra) > 0 {
		sa.Extra = make(map[string][]string, len(user.Extra))
		for k, v := range user.Extra {
			sa.Extra[k] = v
		}
	}
	return sa, true, nil
}

// Allowed reports the review's verdict, as accessReviewer does for a
// SelfSubjectAccessReview.
func (r *serviceAccountReviewer) Allowed(ctx context.Context, cluster string, sa core.ServiceAccount, attrs core.AccessAttributes) (bool, error) { //nolint:gocritic // hugeParam: signature fixed by core.ServiceAccountReviewer
	clientset, err := r.clientset(ctx, cluster)
	if err != nil {
		return false, err
	}

	spec := authorizationv1.SubjectAccessReviewSpec{
		ResourceAttributes: resourceAttributes(attrs),
		User:               sa.Username,
		UID:                sa.UID,
		Groups:             sa.Groups,
	}
	if len(sa.Extra) > 0 {
		spec.Extra = make(map[string]authorizationv1.ExtraValue, len(sa.Extra))
		for k, v := range sa.Extra {
			spec.Extra[k] = v
		}
	}
	result, err := clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{Spec: spec}, metav1.CreateOptions{})
	if err != nil {
		return false, wrapK8sError(err)
	}
	return result.Status.Allowed, nil
}

func (r *serviceAccountReviewer) clientset(ctx context.Context, cluster string) (*kubernetes.Clientset, error) {
	config, err := r.kubernetes.agentConfig(ctx, cluster)
	if err != nil {
		return nil, err
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, &core.DomainError{Code: core.ErrorCodeInternal, Message: "create clientset for a ServiceAccount review", Cause: err}
	}
	return clientset, nil
}
