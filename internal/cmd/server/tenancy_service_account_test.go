package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/authn"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/otterscale/otterscale/internal/core"
	"github.com/otterscale/otterscale/internal/handler"
	"github.com/otterscale/otterscale/internal/providers/cache"
	"github.com/otterscale/otterscale/internal/providers/kubernetes"
	transporthttp "github.com/otterscale/otterscale/internal/transport/http"
)

// These tests drive the hub the way a request meets it: the OIDC middleware,
// the mux and the metrics proxy together, with the real review caches and the
// real Kubernetes client, against a fake agent per cluster that plays its
// kube-apiserver and its Prometheus.

const (
	saTenant      = "system:serviceaccount:ws-a:metrics-reader"
	saTenantToken = "tenant" // nonce in the tenant's token
)

// saKeycloak stands in for http.NewOIDC's authenticate, with the same error
// texts; a lookup replaces checking the signature. "keycloak-alice" is a
// valid token, and every other bearer token fails as an expired or forged one
// does.
func saKeycloak(_ context.Context, r *http.Request) (any, error) {
	token, found := authn.BearerToken(r)
	if !found || token == "" {
		return nil, authn.Errorf("missing or invalid bearer token")
	}
	if token == "keycloak-alice" {
		return core.UserInfo{Subject: "alice", Groups: []string{"system:authenticated", "oidc:ws-a"}}, nil
	}
	return nil, authn.Errorf("invalid token: oidc: token is expired (Token Expiry: 2026-11-30 10:00:00 +0000 UTC)")
}

// saJWT is a token shaped like a ServiceAccount's: kube-apiserver signs these
// with the claims below, sub being the ServiceAccount's username. The
// signature is never checked by the hub, only by the cluster's TokenReview.
// nonce tells tokens of one subject apart.
func saJWT(t *testing.T, sub, nonce string, exp time.Time) string {
	t.Helper()
	claims := map[string]any{"iss": "https://kubernetes.default.svc", "sub": sub, "jti": nonce}
	if !exp.IsZero() {
		claims["exp"] = exp.Unix()
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + enc.EncodeToString(payload) + "." + enc.EncodeToString([]byte("signature"))
}

// saClock is the review caches' clock.
type saClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *saClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *saClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// saSpokeRequest is one request that reached a fake agent.
type saSpokeRequest struct {
	kind   string // "tokenreviews", "subjectaccessreviews", "selfsubjectaccessreviews" or "prometheus"
	header http.Header
	sar    authorizationv1.SubjectAccessReviewSpec // for subjectaccessreviews
	method string                                  // for prometheus
	path   string                                  // for prometheus
	query  url.Values                              // for prometheus: the URL's and the body's parameters
}

// saSpoke plays one cluster's agent: kube-apiserver behind it, as the agent
// relays it, and Prometheus under /__otterscale/proxy/.
//
// kube-apiserver answers a TokenReview and a SubjectAccessReview with 201 and
// the review, its verdict in status: a token it does not accept is
// authenticated false with an error, not an HTTP error
// (k8s.io/kubernetes pkg/registry/authentication/tokenreview/storage.go,
// pkg/registry/authorization/subjectaccessreview/rest.go). A caller without
// create on them gets 403 Forbidden. The agent answers 502 when it cannot
// reach kube-apiserver (internal/cmd/agent/handler.go, errorResponder).
//
// Prometheus serves /federate on GET alone, in its text exposition format
// when asked for no other (web/web.go registers it with router.Get, whose
// httprouter answers any other method 405; web/federate.go), and its API on
// GET and POST in JSON.
type saSpoke struct {
	t *testing.T

	mu       sync.Mutex
	tokens   map[string]authenticationv1.UserInfo            // tokens kube-apiserver accepts, and as whom
	grants   map[string][]authorizationv1.ResourceAttributes // what RBAC allows each username
	failures map[string][]int                                // per kind, statuses to answer before the next real answer
	gate     chan struct{}                                   // when set, TokenReviews wait for it to close
	requests []saSpokeRequest
	url      string
}

func newSASpoke(t *testing.T) *saSpoke {
	t.Helper()
	s := &saSpoke{
		t:        t,
		tokens:   map[string]authenticationv1.UserInfo{},
		grants:   map[string][]authorizationv1.ResourceAttributes{},
		failures: map[string][]int{},
	}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

// accept makes kube-apiserver accept token as user, with the groups and
// extra a bound ServiceAccount token gets.
func (s *saSpoke) accept(token, user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[token] = authenticationv1.UserInfo{
		Username: user,
		UID:      "uid-" + user,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:ws-a", "system:authenticated"},
		Extra:    map[string]authenticationv1.ExtraValue{"authentication.kubernetes.io/pod-name": {"reader-0"}},
	}
}

func (s *saSpoke) grant(user string, attrs core.AccessAttributes) { //nolint:gocritic // hugeParam: test helper
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grants[user] = append(s.grants[user], authorizationv1.ResourceAttributes{
		Namespace: attrs.Namespace, Verb: attrs.Verb, Group: attrs.Group,
		Resource: attrs.Resource, Subresource: attrs.Subresource, Name: attrs.Name,
	})
}

// revoke takes every grant from user, as deleting its RoleBindings does.
func (s *saSpoke) revoke(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.grants, user)
}

func (s *saSpoke) failNext(kind string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[kind] = append(s.failures[kind], status)
}

func (s *saSpoke) all(kind string) []*saSpokeRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*saSpokeRequest
	for i := range s.requests {
		if s.requests[i].kind == kind {
			req := s.requests[i]
			out = append(out, &req)
		}
	}
	return out
}

