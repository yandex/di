package di_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.yandex/di"
)

func TestContextConstructorsRejectBadSignatures(t *testing.T) {
	mustPanic(t, "ProvideContext", func() { di.New().ProvideContext[int](nil) })
	for _, ctor := range []any{
		func() int { return 0 },
		func(any) int { return 0 },
		func(...context.Context) int { return 0 },
	} {
		mustPanic(t, "must take context.Context", func() { di.New().WireContext[int](ctor) })
	}
	mustPanic(t, "matches no", func() {
		di.New().WireContext[int](func(context.Context) int { return 0 }).Needs(di.Optional[context.Context]())
	})
}

func TestWireContextDeclaresOnlyDependencies(t *testing.T) {
	s := di.New()
	s.Value(3).Group()
	s.Value(5).Group()
	s.WireContext[vI](func(ctx context.Context, opt *rA, ns ...int) (*vT, error) {
		if ctx != s.Context() || opt != nil || !slices.Equal(ns, []int{3, 5}) {
			t.Errorf("constructor got %v, %v, %v", ctx, opt, ns)
		}
		return &vT{n: len(ns)}, nil
	}).Needs(di.Optional[*rA](), di.AllOf[int]())

	if v := s.Validate(); v.Err() != nil || len(v.Unchecked) != 0 {
		t.Fatalf("Validate = %+v", v)
	}
	for _, out := range []string{s.Explain[vI](), s.Modules()} {
		if strings.Contains(out, "context.Context") || !strings.Contains(out, "int") {
			t.Errorf("declared graph: %s", out)
		}
	}
	if got := s.Get[vI]().(*vT).n; got != 2 {
		t.Fatalf("group length = %d", got)
	}
}

func TestWireContextLeavesOtherContextsAsKeys(t *testing.T) {
	s := di.Test(t)
	key := context.WithoutCancel(t.Context())
	s.WireContext[int](func(build, dep context.Context) int {
		if build != t.Context() || dep != key {
			t.Error("initialization context and registered context not kept separate")
		}
		return 1
	})
	s.Wire[bool](func(dep context.Context) bool { return dep != t.Context() })
	if !errors.Is(s.Validate().Err(), di.ErrNotProvided) {
		t.Fatal("the ordinary context.Context key must be provided")
	}
	s.Value[context.Context](key)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.Get[int]() != 1 || !s.Get[bool]() {
		t.Error("Wire or WireContext ignored the context key")
	}
}

func TestRunSharesOneStartupDeadline(t *testing.T) {
	s := di.New()
	var deadline time.Time
	var steps []string
	check := func(ctx context.Context, step string) {
		steps = append(steps, step)
		d, ok := ctx.Deadline()
		if deadline.IsZero() {
			deadline = d
		}
		if !ok || !d.Equal(deadline) {
			t.Errorf("%s deadline = %v, want %v", step, d, deadline)
		}
	}
	s.WireContext[int](func(ctx context.Context) int {
		check(ctx, "dependency")
		return 1
	}).Scoped().OnStart(func(ctx context.Context, _ int) error {
		check(ctx, "start dependency")
		return nil
	})
	s.Wire[string](func(int) string { return "ready" }).Scoped()
	s.ProvideContext(func(ctx context.Context, sc *di.Scope) bool {
		check(ctx, "eager")
		if sc.Context() != t.Context() {
			t.Error("startup changed Scope.Context")
		}
		return sc.Child("inherited").Get[string]() == "ready"
	}).Group().Eager().OnStart(func(ctx context.Context, _ bool) error {
		check(ctx, "start eager")
		s.Shutdown(nil)
		return nil
	})

	if err := s.Run(t.Context(), di.StartTimeout(time.Hour)); err != nil {
		t.Fatal(err)
	}
	want := []string{"eager", "dependency", "start dependency", "start eager"}
	if !slices.Equal(steps, want) {
		t.Errorf("steps = %v, want %v", steps, want)
	}
}

