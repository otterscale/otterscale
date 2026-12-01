package http

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strings"
	"time"

	"connectrpc.com/authn"
	connectcors "connectrpc.com/cors"
	"github.com/rs/cors"

	"github.com/otterscale/otterscale/internal/core"
)

// MountFunc registers handlers onto the provided ServeMux, which lets the
// caller register multiple services.
type MountFunc func(mux *http.ServeMux) error

type ServerOption func(*Server)

// Request timeouts. ReadHeaderTimeout always applies; the read and write
// timeouts bound a single request/response exchange, so they are lifted
// per-request for long-running paths (see WithLongRunningPaths) and disabled
// entirely by WithoutRequestTimeouts. IdleTimeout is set explicitly rather than
// inherited from ReadTimeout, so disabling the latter does not leave keep-alive
// connections unbounded.
const (
	readHeaderTimeout = 5 * time.Second
	requestTimeout    = 5 * time.Minute
	idleTimeout       = 5 * time.Minute
)

// Server is an HTTP/H2C server with optional CORS and authentication
// middleware. It implements transport.Listener.
type Server struct {
	inner                *http.Server
	address              string
	listener             net.Listener
	mount                MountFunc
	authMiddleware       *authn.Middleware
	publicPaths          map[string]struct{}
	publicPathPrefixes   []string
	serviceAccountRoutes map[string]struct{}
	longRunningPaths     map[string]struct{}
	noRequestTimeouts    bool
	allowedOrigins       []string
	log                  *slog.Logger
}

// WithAddress sets the listen address (e.g. ":8299").
func WithAddress(address string) ServerOption {
	return func(s *Server) { s.address = address }
}

// WithListener makes Start serve on ln instead of creating a TCP listener from
// the configured address.
func WithListener(ln net.Listener) ServerOption {
	return func(s *Server) { s.listener = ln }
}

func WithMount(mount MountFunc) ServerOption {
	return func(s *Server) { s.mount = mount }
}

func WithAuthMiddleware(m *authn.Middleware) ServerOption {
	return func(s *Server) { s.authMiddleware = m }
}

// WithPublicPaths configures paths that bypass authentication. Paths are
// normalised to always include a leading "/".
func WithPublicPaths(paths []string) ServerOption {
	return func(s *Server) {
		if len(paths) == 0 {
			return
		}
		if s.publicPaths == nil {
			s.publicPaths = make(map[string]struct{}, len(paths))
		}
		for _, p := range paths {
			if p == "" {
				continue
			}
			if p[0] != '/' {
				p = "/" + p
			}
			s.publicPaths[p] = struct{}{}
		}
	}
}

// WithPublicPathPrefixes serves any request whose path starts with one of these
// prefixes without OIDC token verification. Prefixes are normalised to always
// include a leading "/".
func WithPublicPathPrefixes(prefixes []string) ServerOption {
	return func(s *Server) {
		for _, p := range prefixes {
			if p == "" {
				continue
			}
			if p[0] != '/' {
				p = "/" + p
			}
			s.publicPathPrefixes = append(s.publicPathPrefixes, p)
		}
	}
}

// WithServiceAccountRoutes names mux patterns, exactly as registered, whose
// handlers authenticate Kubernetes ServiceAccount tokens themselves. A request
// the mux routes to one of them, with a bearer token that claims a
// ServiceAccount (core.ParseServiceAccountToken), skips OIDC — which would
// refuse it anyway, since no Keycloak subject may start with "system:" — and
// reaches the handler with no identity at all: the handler has the token
// checked and keeps whoever it belongs to to itself. Every other request is
// authenticated as before.
//
// The route is the mux's own match, not the path as a string: the two part
// ways where an escaped "/" sits in a wildcard segment. A path the mux would
// redirect (an empty segment, a missing trailing slash) is not the route
// either, even though the mux names the pattern it redirects to.
func WithServiceAccountRoutes(patterns ...string) ServerOption {
	return func(s *Server) {
		if s.serviceAccountRoutes == nil {
			s.serviceAccountRoutes = make(map[string]struct{}, len(patterns))
		}
		for _, p := range patterns {
			s.serviceAccountRoutes[p] = struct{}{}
		}
	}
}

