package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/authn"
	"github.com/prometheus-community/prom-label-proxy/injectproxy"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/otterscale/otterscale/internal/core"
)

const (
	// namespaceParam is read from the URL only, as OpenShift's kube-rbac-proxy
	// does it (rewrites.byQueryParameter), and never forwarded.
	namespaceParam = "namespace"
	namespaceLabel = "namespace"
	queryParam     = "query"
	matchParam     = "match[]"

	// federatePath is open at namespace scope alone: cluster scope's
	// allowlist (core.AllowedPrometheusPath) leaves it out.
	federatePath = "/federate"

	formContentType = "application/x-www-form-urlencoded"
	// maxFormBytes is net/http's own ceiling for a parsed form body, which
	// Prometheus' form parsing has too. It applies to both the caller's body
	// and the body the hub forwards.
	maxFormBytes = 10 << 20
)

// tenancyKind is what namespace scope does with an endpoint.
type tenancyKind int

const (
	tenancyForbidden tenancyKind = iota
	tenancyQuery                 // PromQL in `query`
	tenancyMatch                 // series selectors in `match[]`
	tenancyFederate              // series selectors in `match[]`, forwarded in the URL
)

var (
	errBadTenancyRequest = errors.New("bad request")
	errBodyTooLarge      = errors.New("request body too large")
	// errNoNamespaceRule is a hub bug: an endpoint kind reached the rewrite
	// without a rule for it.
	errNoNamespaceRule = errors.New("no namespace rule for this endpoint")
)

// ServeTenancy forwards /proxy/{cluster}/prometheus-tenancy/{path...}?namespace=<ns>
// for callers who may get pods in <ns>, or who have cluster metrics access,
// rewritten to namespace="<ns>" by prom-label-proxy's enforcer — the package
// OpenShift's prom-label-proxy sidecar runs, with its --error-on-replace: a
// selector that cannot match <ns> is refused, one that can is narrowed to it.
// The rewrite is the enforcer's, unchanged; the hub adds no rules of its own.
// /federate, which cluster scope does not open, is here so that a Workspace's
// own Prometheus can federate its namespace.
//
// What is forwarded is always the hub's own re-encoding of what it checked,
// never the request's raw query string or body, so Prometheus cannot read a
// parameter the hub did not see.
//
// A caller with a ServiceAccount token instead of a signed-in user is
// authenticated here, by that cluster (serviceAccountCaller), before anything
// else; and gets <ns> only if it may get pods there: cluster metrics access
// does not widen what a ServiceAccount sees through the hub.
func (h *ProxyHandler) ServeTenancy(w http.ResponseWriter, r *http.Request) {
	cluster := r.PathValue("cluster")

	sa, ok := h.serviceAccountCaller(w, r, cluster)
	if !ok {
		return
	}

	promPath, allowed := core.AllowedPrometheusPath("/" + r.PathValue("path"))
	kind := tenancyEndpoint(promPath)
	if kind == tenancyForbidden || (!allowed && kind != tenancyFederate) {
		writePrometheusError(w, http.StatusForbidden, "forbidden", "endpoint not available at namespace scope")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writePrometheusError(w, http.StatusMethodNotAllowed, "bad_data", "only GET and POST")
		return
	}

	query, form, namespace, err := parseTenancyRequest(w, r)
	if err == nil {
		err = enforceNamespace(kind, namespace, query, form)
	}
	method := r.Method
	var body string
	if err == nil {
		switch {
		case kind == tenancyFederate:
			method = http.MethodGet
			err = federateInURL(query, form)
		case method == http.MethodPost:
			body, err = forwardedForm(form)
		}
	}
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, errBodyTooLarge):
			status = http.StatusRequestEntityTooLarge
		case errors.Is(err, injectproxy.ErrEnforceLabel), errors.Is(err, errNoNamespaceRule):
			status = http.StatusInternalServerError
		}
		writePrometheusError(w, status, "bad_data", err.Error())
		return
	}

	target, ok := h.resolve(w, r, cluster)
	if !ok {
		return
	}
	if sa != nil {
		reviewSA := func(ctx context.Context, cluster string, attrs core.AccessAttributes) (bool, error) {
			return h.serviceAccounts.Allowed(ctx, cluster, *sa, attrs)
		}
		if !decideAccess(r.Context(), w, cluster, reviewSA, core.NamespaceMetricsAccess(namespace)) {
			return
		}
	} else if !h.authorize(w, r, cluster, core.NamespaceMetricsAccess(namespace), core.ClusterMetricsAccess) {
		// The namespace first: most callers pass there, and are never asked,
		// nor remembered as refused, about the cluster — so a cluster grant
		// takes effect on their next cluster-scope request instead of after
		// the cache's "no" lapses.
		return
	}

	r.Method = method
	contentType := ""
	if method == http.MethodPost {
		r.Body = io.NopCloser(strings.NewReader(body))
		r.ContentLength = int64(len(body))
		contentType = formContentType
	} else {
		r.Body = http.NoBody
		r.ContentLength = 0
	}
	// The body above is the hub's own plain re-encoding; the caller's
	// Content-Encoding described a body that is not being forwarded.
	r.Header.Del("Content-Encoding")
	h.forward(w, r, target, promPath, query.Encode(), contentType)
}