func (s *saSpoke) count(kind string) int { return len(s.all(kind)) }

func (s *saSpoke) allowed(user string, attrs *authorizationv1.ResourceAttributes) bool {
	if attrs == nil {
		return false
	}
	grants := s.grants[user]
	for i := range grants {
		if grants[i] == *attrs {
			return true
		}
	}
	return false
}

func (s *saSpoke) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/apis/authentication.k8s.io/v1/tokenreviews",
		"/apis/authorization.k8s.io/v1/subjectaccessreviews",
		"/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
		s.serveReview(w, r)
	default:
		if !strings.HasPrefix(r.URL.Path, "/__otterscale/proxy/") {
			s.t.Errorf("unexpected request to the agent: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		params := r.URL.Query()
		form, _ := url.ParseQuery(string(body))
		for k, v := range form {
			params[k] = append(params[k], v...)
		}
		s.record(&saSpokeRequest{kind: "prometheus", header: r.Header.Clone(), method: r.Method, path: r.URL.Path, query: params})
		if r.URL.Path == "/__otterscale/proxy/federate" {
			if r.Method != http.MethodGet {
				http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", saFederateContentType)
			_, _ = w.Write([]byte(saFederateBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}
}

func (s *saSpoke) serveReview(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]

	// client-go sends core types as protobuf; the universal deserializer
	// reads that and JSON alike.
	body, _ := io.ReadAll(r.Body)
	obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
	if err != nil {
		s.t.Errorf("decode %s: %v", kind, err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	req := saSpokeRequest{kind: kind, header: r.Header.Clone()}
	if sar, ok := obj.(*authorizationv1.SubjectAccessReview); ok {
		req.sar = sar.Spec
	}
	s.record(&req)

	s.mu.Lock()
	gate := s.gate
	var failure int
	if queue := s.failures[kind]; len(queue) > 0 {
		failure, s.failures[kind] = queue[0], queue[1:]
	}
	s.mu.Unlock()
	if kind == "tokenreviews" && gate != nil {
		<-gate
	}
	if failure == http.StatusBadGateway {
		http.Error(w, "bad gateway", failure)
		return
	}
	if failure != 0 {
		status := metav1.Status{Status: metav1.StatusFailure, Code: int32(failure), Reason: metav1.StatusReasonForbidden, Message: "refused by the test"} // #nosec G115 -- an HTTP status
		if failure != http.StatusForbidden {
			status.Reason = metav1.StatusReasonInternalError
		}
		writeSASpokeJSON(w, failure, &status)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	switch review := obj.(type) {
	case *authenticationv1.TokenReview:
		if user, ok := s.tokens[review.Spec.Token]; ok {
			review.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: user, Audiences: []string{"https://kubernetes.default.svc"}}
		} else {
			review.Status = authenticationv1.TokenReviewStatus{Error: "[invalid bearer token, token lookup failed]"}
		}
		writeSASpokeJSON(w, http.StatusCreated, review)
	case *authorizationv1.SubjectAccessReview:
		review.Status.Allowed = s.allowed(review.Spec.User, review.Spec.ResourceAttributes)
		writeSASpokeJSON(w, http.StatusCreated, review)
	case *authorizationv1.SelfSubjectAccessReview:
		review.Status.Allowed = s.allowed(r.Header.Get("Impersonate-User"), review.Spec.ResourceAttributes)
		writeSASpokeJSON(w, http.StatusCreated, review)
	}
}

func (s *saSpoke) record(req *saSpokeRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, *req)
}

func writeSASpokeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// saTunnel resolves the clusters a test set up.
type saTunnel struct {
	spokes map[string]*saSpoke
}

func (t saTunnel) CACertPEM() []byte               { return nil }
func (t saTunnel) ListLinks() map[string]core.Link { return nil }
func (t saTunnel) RegisterLink(context.Context, string, string, string, []byte) (core.TunnelGrant, error) {
	return core.TunnelGrant{}, nil
}

func (t saTunnel) ResolveAddress(_ context.Context, cluster string) (string, error) {
	if s, ok := t.spokes[cluster]; ok {
		return s.url, nil
	}
	return "", &core.ErrClusterNotFound{Cluster: cluster}
}

// newSAHub builds the hub's HTTP handler as Server.Run does, over the
// clusters given.
func newSAHub(t *testing.T, spokes map[string]*saSpoke, opts ...cache.ServiceAccountReviewOption) (http.Handler, *saClock) {
	t.Helper()
	clock := &saClock{now: time.Now()}
	tunnel := saTunnel{spokes: spokes}
	k := kubernetes.New(tunnel)
	access := cache.NewAccessReviewCache(kubernetes.NewAccessReviewer(k), cache.AccessReviewTTL, cache.WithAccessReviewClock(clock.Now))
	serviceAccounts := cache.NewServiceAccountReviewCache(kubernetes.NewServiceAccountReviewer(k), cache.AccessReviewTTL,
		append([]cache.ServiceAccountReviewOption{cache.WithServiceAccountReviewClock(clock.Now)}, opts...)...)
	h := &Handler{proxy: handler.NewProxyHandler(tunnel, access, serviceAccounts)}

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv, err := transporthttp.NewServer(t.Context(),
		transporthttp.WithListener(ln),
		transporthttp.WithAuthMiddleware(authn.NewMiddleware(saKeycloak)),
		transporthttp.WithAllowedOrigins([]string{"https://dashboard.example"}),
		transporthttp.WithServiceAccountRoutes(h.ServiceAccountRoutes()...),
		transporthttp.WithMount(func(mux *http.ServeMux) error {
			h.mountProxy(mux)
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv.Handler(), clock
}

// newSATenant is the usual setup: cluster "prod", whose kube-apiserver
// accepts the tenant's token and lets the tenant get pods in ws-a.
func newSATenant(t *testing.T, opts ...cache.ServiceAccountReviewOption) (http.Handler, *saClock, *saSpoke, string) {
	t.Helper()
	spoke := newSASpoke(t)
	token := saJWT(t, saTenant, saTenantToken, time.Time{})
	spoke.accept(token, saTenant)
	spoke.grant(saTenant, core.NamespaceMetricsAccess("ws-a"))
	hub, clock := newSAHub(t, map[string]*saSpoke{"prod": spoke}, opts...)
	return hub, clock, spoke, token
}

func saGet(t *testing.T, hub http.Handler, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	hub.ServeHTTP(rec, req)
	return rec
}

func saPost(t *testing.T, hub http.Handler, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	hub.ServeHTTP(rec, req)
	return rec
}

const saQueryWSA = "/proxy/prod/prometheus-tenancy/api/v1/query?namespace=ws-a&query=up"

// What the fake Prometheus answers /federate with.
const (
	saFederateContentType = "text/plain; version=0.0.4; charset=utf-8"
	saFederateBody        = "# TYPE up untyped\nup{instance=\"reader-0\",job=\"reader\",namespace=\"ws-a\"} 1 1700000000000\n"
)

func TestTenancyServiceAccount_ReadsItsNamespace(t *testing.T) {
	hub, _, spoke, token := newSATenant(t)

	if rec := saGet(t, hub, saQueryWSA, token); rec.Code != http.StatusOK {
		t.Fatalf("GET: status = %d, body %s", rec.Code, rec.Body)
	}
	body := url.Values{"query": {"sum(rate(container_cpu_usage_seconds_total[5m]))"}}.Encode()
	if rec := saPost(t, hub, "/proxy/prod/prometheus-tenancy/api/v1/query?namespace=ws-a", token, body); rec.Code != http.StatusOK {
		t.Fatalf("POST: status = %d, body %s", rec.Code, rec.Body)
	}

	queries := spoke.all("prometheus")
	if len(queries) != 2 {
		t.Fatalf("Prometheus got %d queries, want 2", len(queries))
	}
	want := []string{`up{namespace="ws-a"}`, `sum(rate(container_cpu_usage_seconds_total{namespace="ws-a"}[5m]))`}
	for i, q := range queries {
		if got := q.query["query"]; len(got) != 1 || got[0] != want[i] {
			t.Errorf("query %d reached Prometheus as %q, want %q", i, got, want[i])
		}
		if q.query.Has("namespace") {
			t.Errorf("query %d: namespace parameter forwarded", i)
		}
		if a := q.header.Get("Authorization"); a != "" {
			t.Errorf("query %d reached Prometheus with Authorization %q: the application's token must not be forwarded", i, a)
		}
	}

	// The cluster was asked as the agent, about the ServiceAccount, only
	// about get pods in ws-a.
	sars := spoke.all("subjectaccessreviews")
	if len(sars) != 1 {
		t.Fatalf("%d SubjectAccessReviews, want 1", len(sars))
	}
	got := sars[0].sar
	if got.User != saTenant || got.UID != "uid-"+saTenant || len(got.Groups) != 3 || got.Extra["authentication.kubernetes.io/pod-name"][0] != "reader-0" {
		t.Errorf("SubjectAccessReview about %+v, want the TokenReview's user, UID, groups and extra", got)
	}
	if ra := got.ResourceAttributes; ra == nil || *ra != (authorizationv1.ResourceAttributes{Namespace: "ws-a", Verb: "get", Resource: "pods"}) {
		t.Errorf("SubjectAccessReview attributes = %+v, want get pods in ws-a", ra)
	}
	assertSAReviewsAsTheAgent(t, spoke)
}

// assertSAReviewsAsTheAgent: a ServiceAccount is never impersonated, and its
// reviews go as the agent itself.
func assertSAReviewsAsTheAgent(t *testing.T, spoke *saSpoke) {
	t.Helper()
	if n := spoke.count("selfsubjectaccessreviews"); n != 0 {
		t.Errorf("%d SelfSubjectAccessReviews: a ServiceAccount must never be impersonated", n)
	}
	for _, kind := range []string{"tokenreviews", "subjectaccessreviews"} {
		for _, r := range spoke.all(kind) {
			for name := range r.header {
				if strings.HasPrefix(name, "Impersonate-") {
					t.Errorf("%s sent with %s: it must go as the agent itself", kind, name)
				}
			}
		}
	}
}

func TestTenancyServiceAccount_Refusals(t *testing.T) {
	tests := []struct {
		name   string
		target string
		token  func(t *testing.T, spoke *saSpoke) string
		setup  func(spoke *saSpoke)
		want   int
	}{
		{
			name:   "token the cluster does not accept",
			target: saQueryWSA,
			token:  func(t *testing.T, _ *saSpoke) string { return saJWT(t, saTenant, "forged", time.Time{}) },
			want:   http.StatusUnauthorized,
		},
		{
			name:   "token the cluster accepts as someone who is not a ServiceAccount",
			target: saQueryWSA,
			token: func(t *testing.T, spoke *saSpoke) string {
				token := saJWT(t, saTenant, "user", time.Time{})
				spoke.accept(token, "oidc:bob")
				spoke.grant("oidc:bob", core.NamespaceMetricsAccess("ws-a"))
				return token
			},
			want: http.StatusUnauthorized,
		},
		{
			name:   "no grant at all",
			target: saQueryWSA,
			setup:  func(spoke *saSpoke) { spoke.revoke(saTenant) },
			want:   http.StatusForbidden,
		},
		{
			name:   "another namespace",
			target: "/proxy/prod/prometheus-tenancy/api/v1/query?namespace=ws-b&query=up",
			want:   http.StatusForbidden,
		},
		{
			name:   "PromQL naming another namespace",
			target: "/proxy/prod/prometheus-tenancy/api/v1/query?namespace=ws-a&query=" + url.QueryEscape(`up{namespace="ws-b"}`),
			want:   http.StatusBadRequest,
		},
		{
			name:   "cluster that does not exist",
			target: "/proxy/missing/prometheus-tenancy/api/v1/query?namespace=ws-a&query=up",
			want:   http.StatusNotFound,
		},
		{
			name:   "agent may not create TokenReviews",
			target: saQueryWSA,
			setup:  func(spoke *saSpoke) { spoke.failNext("tokenreviews", http.StatusForbidden) },
			want:   http.StatusServiceUnavailable,
		},
		{
			name:   "agent cannot reach kube-apiserver",
			target: saQueryWSA,
			setup:  func(spoke *saSpoke) { spoke.failNext("tokenreviews", http.StatusBadGateway) },
			want:   http.StatusServiceUnavailable,
		},
		{
			name:   "SubjectAccessReview fails",
			target: saQueryWSA,
			setup:  func(spoke *saSpoke) { spoke.failNext("subjectaccessreviews", http.StatusInternalServerError) },
			want:   http.StatusServiceUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub, _, spoke, token := newSATenant(t)
			if tt.token != nil {
				token = tt.token(t, spoke)
			}
			if tt.setup != nil {
				tt.setup(spoke)
			}
			if rec := saGet(t, hub, tt.target, token); rec.Code != tt.want {
				t.Errorf("status = %d, want %d; body %s", rec.Code, tt.want, rec.Body)
			}
			if n := spoke.count("prometheus"); n != 0 {
				t.Errorf("Prometheus got %d queries", n)
			}
		})
	}
}

// TestTenancyServiceAccount_ClusterMetricsAccessDoesNotWiden: a
// ServiceAccount with cluster metrics access still needs get pods in the
// namespace, and is never asked about the cluster.
func TestTenancyServiceAccount_ClusterMetricsAccessDoesNotWiden(t *testing.T) {
	spoke := newSASpoke(t)
	token := saJWT(t, saTenant, saTenantToken, time.Time{})
	spoke.accept(token, saTenant)
	spoke.grant(saTenant, core.ClusterMetricsAccess)
	hub, _ := newSAHub(t, map[string]*saSpoke{"prod": spoke})

	if rec := saGet(t, hub, saQueryWSA, token); rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	for _, r := range spoke.all("subjectaccessreviews") {
		if ra := r.sar.ResourceAttributes; ra == nil || ra.Resource != "pods" {
			t.Errorf("asked about %+v, want only get pods", ra)
		}
	}
}

// TestTenancyServiceAccount_OtherScopesRefuse: the token is good at namespace
// scope and nowhere else.
func TestTenancyServiceAccount_OtherScopesRefuse(t *testing.T) {
	targets := map[string]string{
		"cluster scope": "/proxy/prod/prometheus/api/v1/query?query=up",
		"shared scope":  "/proxy/prod/prometheus-shared/kubevirt-handlers?namespace=ws-a",
		// The mux decodes per segment: the cluster is "c/prometheus-tenancy/x"
		// and the route cluster scope, though the decoded path's third
		// segment reads prometheus-tenancy.
		"escaped slash in the cluster": "/proxy/c%2Fprometheus-tenancy%2Fx/prometheus/api/v1/query?query=up",
	}
	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			hub, _, spoke, token := newSATenant(t)
			spoke.grant(saTenant, core.ClusterMetricsAccess)
			rec := saGet(t, hub, target, token)
			if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 401 or 404", rec.Code)
			}
			for _, kind := range []string{"tokenreviews", "subjectaccessreviews", "selfsubjectaccessreviews", "prometheus"} {
				if n := spoke.count(kind); n != 0 {
					t.Errorf("%d %s: the token must not get anywhere", n, kind)
				}
			}
		})
	}
}

// TestTenancyServiceAccount_RedirectsRefused: a path the mux would redirect
// to the namespace scope is not the namespace scope. A ServiceAccount token
// there meets the OIDC middleware, as before, rather than a redirect.
func TestTenancyServiceAccount_RedirectsRefused(t *testing.T) {
	targets := map[string]string{
		"empty segment":          "/proxy/prod/prometheus-tenancy//api/v1/query?namespace=ws-a&query=up",
		"dot segment":            "/proxy/prod/prometheus-tenancy/x/../api/v1/query?namespace=ws-a&query=up",
		"missing trailing slash": "/proxy/prod/prometheus-tenancy",
	}
	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			hub, _, spoke, token := newSATenant(t)
			for _, tok := range []string{token, saJWT(t, saTenant, "forged", time.Time{})} {
				if rec := saGet(t, hub, target, tok); rec.Code != http.StatusUnauthorized {
					t.Errorf("status = %d, want 401", rec.Code)
				}
			}
			if n := spoke.count("tokenreviews") + spoke.count("prometheus"); n != 0 {
				t.Errorf("%d requests reached the agent", n)
			}
		})
	}
}