// WithLongRunningPaths marks paths whose response is a long-lived stream
// (server-streaming RPCs such as watch, log follow, exec, port-forward and
// VNC). Their connection deadlines are cleared, because the request timeouts
// bound a whole exchange: over HTTP/1.1 they would cut every such stream off
// after requestTimeout.
func WithLongRunningPaths(paths []string) ServerOption {
	return func(s *Server) {
		if s.longRunningPaths == nil {
			s.longRunningPaths = make(map[string]struct{}, len(paths))
		}
		for _, p := range paths {
			if p == "" {
				continue
			}
			if p[0] != '/' {
				p = "/" + p
			}
			s.longRunningPaths[p] = struct{}{}
		}
	}
}

// WithoutRequestTimeouts is meant for the agent, which proxies arbitrary
// kube-apiserver traffic (exec, attach, port-forward, log follow, watch) of
// unbounded duration, whose upgraded connections keep the deadlines set before
// the connection was hijacked. The agent serves exclusively on an in-memory
// pipe behind the tunnel, so there is no untrusted peer to protect it from.
func WithoutRequestTimeouts() ServerOption {
	return func(s *Server) { s.noRequestTimeouts = true }
}

func WithAllowedOrigins(origins []string) ServerOption {
	return func(s *Server) { s.allowedOrigins = origins }
}

// WithHTTPLogger defaults to slog.Default with a "component" attribute.
func WithHTTPLogger(log *slog.Logger) ServerOption {
	return func(s *Server) { s.log = log }
}

func NewServer(ctx context.Context, opts ...ServerOption) (*Server, error) {
	s := &Server{
		address: ":8299",
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.log == nil {
		s.log = slog.Default().With("component", "http-server")
	}
	// In server mode, require explicit CORS origins rather than accidentally
	// exposing the API to every origin in production.
	if s.authMiddleware != nil && len(s.allowedOrigins) == 0 {
		return nil, fmt.Errorf("http server: allowed origins must be configured when authentication is enabled; " +
			"set --allowed-origins or OTTERSCALE_SERVER_ALLOWED_ORIGINS")
	}
	if s.listener == nil {
		var lc net.ListenConfig
		ln, err := lc.Listen(ctx, "tcp", s.address)
		if err != nil {
			return nil, fmt.Errorf("http listen %q: %w", s.address, err)
		}
		s.listener = ln
	}

	handler, err := s.buildHandler()
	if err != nil {
		return nil, err
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	read, write := requestTimeout, requestTimeout
	if s.noRequestTimeouts {
		read, write = 0, 0
	}

	s.inner = &http.Server{
		Addr:              s.address,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       read,
		WriteTimeout:      write,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    8 * 1024, // 8 KiB
		Protocols:         protocols,
	}

	return s, nil
}

// Handler exposes the top-level handler for testing the middleware chain
// without a real listener.
func (s *Server) Handler() http.Handler {
	return s.inner.Handler
}

// Start blocks until the server is shut down or hits an unrecoverable error.
func (s *Server) Start(ctx context.Context) error {
	s.inner.BaseContext = func(net.Listener) context.Context {
		return ctx
	}

	s.log.Info("starting",
		"address", s.listener.Addr().String(),
		"auth", s.authMiddleware != nil,
		"public_paths", len(s.publicPaths),
		"allowed_origins", s.allowedOrigins,
	)

	if err := s.inner.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http serve: %w", err)
	}

	return nil
}

// Stop drains connections gracefully, forcing an immediate close if that
// exceeds the context deadline.
func (s *Server) Stop(ctx context.Context) error {
	s.log.Info("shutting down")
	if err := s.inner.Shutdown(ctx); err != nil {
		s.log.Error("graceful shutdown failed, forcing close", "error", err)
		return s.inner.Close()
	}
	return nil
}

// buildHandler assembles the middleware stack: H2C -> CORS -> Auth ->
// Deadlines -> Mux.
func (s *Server) buildHandler() (http.Handler, error) {
	mux := http.NewServeMux()
	if s.mount != nil {
		if err := s.mount(mux); err != nil {
			return nil, fmt.Errorf("mount routes: %w", err)
		}
	}

	// Deadlines are lifted closest to the mux, so the decision is made once per
	// request, after routing information is available and before any handler
	// starts writing.
	handler := s.wrapDeadlines(mux)

	if s.authMiddleware != nil {
		handler = s.wrapAuth(mux, handler)
	}

	handler = s.wrapCORS(handler)

	return handler, nil
}

// wrapDeadlines clears the connection deadlines for long-running paths so a
// streaming response is not cut off mid-flight.
//
// Over HTTP/1.1 the write timeout is a hard deadline on the entire response, so
// a watch or log-follow stream would end after requestTimeout. Over HTTP/2 the
// timeouts are progress-based and this is a no-op, which is why
// SetWriteDeadline reporting ErrNotSupported is not worth surfacing.
func (s *Server) wrapDeadlines(next http.Handler) http.Handler {
	if len(s.longRunningPaths) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.longRunningPaths[r.URL.Path]; ok {
			clearDeadlines(w, s.log)
		}
		next.ServeHTTP(w, r)
	})
}

