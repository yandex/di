package dihttp_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.yandex/di"
	"golang.yandex/di/dihttp"
)

type users struct{}

func (*users) Show(http.ResponseWriter, *http.Request) {}

// A handler served without the Middleware above it has no scope to resolve
// from, and says so rather than failing inside the container.
func TestHandleWithoutAScopePanics(t *testing.T) {
	defer func() {
		msg, _ := recover().(string)
		if !strings.Contains(msg, "no request scope") {
			t.Fatalf("got %q, want a panic naming the missing scope", msg)
		}
	}()
	dihttp.Handle((*users).Show).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
}

type stampKey struct{}

// stamp is middleware of the usual shape: it hands on a copy of the request
// with a value in its context, as auth and tracing middleware do.
func stamp(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), stampKey{}, "ada")))
	})
}

// seen is what a request-scoped constructor read off the request it got.
type seen struct{ id, stamp any }

type profile struct{ seen *seen }

func (p *profile) Show(w http.ResponseWriter, _ *http.Request) {
	fmt.Fprint(w, p.seen.id, " ", p.seen.stamp)
}

// requestApp wires a Scoped constructor that reads the path value and the
// stamp off its *http.Request.
func requestApp(t *testing.T) *di.Scope {
	t.Helper()
	app := di.Test(t)
	app.Wire[*seen](func(r *http.Request) *seen {
		return &seen{id: r.PathValue("id"), stamp: r.Context().Value(stampKey{})}
	}).Scoped()
	app.Wire[*profile](func(s *seen) *profile { return &profile{s} }).Scoped()
	return app
}

// Middleware between the request scope and the mux hands on copies of the
// request, and the mux writes path values into the copy it is given: Handle
// points the scope at the request it serves. (pre-1.0 review)
func TestHandleBuildsFromTheRequestItServes(t *testing.T) {
	app := requestApp(t)
	mux := http.NewServeMux()
	mux.Handle("GET /users/{id}", dihttp.Handle((*profile).Show))
	rec := httptest.NewRecorder()
	dihttp.NewMiddleware(app)(stamp(mux)).ServeHTTP(rec, httptest.NewRequest("GET", "/users/42", nil))
	if got := rec.Body.String(); got != "42 ada" {
		t.Errorf("the constructor read %q, want the path value and the stamp: \"42 ada\"", got)
	}
}

// The request scope declares its *http.Request, so Validate run there checks
// everything and lists nothing as unchecked. It passed before the change too,
// when the request was a Value; it pins the declared registration that
// replaced it. (pre-1.0 review)
func TestRequestScopeDeclaresItsRequest(t *testing.T) {
	app := requestApp(t)
	var v di.Validation
	h := dihttp.NewMiddleware(app)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		req, _ := di.FromContext(r.Context())
		v = req.Validate()
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if v.Err() != nil || len(v.Unchecked) != 0 || len(v.Owed) != 0 {
		t.Errorf("a request scope validated to %+v, want nothing to report", v)
	}
}

// A request resolved in the scope before Handle runs is the one the scope
// keeps: a key serves one value per scope. It passed before the change too;
// it pins the documented limit. (pre-1.0 review)
func TestHandleKeepsARequestResolvedBeforeIt(t *testing.T) {
	app := requestApp(t)
	mux := http.NewServeMux()
	mux.Handle("GET /users/{id}", dihttp.Handle((*profile).Show))
	early := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, _ := di.FromContext(r.Context())
			req.Get[*seen]()
			next.ServeHTTP(w, r)
		})
	}
	rec := httptest.NewRecorder()
	dihttp.NewMiddleware(app)(early(stamp(mux))).ServeHTTP(rec, httptest.NewRequest("GET", "/users/42", nil))
	if got := rec.Body.String(); got != " <nil>" {
		t.Errorf("the constructor read %q, want the request the middleware was given: \" <nil>\"", got)
	}
}