// TestTenancyServiceAccount_KeycloakUnchanged: a signed-in user goes through
// all three scopes as before, impersonated, and is never TokenReviewed.
func TestTenancyServiceAccount_KeycloakUnchanged(t *testing.T) {
	spoke := newSASpoke(t)
	spoke.grant("alice", core.ClusterMetricsAccess)
	hub, _ := newSAHub(t, map[string]*saSpoke{"prod": spoke})

	for _, target := range []string{
		"/proxy/prod/prometheus/api/v1/query?query=up",
		saQueryWSA,
		"/proxy/prod/prometheus-shared/kubevirt-handlers?namespace=ws-a",
	} {
		if rec := saGet(t, hub, target, "keycloak-alice"); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, body %s", target, rec.Code, rec.Body)
		}
	}
	if n := spoke.count("tokenreviews") + spoke.count("subjectaccessreviews"); n != 0 {
		t.Errorf("%d ServiceAccount reviews for a signed-in user", n)
	}
	for _, r := range spoke.all("selfsubjectaccessreviews") {
		if u := r.header.Get("Impersonate-User"); u != "alice" {
			t.Errorf("SelfSubjectAccessReview as %q, want alice", u)
		}
	}
}

// TestTenancyServiceAccount_RefusedAsBefore: whatever is not a ServiceAccount
// token meets the OIDC middleware exactly as before, which answers it
// without a TokenReview and without reading the body.
func TestTenancyServiceAccount_RefusedAsBefore(t *testing.T) {
	notAToken := map[string]string{
		"no Authorization":             "",
		"expired Keycloak token":       "keycloak-expired",
		"not a JWT":                    "abc.def",
		"JWT of someone else":          saJWT(t, "f3b1c2d4-keycloak-user", "kc", time.Time{}),
		"expired ServiceAccount token": saJWT(t, saTenant, "old", time.Now().Add(-time.Minute)),
	}
	for name, token := range notAToken {
		t.Run(name, func(t *testing.T) {
			hub, _, spoke, _ := newSATenant(t)
			// What the route answered before it took ServiceAccount tokens:
			// the OIDC middleware alone.
			before := httptest.NewRecorder()
			oidcOnly := authn.NewMiddleware(saKeycloak).Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("the OIDC middleware let the request through")
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, saQueryWSA, http.NoBody)
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			oidcOnly.ServeHTTP(before, req)

			rec := saGet(t, hub, saQueryWSA, token)
			if rec.Code != http.StatusUnauthorized || rec.Code != before.Code {
				t.Errorf("status = %d, want 401 as before (%d)", rec.Code, before.Code)
			}
			if rec.Body.String() != before.Body.String() || rec.Header().Get("Content-Type") != before.Header().Get("Content-Type") {
				t.Errorf("answer = %s %q, want as before: %s %q", rec.Header().Get("Content-Type"), rec.Body, before.Header().Get("Content-Type"), before.Body)
			}
			if n := spoke.count("tokenreviews"); n != 0 {
				t.Errorf("%d TokenReviews sent", n)
			}
		})
	}
}

