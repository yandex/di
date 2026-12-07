// Package dihttp connects a di.Scope to net/http.
//
// A [Middleware] gives every request its own child scope holding the
// *http.Request, so services that depend on the request are declared once in
// the application scope as Scoped and built per request. Handlers reach the
// scope through [di.FromContext], or are made with [Handle], which resolves a
// handler type from that scope and calls one of its methods. [Module]
// registers the middleware as a service; [NewMiddleware] makes one directly.
// [Serve] runs an *http.Server the container builds for as long as its scope.
//
// The *http.Request a request scope holds is the one Handle serves.
// Middleware between the Middleware and the router hands on copies: auth and
// tracing put values in a copy's context, and ServeMux writes path values into
// the copy it is given. So the scope builds its *http.Request when it is first
// resolved, and Handle points it at its own request before resolving H. A key
// serves one value per scope and a resolved one cannot be replaced, which
// leaves two cases where the scope holds an earlier request: one already
// resolved there, by middleware that resolves a request-scoped service, stays
// the one it was; and a handler that reaches the scope through
// [di.FromContext] instead of Handle resolves the request the Middleware was
// given. Handle points at whatever request it is handed: one made in-process
// from a request's context and served through Handle, with no Middleware of
// its own, becomes that scope's request if nothing has resolved one yet.
package dihttp

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"

	"golang.yandex/di"
)

// Middleware gives every request its own child scope of the application
// scope: the *http.Request is registered in it, the scope is attached to the
// request context, and it is stopped and detached when the handler returns.
// A hook that fails as it stops reaches the application scope's observers as
// an EventDrain or EventStop with Err set. It has the usual middleware shape,
// so it wraps a handler directly or goes into a router's Use.
type Middleware func(http.Handler) http.Handler

// Module registers a Middleware over the scope it is applied to, so that a
// constructor wired into that scope can take one as a parameter:
//
//	app.Use(dihttp.Module, api.Module)
//
//	func NewServer(cfg Config, mw dihttp.Middleware) *http.Server {
//		return &http.Server{Addr: cfg.Addr, Handler: mw(mux)}
//	}
//
// It is registered with Provide rather than Wire because the
// middleware needs the scope itself, to open a child per request.
func Module(s *di.Scope) {
	s.Provide(NewMiddleware)
}

// NewMiddleware makes a Middleware whose request scopes are children of s.
func NewMiddleware(s *di.Scope) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := s.Child("request")
			served := new(atomic.Pointer[http.Request])
			r = r.WithContext(context.WithValue(di.WithScope(r.Context(), req), nextRequest{}, served))
			served.Store(r)
			// A constructor, not a Value: the request is read when first
			// resolved, so Handle can still point it at the request it serves.
			req.Wire[*http.Request](served.Load)
			defer func() { _ = req.Stop(context.WithoutCancel(r.Context())) }()
			next.ServeHTTP(w, r)
		})
	}
}

// Handle serves each request with a method of H, resolved from the request's
// scope. A method expression names both, so no type argument is needed:
//
//	mux.Handle("GET /users/{id}", dihttp.Handle((*Users).Show))
//
// H is a service like any other: declared Scoped when it needs the request,
// and once for the application when it does not. Before resolving H, Handle
// points the scope's *http.Request at the request it serves, so H's
// constructors see what middleware between the Middleware and the router
// added (see the package doc for when they cannot). A wiring failure at
// request time panics with the error, which net/http recovers and logs with
// the request; Validate at startup is what keeps that from happening.
func Handle[H any](method func(H, http.ResponseWriter, *http.Request)) http.Handler {
	return HandleFunc(method)
}

// HandleFunc is Handle as an http.HandlerFunc, for routers whose route
// methods take one rather than an http.Handler; it resolves and fails as
// Handle does:
//
//	r.Get("/users/{id}", dihttp.HandleFunc((*Users).Show))
func HandleFunc[H any](method func(H, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, ok := di.FromContext(r.Context())
		if !ok {
			panic("dihttp: no request scope on the context; is the Middleware above this handler?")
		}
		pointRequest(r)
		method(req.Get[H](), w, r)
	}
}

// nextRequest keys the *http.Request a request scope serves once it is first
// resolved.
type nextRequest struct{}

// pointRequest makes r the request its request scope serves, unless that
// scope has resolved its request already.
func pointRequest(r *http.Request) {
	if next, ok := r.Context().Value(nextRequest{}).(*atomic.Pointer[http.Request]); ok {
		next.Store(r)
	}
}

// Serve runs the server b builds for as long as its scope does. It makes the
// binding Eager and gives it every lifecycle hook, so add none of your own: a
// hook added before or after is rejected as a second one, named at the line
// in this package that added the other.
//
//	dihttp.Serve(app.Wire[*http.Server](NewServer))
//
// OnStart binds the listener, so a busy port fails Start; when Addr asks for
// port 0, the port chosen is written back into it. A worker serves once the
// whole Start has succeeded (see [di.Scope.Ready]), so a start that rolls back
// serves no request; serving that stops with an error stops the application.
// OnDrain shuts the server down gracefully, letting requests in flight finish
// with their scopes, and OnStop closes it. A server with a TLSConfig is served
// with ServeTLS, from the certificates there.
//
// A key names one value per scope, so a second server in the same scope is
// registered under a type of its own, one whose underlying type is
// *http.Server. A constructor returning *http.Server still serves it:
//
//	type AdminServer *http.Server
//
//	dihttp.Serve(app.Wire[AdminServer](NewAdminServer))
func Serve[S ~*http.Server](b di.Binding[S]) di.Binding[S] {
	s := b.Owner()
	// An Eager binding is never Scoped, so it builds one server and this is
	// its listener, handed from OnStart to the worker the start step launches.
	var ln net.Listener
	return b.Eager().
		OnStart(func(ctx context.Context, served S) (err error) {
			srv := (*http.Server)(served)
			addr := listenAddr(srv)
			var lc net.ListenConfig
			if ln, err = lc.Listen(ctx, "tcp", addr); err != nil {
				return err
			}
			if host, port, err := net.SplitHostPort(addr); err == nil && port == "0" {
				_, port, _ = net.SplitHostPort(ln.Addr().String())
				srv.Addr = net.JoinHostPort(host, port)
			}
			return nil
		}).
		Go(func(ctx context.Context, served S) error {
			srv := (*http.Server)(served)
			// Serve closes the listener, but ServeTLS can fail before
			// reaching it, and nothing else would.
			defer func() { _ = ln.Close() }()
			select {
			case <-s.Ready():
			case <-ctx.Done():
				return nil // the start failed and rolled back
			}
			// The drain shuts the server down before the worker is cancelled;
			// this closes it when a missed deadline skipped the drain.
			defer context.AfterFunc(ctx, func() { _ = srv.Close() })()
			var err error
			if srv.TLSConfig != nil {
				err = srv.ServeTLS(ln, "", "")
			} else {
				err = srv.Serve(ln)
			}
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		}).
		OnDrain(func(ctx context.Context, srv S) error { return (*http.Server)(srv).Shutdown(ctx) }).
		OnStop(func(_ context.Context, srv S) error { return (*http.Server)(srv).Close() })
}

// listenAddr is the address Serve binds: Addr, or the scheme's port as
// ListenAndServe would choose it.
func listenAddr(srv *http.Server) string {
	def := ":http"
	if srv.TLSConfig != nil {
		def = ":https"
	}
	return cmp.Or(srv.Addr, def)
}