func TestStartupContextDoesNotEscape(t *testing.T) {
	s := di.New()
	var kept *di.Scope
	var phase context.Context
	s.ProvideContext(func(ctx context.Context, sc *di.Scope) *rA {
		kept, phase = sc, ctx
		return &rA{}
	}).Eager().OnStart(func(ctx context.Context, _ *rA) error {
		// A plain resolution coinciding with startup is not startup work.
		_, err := s.Resolve[*rB]()
		return err
	})
	s.WireContext[*rB](func(ctx context.Context) *rB {
		if ctx != t.Context() {
			t.Error("unrelated build inherited startup")
		}
		return &rB{}
	}).OnStart(func(ctx context.Context, _ *rB) error {
		if _, ok := ctx.Deadline(); ok {
			t.Error("unrelated start inherited startup")
		}
		return nil
	})
	s.ProvideContext(func(ctx context.Context, _ *di.Scope) *rC {
		if ctx != t.Context() {
			t.Error("a kept scope retained the startup context")
		}
		return &rC{}
	})

	done := make(chan error, 1)
	go func() { done <- s.Run(t.Context()) }()
	select {
	case <-s.Ready():
	case err := <-done:
		t.Fatalf("Run returned before Ready: %v", err)
	}
	<-phase.Done()
	kept.Get[*rC]()
	s.Shutdown(nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStartupContextFollowsTheHolder(t *testing.T) {
	root := di.Test(t)
	root.WireContext[*rA](func(ctx context.Context) *rA {
		if ctx != t.Context() {
			t.Error("child startup set the budget for a parent singleton")
		}
		return &rA{}
	}).OnStart(func(ctx context.Context, _ *rA) error {
		if _, ok := ctx.Deadline(); ok {
			t.Error("parent hook inherited child deadline")
		}
		return nil
	})
	root.WireContext[*rB](func(ctx context.Context, _ *rA) *rB {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("scoped dependency lost its holder's deadline")
		}
		return &rB{}
	}).Scoped()
	if err := root.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	child := root.Child("child")
	child.Wire[bool](func(*rB) bool { return true }).Eager().OnStart(func(context.Context, bool) error {
		child.Shutdown(nil)
		return nil
	})
	if err := child.Run(t.Context(), di.StartTimeout(time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// Start cannot roll back a dependency while a shared constructor still uses it.
func TestStartupDeadlineWaitsForSharedBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := di.New()
		release, stopped := make(chan struct{}), make(chan struct{})
		s.Value("db").OnStop(func(context.Context, string) error { close(stopped); return nil })
		s.Wire[int](func(string) int { <-release; return 1 }).Eager()
		go func() {
			if _, err := s.Resolve[int](); err != nil && !errors.Is(err, di.ErrStopped) {
				t.Errorf("Resolve = %v", err)
			}
		}()
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := make(chan error, 1)
		go func() { started <- s.Start(ctx) }()
		<-ctx.Done()
		synctest.Wait()
		if isClosed(stopped) {
			t.Error("rollback closed the database while the constructor was using it")
		}
		close(release)
		if err := <-started; !errors.Is(err, context.DeadlineExceeded) || !isClosed(stopped) {
			t.Fatalf("Start = %v, database stopped = %v", err, isClosed(stopped))
		}
	})
}

func TestStartupDeadlineBetweenConstructors(t *testing.T) {
	for _, step := range []string{"sibling", "dependent", "lookup"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := di.New()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				s.WireContext[int](func(ctx context.Context) int { <-ctx.Done(); return 1 })
				s.Provide(func(*di.Scope) string { t.Error("built sibling after deadline"); return "" })
				switch step {
				case "sibling":
					s.Wire[bool](func(int, string) bool { return true }).Eager()
				case "dependent":
					s.WireContext[bool](func(context.Context, int) bool {
						t.Error("called dependent after deadline")
						return true
					}).Eager()
				case "lookup":
					s.ProvideContext(func(ctx context.Context, sc *di.Scope) bool {
						<-ctx.Done()
						return sc.Get[string]() != ""
					}).Eager()
				}
				if err := s.Start(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Start = %v", err)
				}
			})
		})
	}
}

// A startup can reach a child's dependency before the normal start walk.
func TestStartupDeadlineBetweenNestedStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := di.New()
		var stopped bool
		s.Provide(func(*di.Scope) string { return "child" }).Scoped().
			OnStart(func(ctx context.Context, _ string) error { <-ctx.Done(); return nil }).
			OnStop(func(context.Context, string) error { stopped = true; return nil })
		s.Provide(func(sc *di.Scope) bool { return sc.Child("child").Get[string]() != "" }).Eager().
			OnStart(func(context.Context, bool) error { t.Error("started dependent after deadline"); return nil }).
			Go(func(context.Context, bool) error { t.Error("launched worker after deadline"); return nil })
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := s.Start(ctx); !errors.Is(err, context.DeadlineExceeded) || !stopped {
			t.Fatalf("Start = %v, child stopped = %v", err, stopped)
		}
	})
}