// TestTenancyServiceAccount_RefusedBeforeTheBody: a token that fails is 401
// whatever the body holds — not 400 for its PromQL, nor 413 for its size.
func TestTenancyServiceAccount_RefusedBeforeTheBody(t *testing.T) {
	body := "query=sum(&pad=" + strings.Repeat("a", 11<<20)
	tokens := map[string]string{
		"ServiceAccount token the cluster refuses": saJWT(t, saTenant, "forged", time.Time{}),
		"not a ServiceAccount token":               "keycloak-expired",
	}
	for name, token := range tokens {
		t.Run(name, func(t *testing.T) {
			hub, _, _, _ := newSATenant(t)
			if rec := saPost(t, hub, "/proxy/prod/prometheus-tenancy/api/v1/query?namespace=ws-a", token, body); rec.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", rec.Code)
			}
		})
	}
}

// TestTenancyServiceAccount_RemembersFor30Seconds: one TokenReview and one
// SubjectAccessReview per half minute, then the cluster is asked again.
func TestTenancyServiceAccount_RemembersFor30Seconds(t *testing.T) {
	hub, clock, spoke, token := newSATenant(t)
	refused := saJWT(t, saTenant, "forged", time.Time{})

	ask := func() {
		t.Helper()
		if rec := saGet(t, hub, saQueryWSA, token); rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		if rec := saGet(t, hub, saQueryWSA, refused); rec.Code != http.StatusUnauthorized {
			t.Fatalf("refused token: status = %d", rec.Code)
		}
	}
	ask()
	clock.advance(29 * time.Second)
	ask()
	if tr, sar := spoke.count("tokenreviews"), spoke.count("subjectaccessreviews"); tr != 2 || sar != 1 {
		t.Errorf("within 30 s: %d TokenReviews and %d SubjectAccessReviews, want 2 (one per token) and 1", tr, sar)
	}

	clock.advance(2 * time.Second)
	ask()
	if tr, sar := spoke.count("tokenreviews"), spoke.count("subjectaccessreviews"); tr != 4 || sar != 2 {
		t.Errorf("after 30 s: %d TokenReviews and %d SubjectAccessReviews, want 4 and 2", tr, sar)
	}
}