// clearDeadlines sets the zero time, which means "no deadline".
func clearDeadlines(w http.ResponseWriter, log *slog.Logger) {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		log.Warn("failed to clear read deadline for long-running request", "error", err)
	}
	if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		log.Warn("failed to clear write deadline for long-running request", "error", err)
	}
}

// wrapAuth applies the authn middleware, skipping public paths — exact matches
// first, then prefixes — and ServiceAccount tokens on the routes that take
// them (WithServiceAccountRoutes).
func (s *Server) wrapAuth(mux *http.ServeMux, next http.Handler) http.Handler {
	protected := s.authMiddleware.Wrap(bridgeUserInfo(next))
	if len(s.publicPaths) == 0 && len(s.publicPathPrefixes) == 0 && len(s.serviceAccountRoutes) == 0 {
		return protected
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.isPublicPath(r.URL.Path) || s.isServiceAccountRequest(mux, r) {
			next.ServeHTTP(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

// redirectHandlerType is what ServeMux.Handler returns for a path it
// redirects, together with the pattern of the route it redirects to.
var redirectHandlerType = reflect.TypeOf(http.RedirectHandler("/", http.StatusTemporaryRedirect))

// isServiceAccountRequest reports a request with a ServiceAccount token that
// the mux routes to a pattern WithServiceAccountRoutes named.
func (s *Server) isServiceAccountRequest(mux *http.ServeMux, r *http.Request) bool {
	if len(s.serviceAccountRoutes) == 0 {
		return false
	}
	h, pattern := mux.Handler(r)
	if _, ok := s.serviceAccountRoutes[pattern]; !ok || reflect.TypeOf(h) == redirectHandlerType {
		return false
	}
	token, ok := authn.BearerToken(r)
	if !ok {
		return false
	}
	_, ok = core.ParseServiceAccountToken(token, time.Now())
	return ok
}

// bridgeUserInfo copies the authn-stored UserInfo into the domain-level
// context key, so infrastructure adapters can read the user identity without
// depending on the transport-specific authn package.
func bridgeUserInfo(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if info, ok := authn.GetInfo(r.Context()).(core.UserInfo); ok {
			r = r.WithContext(core.WithUserInfo(r.Context(), info))
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isPublicPath(path string) bool {
	if _, ok := s.publicPaths[path]; ok {
		return true
	}
	for _, prefix := range s.publicPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// wrapCORS allows all origins when none are configured (agent mode). That is
// safe because the agent serves exclusively on an in-memory pipe listener
// behind the chisel tunnel: browser traffic never reaches it directly, and
// origin restrictions are enforced at the server layer. In server mode
// NewServer's startup validation guarantees allowedOrigins is non-empty.
func (s *Server) wrapCORS(next http.Handler) http.Handler {
	if len(s.allowedOrigins) == 0 {
		return cors.AllowAll().Handler(next)
	}
	c := cors.New(cors.Options{
		AllowedOrigins:   s.allowedOrigins,
		AllowedMethods:   connectcors.AllowedMethods(),
		AllowedHeaders:   connectcors.AllowedHeaders(),
		ExposedHeaders:   connectcors.ExposedHeaders(),
		AllowCredentials: true,
		MaxAge:           7200,
	})
	return c.Handler(next)
}
