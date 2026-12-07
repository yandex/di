package di_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.yandex/di"
	"golang.yandex/di/dihttp"
)

func kinds(evs []di.Event) string {
	var out []string
	for _, ev := range evs {
		k := string(ev.Kind)
		if ev.Err != nil {
			k += "!"
		}
		out = append(out, k)
	}
	return strings.Join(out, ",")
}

func TestObserveSeesWholeLifecycle(t *testing.T) {
	var evs []di.Event
	s := di.New()
	s.Observe(func(ev di.Event) { evs = append(evs, ev) })
	s.Provide(func(*di.Scope) *DB { return &DB{} }).Eager().
		OnStart(func(context.Context, *DB) error { return nil }).
		OnStop(func(context.Context, *DB) error { return errors.New("close failed") })

	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.Shutdown(nil)
	_ = s.Stop(t.Context())

	if got := kinds(evs); got != "build,start,shutdown,stop!" {
		t.Fatalf("got %q", got)
	}
	if evs[0].Service != "*golang.yandex/di_test.DB" || evs[0].Scope != "root" || !strings.Contains(evs[0].Site, "observe_test.go") {
		t.Fatalf("build event %+v", evs[0])
	}
}

// Observe replaces the scope's observer list whole, so that emit can read it
// without a lock. A second observer on one scope must keep the first.
func TestObserveTwiceOnOneScopeKeepsBoth(t *testing.T) {
	var first, second int
	s := di.New()
	s.Observe(func(di.Event) { first++ })
	s.Observe(func(di.Event) { second++ })
	s.Provide(func(*di.Scope) *DB { return &DB{} })
	s.Get[*DB]()
	if first != 1 || second != 1 {
		t.Fatalf("the observers saw %d and %d build events, want 1 each", first, second)
	}
}

func TestObserveOnRootSeesChildAndMiddlewareStopErrors(t *testing.T) {
	var evs []di.Event
	closeFailed := errors.New("close failed")
	app := di.New()
	app.Observe(func(ev di.Event) { evs = append(evs, ev) })
	app.Provide(func(s *di.Scope) *User { return &User{} }).Scoped().
		OnStop(func(context.Context, *User) error { return closeFailed })

	h := dihttp.NewMiddleware(app)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := di.FromContext(r.Context())
		req.Get[*User]()
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	if got := kinds(evs); got != "build,stop!" {
		t.Fatalf("got %q", got)
	}
	if evs[1].Scope != "request" || !errors.Is(evs[1].Err, closeFailed) {
		t.Fatalf("middleware stop error not surfaced: %+v", evs[1])
	}
}

// A build that completes after Stop took its snapshot must be rejected with
// ErrStopped and never handed out. Whether its OnStop runs follows the same
// pairing rule as a rollback: a declared OnStart that never ran means the
// OnStop is not owed, while an unpaired OnStop is a destructor and runs.
func TestBuildRacingStopIsUndone(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withStart bool
		wantStops int
	}{
		{"paired OnStart is not owed a stop", true, 0},
		{"unpaired OnStop is a destructor", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			building := make(chan struct{})
			release := make(chan struct{})
			stops := 0
			s := di.New()
			b := s.Provide(func(*di.Scope) *DB { close(building); <-release; return &DB{} })
			if tc.withStart {
				b = b.OnStart(func(context.Context, *DB) error { return nil })
			}
			b.OnStop(func(context.Context, *DB) error { stops++; return nil })
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}

			result := make(chan error, 1)
			go func() { _, err := s.Resolve[*DB](); result <- err }()
			<-building
			if err := s.Stop(t.Context()); err != nil { // snapshot is empty: nothing to stop yet
				t.Fatal(err)
			}
			close(release)

			if err := <-result; !errors.Is(err, di.ErrStopped) {
				t.Fatalf("got %v", err)
			}
			if stops != tc.wantStops {
				t.Fatalf("stops = %d, want %d", stops, tc.wantStops)
			}
		})
	}
}

// dbHandle is a named type whose underlying type is a pointer: a second key
// for a *DB, as a second server is registered under one.
type dbHandle *DB