// TestTenancyServiceAccount_RemembersNoLongerThanTheToken: an answer about a
// token lapses with the token.
func TestTenancyServiceAccount_RemembersNoLongerThanTheToken(t *testing.T) {
	spoke := newSASpoke(t)
	token := saJWT(t, saTenant, "short", time.Now().Add(10*time.Second))
	spoke.accept(token, saTenant)
	spoke.grant(saTenant, core.NamespaceMetricsAccess("ws-a"))
	hub, clock := newSAHub(t, map[string]*saSpoke{"prod": spoke})

	saGet(t, hub, saQueryWSA, token)
	clock.advance(11 * time.Second)
	saGet(t, hub, saQueryWSA, token)
	if n := spoke.count("tokenreviews"); n != 2 {
		t.Errorf("%d TokenReviews, want 2: the first answer must lapse when the token does", n)
	}
}

// TestTenancyServiceAccount_FailuresNotRemembered: a cluster that could not
// answer is asked again on the next request.
func TestTenancyServiceAccount_FailuresNotRemembered(t *testing.T) {
	for _, kind := range []string{"tokenreviews", "subjectaccessreviews"} {
		t.Run(kind, func(t *testing.T) {
			hub, _, spoke, token := newSATenant(t)
			spoke.failNext(kind, http.StatusBadGateway)
			if rec := saGet(t, hub, saQueryWSA, token); rec.Code != http.StatusServiceUnavailable {
				t.Errorf("first: status = %d, want 503", rec.Code)
			}
			if rec := saGet(t, hub, saQueryWSA, token); rec.Code != http.StatusOK {
				t.Errorf("second: status = %d, want 200", rec.Code)
			}
			if n := spoke.count(kind); n != 2 {
				t.Errorf("%d %s, want 2", n, kind)
			}
		})
	}
}