// serviceAccountCaller authenticates a request that reached this route
// without a signed-in user: the OIDC middleware lets one through here, and
// only here, when its bearer token claims a ServiceAccount. The cluster in
// the URL says by TokenReview whose token it is — no other cluster can, since
// another's namesake ServiceAccount may hold other grants. This comes before
// the hub reads the body or the PromQL, so a caller without a valid token
// gets 401 for nothing.
//
// It returns nil for a signed-in user. ok is false when it has written the
// refusal.
func (h *ProxyHandler) serviceAccountCaller(w http.ResponseWriter, r *http.Request, cluster string) (sa *core.ServiceAccount, ok bool) {
	if hasSignedInUser(r.Context()) {
		return nil, true
	}
	raw, _ := authn.BearerToken(r)
	token, isServiceAccount := core.ParseServiceAccountToken(raw, time.Now())
	if !isServiceAccount {
		writeUnauthenticated(w)
		return nil, false
	}

	reviewed, accepted, err := h.serviceAccounts.ReviewToken(r.Context(), cluster, token)
	if err != nil {
		writeReviewError(w, err, "cannot check this ServiceAccount token on this cluster; retry shortly")
		return nil, false
	}
	if !accepted {
		writePrometheusError(w, http.StatusUnauthorized, "unauthorized", "this cluster does not accept the token as a ServiceAccount's")
		return nil, false
	}
	return &reviewed, true
}

func tenancyEndpoint(promPath string) tenancyKind {
	switch promPath {
	case "/api/v1/query", "/api/v1/query_range":
		return tenancyQuery
	case "/api/v1/series", "/api/v1/labels":
		return tenancyMatch
	case federatePath:
		return tenancyFederate
	}
	if name, ok := strings.CutPrefix(promPath, "/api/v1/label/"); ok {
		if name, ok = strings.CutSuffix(name, "/values"); ok && name != "" && !strings.Contains(name, "/") {
			return tenancyMatch
		}
	}
	return tenancyForbidden
}

// parseTenancyRequest returns the URL parameters minus namespace, the POST
// form (empty for GET) and the namespace. Parsing is strict: url.Values drops
// pairs it cannot parse, and what it dropped would never be checked.
func parseTenancyRequest(w http.ResponseWriter, r *http.Request) (query, form url.Values, namespace string, err error) {
	query, err = url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, nil, "", fmt.Errorf("%w: query string: %w", errBadTenancyRequest, err)
	}

	values := query[namespaceParam]
	if len(values) != 1 {
		return nil, nil, "", fmt.Errorf("%w: exactly one namespace parameter is required", errBadTenancyRequest)
	}
	namespace = values[0]
	if problems := validation.IsDNS1123Label(namespace); len(problems) > 0 {
		return nil, nil, "", fmt.Errorf("%w: namespace %q: %s", errBadTenancyRequest, namespace, strings.Join(problems, "; "))
	}
	query.Del(namespaceParam)

	form = url.Values{}
	if r.Method == http.MethodPost {
		form, err = readForm(w, r)
		if err != nil {
			return nil, nil, "", err
		}
		if form.Has(namespaceParam) {
			return nil, nil, "", fmt.Errorf("%w: namespace belongs in the URL, not the body", errBadTenancyRequest)
		}
	}
	return query, form, namespace, nil
}