// Event.Package is the import path of the type Service names, which is what
// lets an observer shorten or group by it without parsing Service. Two cases
// are worth pinning: a pointer type is unnamed, so its own PkgPath is empty
// and the path has to come from what it points at; and a named pointer type
// has a name and a path of its own, which is what tells it from the pointer.
func TestEventPackage(t *testing.T) {
	var evs []di.Event
	s := di.New()
	s.Observe(func(ev di.Event) { evs = append(evs, ev) })
	s.Value(&DB{})                  // *di_test.DB, a pointer to a named type
	s.Value(dbHandle(&DB{}))        // di_test.dbHandle, named itself
	s.Value(map[string]int{"a": 1}) // unnamed: no path to report
	s.Get[*DB]()
	s.Get[dbHandle]()
	s.Get[map[string]int]()
	s.Shutdown(nil) // names no service, so no package either

	const pkg = "golang.yandex/di_test"
	want := map[string]string{
		"*" + pkg + ".DB": pkg,
		pkg + ".dbHandle": pkg,
		"map[string]int":  "",
		"":                "",
	}
	got := map[string]string{}
	for _, ev := range evs {
		got[ev.Service] = ev.Package
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for service, pkgPath := range want {
		if got[service] != pkgPath {
			t.Errorf("%q: package %q, want %q", service, got[service], pkgPath)
		}
	}
}

// An observer is user code: one that panics on a stop event must not leave
// the scope's Stop unsettled. (pre-1.0 review)
func TestPanickingObserverDoesNotWedgeStop(t *testing.T) {
	s := di.New()
	s.Value(&DB{}).OnStop(func(context.Context, *DB) error { return nil })
	s.Get[*DB]()
	s.Observe(func(e di.Event) {
		if e.Kind == di.EventStop {
			panic("observer bug")
		}
	})
	if err := s.Stop(t.Context()); err != nil {
		t.Fatalf("first Stop: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
}

// One that panics on a start event must not strand the start step.
// (pre-1.0 review)
func TestPanickingObserverDoesNotStrandAStart(t *testing.T) {
	s := di.New()
	s.Value(&DB{}).Eager().OnStart(func(context.Context, *DB) error { return nil })
	s.Observe(func(e di.Event) {
		if e.Kind == di.EventStart {
			panic("observer bug")
		}
	})
	if err := s.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// One that panics on a build event must not leave a value served that is
// never started or stopped. (pre-1.0 review)
func TestPanickingObserverDoesNotCorruptABuild(t *testing.T) {
	var starts, stops atomic.Int32
	s := di.New()
	s.Provide(func(*di.Scope) *DB { return &DB{} }).
		OnStart(func(context.Context, *DB) error { starts.Add(1); return nil }).
		OnStop(func(context.Context, *DB) error { stops.Add(1); return nil })
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.Observe(func(e di.Event) {
		if e.Kind == di.EventBuild {
			panic("observer bug")
		}
	})
	if _, err := s.Resolve[*DB](); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 1 || stops.Load() != 1 {
		t.Fatalf("starts %d, stops %d; want 1 and 1", starts.Load(), stops.Load())
	}
}

// An observer may resolve from the container, the service whose event it is
// handed included: events are emitted once the step has settled.
// (pre-1.0 review)
func TestObserverMayResolve(t *testing.T) {
	type metrics struct{ n atomic.Int32 }
	s := di.New()
	s.Provide(func(*di.Scope) *metrics { return &metrics{} }).
		OnStart(func(context.Context, *metrics) error { return nil })
	s.Provide(func(*di.Scope) *DB { return &DB{} }).
		OnStart(func(context.Context, *DB) error { return nil })
	s.Observe(func(di.Event) {
		if m, err := s.Resolve[*metrics](); err == nil {
			m.n.Add(1)
		}
	})
	done := make(chan error, 1)
	go func() {
		if err := s.Start(t.Context()); err != nil {
			done <- err
			return
		}
		_, err := s.Resolve[*DB]()
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an observer resolving from the container deadlocked")
	}
	m := s.Get[*metrics]()
	if got := m.n.Load(); got != 4 { // the build and start of each
		t.Fatalf("observer counted %d events, want 4", got)
	}
}