// TestTenancyServiceAccount_ClusterInTheKey: a token one cluster accepted is
// reviewed again by the next cluster it is shown to.
func TestTenancyServiceAccount_ClusterInTheKey(t *testing.T) {
	token := saJWT(t, saTenant, saTenantToken, time.Time{})
	a, b := newSASpoke(t), newSASpoke(t)
	for _, s := range []*saSpoke{a, b} {
		s.accept(token, saTenant)
		s.grant(saTenant, core.NamespaceMetricsAccess("ws-a"))
	}
	hub, _ := newSAHub(t, map[string]*saSpoke{"a": a, "b": b})

	for _, cluster := range []string{"a", "b"} {
		if rec := saGet(t, hub, "/proxy/"+cluster+"/prometheus-tenancy/api/v1/query?namespace=ws-a&query=up", token); rec.Code != http.StatusOK {
			t.Errorf("cluster %s: status = %d", cluster, rec.Code)
		}
	}
	if n := b.count("tokenreviews"); n != 1 {
		t.Errorf("cluster b got %d TokenReviews, want its own 1", n)
	}
}

// TestTenancyServiceAccount_RefusedTokensDoNotCrowdOut: a flood of refused
// tokens fills only their own share of the cache.
func TestTenancyServiceAccount_RefusedTokensDoNotCrowdOut(t *testing.T) {
	hub, _, spoke, token := newSATenant(t, cache.WithMaxServiceAccountReviewEntries(2))

	for i := range 5 {
		saGet(t, hub, saQueryWSA, saJWT(t, saTenant, fmt.Sprintf("forged-%d", i), time.Time{}))
	}
	for range 3 {
		if rec := saGet(t, hub, saQueryWSA, token); rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
	}
	if n := spoke.count("tokenreviews"); n != 6 {
		t.Errorf("%d TokenReviews, want 6: five refused, one for the tenant's token", n)
	}
}