// readForm accepts only a urlencoded body. Prometheus would also read a
// multipart one (FormValue parses it), which a urlencoded parse here would
// not see.
func readForm(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != formContentType {
		return nil, fmt.Errorf("%w: a POST body must be %s", errBadTenancyRequest, formContentType)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFormBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, fmt.Errorf("%w: more than %d bytes", errBodyTooLarge, maxFormBytes)
		}
		return nil, fmt.Errorf("%w: body: %w", errBadTenancyRequest, err)
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, fmt.Errorf("%w: body: %w", errBadTenancyRequest, err)
	}
	return form, nil
}

// federateInURL moves the form into query, which forward sends as a GET:
// Prometheus serves /federate on GET alone (web/web.go), reading the URL and
// the body as one form, so a POST would be refused there. The URL has to fit
// the agent's header limit.
func federateInURL(query, form url.Values) error {
	for name, values := range form {
		query[name] = append(query[name], values...)
	}
	if n := forwardedRequestURILen(federatePath, query.Encode()); n > maxForwardedRequestURIBytes {
		return fmt.Errorf("%w: the forwarded request URI is %d bytes, over the %d-byte limit; send fewer match[] per request",
			errBadTenancyRequest, n, maxForwardedRequestURIBytes)
	}
	return nil
}

// forwardedForm is the body the agent receives: the hub's own encoding of the
// rewritten form, which can be longer than what the caller sent. Prometheus
// parses at most maxFormBytes of form and otherwise reads the URL alone, so a
// longer body is refused here instead of reaching it without its matchers.
func forwardedForm(form url.Values) (string, error) {
	body := form.Encode()
	if len(body) > maxFormBytes {
		return "", fmt.Errorf("%w: more than %d bytes once rewritten", errBodyTooLarge, maxFormBytes)
	}
	return body, nil
}

func enforceNamespace(kind tenancyKind, namespace string, query, form url.Values) error {
	matcher := labels.MustNewMatcher(labels.MatchEqual, namespaceLabel, namespace)
	enforcer := injectproxy.NewPromQLEnforcer(true, matcher)

	switch kind {
	case tenancyQuery:
		return enforceQuery(enforcer, query, form)
	case tenancyMatch, tenancyFederate:
		return enforceMatchers(enforcer, matcher, query, form)
	default:
		// ServeTenancy refuses tenancyForbidden before it gets here.
		return fmt.Errorf("%w: kind %d", errNoNamespaceRule, kind)
	}
}

// enforceQuery wants exactly one query between the URL and the body: Prometheus
// reads only one of them (the body's first), so a second is a query that would
// either go unchecked or be checked and ignored.
func enforceQuery(enforcer *injectproxy.PromQLEnforcer, query, form url.Values) error {
	if n := len(query[queryParam]) + len(form[queryParam]); n != 1 {
		return fmt.Errorf("%w: exactly one query parameter is required", errBadTenancyRequest)
	}
	for _, values := range []url.Values{query, form} {
		if !values.Has(queryParam) {
			continue
		}
		enforced, err := enforcer.Enforce(values.Get(queryParam))
		if err != nil {
			return err
		}
		values.Set(queryParam, enforced)
	}
	return nil
}

// enforceMatchers narrows every match[] to the namespace, refusing a selector
// that cannot match it, and supplies one when there is none — otherwise
// labels and label values would answer for the whole cluster.
func enforceMatchers(enforcer *injectproxy.PromQLEnforcer, matcher *labels.Matcher, query, form url.Values) error {
	if len(query[matchParam])+len(form[matchParam]) == 0 {
		query.Set(matchParam, selectorString([]*labels.Matcher{matcher}))
		return nil
	}

	p := parser.NewParser(parser.Options{})
	for _, values := range []url.Values{query, form} {
		for i, selector := range values[matchParam] {
			ms, err := p.ParseMetricSelector(selector)
			if err != nil {
				return fmt.Errorf("%w: %w", injectproxy.ErrQueryParse, err)
			}
			enforced, err := enforcer.EnforceMatchers(ms)
			if err != nil {
				return err
			}
			values[matchParam][i] = selectorString(enforced)
		}
	}
	return nil
}

func selectorString(ms []*labels.Matcher) string {
	parts := make([]string, len(ms))
	for i, m := range ms {
		parts[i] = m.String()
	}
	return "{" + strings.Join(parts, ",") + "}"
}
