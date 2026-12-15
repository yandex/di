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

// A hook reaches B through C before the start walk reaches either of them.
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
	s.ProvideContext(func(ctx context.Context, sc *di.Scope) *rA {
		check(ctx, "A")
		if sc.Context() != t.Context() {
			t.Error("startup changed Scope.Context")
		}
		return &rA{}
	}).Group().Eager().OnStart(func(ctx context.Context, _ *rA) error {
		check(ctx, "start A")
		_, err := s.ResolveContext[*rD](ctx)
		s.Shutdown(nil)
		return err
	})
	s.WireContext[*rB](func(ctx context.Context) *rB {
		check(ctx, "B")
		return &rB{}
	}).OnStart(func(ctx context.Context, _ *rB) error {
		check(ctx, "start B")
		return nil
	})
	s.Wire[*rC](func(*rB) *rC { return &rC{} }).Eager().OnStart(func(ctx context.Context, _ *rC) error {
		check(ctx, "start C")
		return nil
	})
	s.ProvideContext(func(ctx context.Context, sc *di.Scope) *rD {
		check(ctx, "D")
		sc.Get[*rC]()
		return &rD{}
	}).OnStart(func(ctx context.Context, _ *rD) error {
		check(ctx, "start D")
		_, err := s.ResolveContext[int](ctx)
		return err
	})
	s.WireContext[int](func(ctx context.Context) int {
		check(ctx, "nested")
		return 1
	})
	if err := s.Run(t.Context(), di.StartTimeout(time.Hour)); err != nil {
		t.Fatal(err)
	}
	want := []string{"A", "B", "start A", "D", "start B", "start C", "start D", "nested"}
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
	s.WireContext[*rD](func(ctx context.Context) *rD {
		if ctx != t.Context() {
			t.Error("an old context revived a finished startup")
		}
		return &rD{}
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
	if _, err := s.ResolveContext[*rD](context.WithoutCancel(phase)); err != nil {
		t.Error(err)
	}
	s.Shutdown(nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStartupWorkerDoesNotDriveStartup(t *testing.T) {
	s := di.New()
	built := make(chan error, 1)
	s.Value(true).Eager().Go(func(ctx context.Context, _ bool) error {
		_, err := s.ResolveContext[int](ctx)
		built <- err
		<-ctx.Done()
		return ctx.Err()
	})
	s.WireContext[int](func(ctx context.Context) int {
		if ctx != t.Context() {
			t.Error("worker passed the startup budget to a lazy constructor")
		}
		return 1
	})
	s.Value("last").Eager().OnStart(func(context.Context, string) error {
		err := <-built
		s.Shutdown(nil)
		return err
	})
	if err := s.Run(t.Context()); err != nil {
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
	child.Value(0).Eager().OnStart(func(ctx context.Context, _ int) error {
		_, err := child.ResolveContext[*rB](ctx)
		return err
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	if err := child.Start(ctx); err != nil {
		t.Fatal(err)
	}
}

// A child's deadline limits its wait even when it is first to ask for a
// parent's service. The parent finishes on its own context. (startup review, ce2a490)
func TestStartupDeadlineWhileInitializingParent(t *testing.T) {
	for _, step := range []string{"build", "start", "wait"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := di.New()
				child := root.Child("child")
				first, release := make(chan struct{}), make(chan struct{})
				root.Value("first").Eager().OnStart(func(context.Context, string) error {
					if step != "wait" {
						<-first
					}
					return nil
				})
				root.Provide(func(*di.Scope) int {
					if step == "build" {
						<-release
					}
					return 42
				}).OnStart(func(ctx context.Context, _ int) error {
					if step != "build" {
						<-release
					}
					return ctx.Err()
				})
				child.Wire[bool](func(int) bool { return true }).Eager()
				if step != "build" {
					child.Get[bool]() // record a dependency with a pending start
				}
				parentStart := make(chan error, 1)
				go func() { parentStart <- root.Start(t.Context()) }()
				synctest.Wait()

				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				started := make(chan error, 1)
				go func() { started <- child.Start(ctx) }()
				<-ctx.Done()
				synctest.Wait()
				if len(started) == 0 {
					t.Error("child startup still blocked on the parent")
				}
				close(release)
				if err := <-started; !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("child Start = %v", err)
				}
				close(first)
				if err := <-parentStart; err != nil {
					t.Fatal(err)
				}
				if n, err := root.Resolve[int](); err != nil || n != 42 {
					t.Errorf("parent = %v, %v", n, err)
				}
				if err := root.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// A startup wait ends on a deadline, not on a request to shut down.
func TestStartupWaitForSharedBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := di.New()
		release := make(chan struct{})
		s.Provide(func(*di.Scope) int { <-release; return 42 }).Eager()
		go s.Get[int]()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		started := make(chan error, 1)
		go func() { started <- s.Start(ctx) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-started:
			t.Fatalf("Start abandoned the build: %v", err)
		default:
		}
		close(release)
		if err := <-started; err != nil {
			t.Fatal(err)
		}
		if err := s.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

// Start can begin rollback without waiting for a hook another resolution
// claimed. Stop still waits for the hook. (startup review, ce2a490)
func TestStartupDeadlineStartsRollbackWhileAnotherHookRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := di.New()
		first, second, drained := make(chan struct{}), make(chan struct{}), make(chan struct{})
		s.Value(&rA{}).Eager().
			OnStart(func(context.Context, *rA) error { <-first; return nil }).
			OnDrain(func(context.Context, *rA) error { close(drained); return nil })
		s.Value(&rB{}).Eager().OnStart(func(context.Context, *rB) error { <-second; return nil })

		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := make(chan error, 1)
		go func() { started <- s.Start(ctx) }()
		synctest.Wait()
		go func() {
			if _, err := s.Resolve[*rB](); !errors.Is(err, di.ErrStopped) {
				t.Errorf("late hook: %v", err)
			}
		}()
		synctest.Wait()
		close(first)
		synctest.Wait()
		<-ctx.Done()
		synctest.Wait()
		if !isClosed(drained) || isClosed(s.Ready()) {
			t.Error("startup deadline did not begin rollback")
		}
		close(second)
		if err := <-started; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Start = %v", err)
		}
	})
}

func TestResolveContextFailureAndCycle(t *testing.T) {
	s := di.New()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ResolveContext[int](ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ResolveContext = %v", err)
	}
	s.ProvideContext(func(ctx context.Context, sc *di.Scope) int {
		return sc.Must(sc.ResolveContext[int](ctx))
	})
	if _, err := s.ResolveContext[int](t.Context()); !errors.Is(err, di.ErrCycle) {
		t.Fatalf("cycle = %v", err)
	}
	if _, err := s.Resolve[int](); !errors.Is(err, di.ErrCycle) {
		t.Fatalf("cached failure = %v", err)
	}
}

func TestResolveContextCancellationLeavesSharedWorkRunning(t *testing.T) {
	for _, step := range []string{"build", "start"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := di.New()
				release := make(chan struct{})
				var built, started int
				s.WireContext[int](func(ctx context.Context) (int, error) {
					built++
					if step == "build" {
						<-release
					}
					return 42, ctx.Err()
				}).OnStart(func(ctx context.Context, _ int) error {
					started++
					if step == "start" {
						<-release
					}
					return ctx.Err()
				})
				if err := s.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				// Both the first caller and a waiter leave before the work ends.
				for range 2 {
					ctx, cancel := context.WithCancel(t.Context())
					result := make(chan error, 1)
					go func() { _, err := s.ResolveContext[int](ctx); result <- err }()
					synctest.Wait()
					cancel()
					if err := <-result; !errors.Is(err, context.Canceled) {
						t.Errorf("cancelled %s: %v", step, err)
					}
				}
				go func() {
					synctest.Wait()
					close(release)
				}()
				if v, err := s.ResolveContext[int](t.Context()); err != nil || v != 42 || built != 1 || started != 1 {
					t.Fatalf("Resolve = %d, %v; built %d, started %d", v, err, built, started)
				}
				if err := s.Stop(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