// TestTenancyServiceAccount_ConcurrentTokenReviews: a cluster runs at most
// cache.MaxConcurrentTokenReviews at once and refuses more with 503, without
// queueing; remembered answers and repeats of a token in flight cost none.
func TestTenancyServiceAccount_ConcurrentTokenReviews(t *testing.T) {
	hub, _, spoke, warm := newSATenant(t)
	if rec := saGet(t, hub, saQueryWSA, warm); rec.Code != http.StatusOK {
		t.Fatalf("warm-up: status = %d", rec.Code)
	}

	gate := make(chan struct{})
	spoke.mu.Lock()
	spoke.gate = gate
	spoke.mu.Unlock()

	tokens := make([]string, cache.MaxConcurrentTokenReviews)
	for i := range tokens {
		tokens[i] = saJWT(t, saTenant, fmt.Sprintf("pod-%d", i), time.Time{})
		spoke.accept(tokens[i], saTenant)
	}
	var wg sync.WaitGroup
	codes := make(chan int, len(tokens)+4)
	run := func(token string) {
		wg.Go(func() { codes <- saGet(t, hub, saQueryWSA, token).Code })
	}
	for _, token := range tokens {
		run(token)
	}
	// Four more of one token already in flight.
	for range 4 {
		run(tokens[0])
	}

	waitForSAReviews(t, spoke, 1+len(tokens))

	extra := saJWT(t, saTenant, "one-too-many", time.Time{})
	spoke.accept(extra, saTenant)
	if rec := saGet(t, hub, saQueryWSA, extra); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("past the limit: status = %d, want 503", rec.Code)
	}
	if rec := saGet(t, hub, saQueryWSA, warm); rec.Code != http.StatusOK {
		t.Errorf("remembered token past the limit: status = %d, want 200", rec.Code)
	}

	close(gate)
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Errorf("a request waiting on its review got %d, want 200", code)
		}
	}
	if n := spoke.count("tokenreviews"); n != 1+len(tokens) {
		t.Errorf("%d TokenReviews, want %d: one per token, none for the one too many", n, 1+len(tokens))
	}
}

func waitForSAReviews(t *testing.T, spoke *saSpoke, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for spoke.count("tokenreviews") < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d TokenReviews arrived, want %d", spoke.count("tokenreviews"), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestTenancyServiceAccount_Federates: a tenant's own Prometheus federates
// its namespace's series and nothing else, with a ServiceAccount token or as a
// signed-in user. Prometheus serves /federate on GET alone, so a POST reaches
// it as a GET.
func TestTenancyServiceAccount_Federates(t *testing.T) {
	const federateWSA = "/proxy/prod/prometheus-tenancy/federate?namespace=ws-a"

	t.Run("each match[] narrowed", func(t *testing.T) {
		hub, _, spoke, token := newSATenant(t)
		target := federateWSA + "&" + url.Values{"match[]": {`up`, `{job="reader"}`}}.Encode()
		rec := saGet(t, hub, target, token)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		if rec.Body.String() != saFederateBody || rec.Header().Get("Content-Type") != saFederateContentType {
			t.Errorf("answer = %q %q, want Prometheus' own", rec.Header().Get("Content-Type"), rec.Body)
		}
		assertSAFederated(t, spoke, `{__name__="up",namespace="ws-a"}`, `{job="reader",namespace="ws-a"}`)
	})

	t.Run("POST", func(t *testing.T) {
		hub, _, spoke, token := newSATenant(t)
		body := url.Values{"match[]": {`up`}}.Encode()
		if rec := saPost(t, hub, federateWSA, token, body); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		assertSAFederated(t, spoke, `{__name__="up",namespace="ws-a"}`)
	})

	t.Run("no match[]", func(t *testing.T) {
		hub, _, spoke, token := newSATenant(t)
		if rec := saGet(t, hub, federateWSA, token); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		assertSAFederated(t, spoke, `{namespace="ws-a"}`)
	})

	t.Run("match[] naming another namespace", func(t *testing.T) {
		hub, _, spoke, token := newSATenant(t)
		target := federateWSA + "&" + url.Values{"match[]": {`up`, `{namespace="ws-b"}`}}.Encode()
		if rec := saGet(t, hub, target, token); rec.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400; body %s", rec.Code, rec.Body)
		}
		if n := spoke.count("prometheus"); n != 0 {
			t.Errorf("Prometheus got %d requests", n)
		}
	})

	t.Run("signed-in user", func(t *testing.T) {
		spoke := newSASpoke(t)
		spoke.grant("alice", core.NamespaceMetricsAccess("ws-a"))
		hub, _ := newSAHub(t, map[string]*saSpoke{"prod": spoke})
		if rec := saGet(t, hub, federateWSA, "keycloak-alice"); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		assertSAFederated(t, spoke, `{namespace="ws-a"}`)
	})

	t.Run("cluster scope", func(t *testing.T) {
		spoke := newSASpoke(t)
		spoke.grant("alice", core.ClusterMetricsAccess)
		hub, _ := newSAHub(t, map[string]*saSpoke{"prod": spoke})
		if rec := saGet(t, hub, "/proxy/prod/prometheus/federate?match[]=up", "keycloak-alice"); rec.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403; body %s", rec.Code, rec.Body)
		}
		if n := spoke.count("prometheus"); n != 0 {
			t.Errorf("Prometheus got %d requests", n)
		}
	})
}

// assertSAFederated: Prometheus got one /federate, a GET, with exactly want
// as its match[].
func assertSAFederated(t *testing.T, spoke *saSpoke, want ...string) {
	t.Helper()
	got := spoke.all("prometheus")
	if len(got) != 1 {
		t.Fatalf("Prometheus got %d requests, want 1", len(got))
	}
	if got[0].method != http.MethodGet || got[0].path != "/__otterscale/proxy/federate" {
		t.Errorf("Prometheus got %s %s, want GET /__otterscale/proxy/federate", got[0].method, got[0].path)
	}
	if m := got[0].query["match[]"]; !slices.Equal(m, want) {
		t.Errorf("match[] reached Prometheus as %q, want %q", m, want)
	}
	if got[0].query.Has("namespace") {
		t.Error("namespace parameter forwarded")
	}
	if a := got[0].header.Get("Authorization"); a != "" {
		t.Errorf("Authorization %q forwarded", a)
	}
}
