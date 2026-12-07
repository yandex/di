package di_test

// Branches the rest of the suite reaches by luck or not at all, each pinned
// by one test through the exported API. edges_internal_test.go has the ones
// only an unexported call reaches.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.yandex/di"
)

type (
	edgeA       struct{}
	edgeB       struct{}
	edgeMember  struct{}
	edgeNeeder  struct{}
	edgeMissing struct{}
)

// Binding.Owner is the scope a binding was registered through, and so is the
// deprecated Binding.Scope it replaces.
func TestBindingOwner(t *testing.T) {
	app := di.New()
	b := app.Value(&edgeA{})
	if b.Owner() != app {
		t.Errorf("Owner() = %p, want %p", b.Owner(), app)
	}
	if b.Scope() != app { //nolint:staticcheck // the deprecated accessor still answers
		t.Errorf("Scope() = %p, want %p", b.Scope(), app)
	}
}

// A zero Need names itself, since a message may print one.
func TestZeroNeedString(t *testing.T) {
	if got := fmt.Sprint(di.Need{}); got != "the zero Need" {
		t.Errorf("got %q", got)
	}
}

// Modules names an unnamed key type as reflect does.
func TestModulesNamesAnUnnamedKey(t *testing.T) {
	app := di.New()
	app.Value(map[string]int{"a": 1})
	if got := app.Modules(); !strings.Contains(got, "map[string]int") {
		t.Errorf("Modules lists the map key:\n%s", got)
	}
}

// A start hook that resolves through its constructor's kept Scope is in
// flight, so a failure there is a wiring failure, and the start reports its
// cause rather than a panic.
func TestStartHookReportsANestedWiringFailure(t *testing.T) {
	app := di.New()
	if err := app.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	var kept *di.Scope
	app.Provide(func(sc *di.Scope) *edgeA { kept = sc; return &edgeA{} }).
		OnStart(func(context.Context, *edgeA) error { kept.Get[*edgeMissing](); return nil })
	_, err := app.Resolve[*edgeA]()
	if !errors.Is(err, di.ErrNotProvided) || strings.Contains(err.Error(), "panic") {
		t.Fatalf("got %v, want the missing dependency as the cause", err)
	}
	if err := app.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A goroutine a constructor started resolves under that constructor's node,
// and keeps resolving after the constructor returned: the path walk stops at
// the finished node rather than calling what is above it a cycle. The
// channels fix the order, so the test is the same on every run.
func TestResolutionUnderAFinishedConstructor(t *testing.T) {
	app := di.New()
	entered, returned := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	app.Provide(func(sc *di.Scope) *edgeA {
		go func() { _, err := sc.Resolve[*edgeB](); result <- err }()
		<-entered
		return &edgeA{}
	})
	app.Provide(func(sc *di.Scope) *edgeB {
		close(entered)
		<-returned
		sc.Get[*edgeMember]()
		return &edgeB{}
	})
	app.Value(&edgeMember{})
	app.Get[*edgeA]()
	close(returned)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

// A group parameter declared in a scope above a member does not declare that
// member: a build in the declaring scope would not read it.
func TestExplainGroupMemberBelowTheDeclaringScope(t *testing.T) {
	root := di.New()
	root.Wire[*edgeNeeder](func([]*edgeMember) *edgeNeeder { return &edgeNeeder{} }).
		Needs(di.AllOf[*edgeMember]())
	child := root.Child("child")
	child.Wire[*edgeMember](func() *edgeMember { return &edgeMember{} }).Group()
	if got := child.Explain[*edgeMember](); strings.Contains(got, "declared by") {
		t.Errorf("the root's need is reported as declaring the child's member:\n%s", got)
	}
}

type (
	edgeTop   struct{}
	edgeLeft  struct{}
	edgeRight struct{}
	edgeBase  struct{}
)

// Explain of an unbuilt service draws a built dependency that two declared
// branches share once, and points the second branch at it.
func TestExplainDeclaredBranchesShareABuiltDependency(t *testing.T) {
	app := di.New()
	app.Wire[*edgeTop](func(*edgeLeft, *edgeRight) *edgeTop { return &edgeTop{} })
	app.Wire[*edgeLeft](func(*edgeBase) *edgeLeft { return &edgeLeft{} })
	app.Wire[*edgeRight](func(*edgeBase) *edgeRight { return &edgeRight{} })
	app.Wire[*edgeBase](func() *edgeBase { return &edgeBase{} })
	_ = app.Get[*edgeBase]()
	got := app.Explain[*edgeTop]()
	if strings.Count(got, "edgeBase") != 2 || !strings.Contains(got, "edgeBase: see above") {
		t.Errorf("want *edgeBase drawn once and then seen above:\n%s", got)
	}
}

// Explain names a service whose start step is running as starting.
func TestExplainNamesAServiceStarting(t *testing.T) {
	app := di.New()
	entered, release := make(chan struct{}), make(chan struct{})
	app.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).Eager().
		OnStart(func(context.Context, *edgeA) error { close(entered); <-release; return nil })
	started := make(chan error, 1)
	go func() { started <- app.Start(t.Context()) }()
	<-entered
	got := app.Explain[*edgeA]()
	close(release)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "edgeA: singleton in root, eager, starting (") {
		t.Errorf("want *edgeA starting:\n%s", got)
	}
	if err := app.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A Stop whose context ends while a start step it must drain after is still
// running reports that, rather than waiting for the hook.
func TestDrainGivesUpOnAStartStillRunning(t *testing.T) {
	app := di.New()
	entered, release := make(chan struct{}), make(chan struct{})
	app.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).Eager().
		OnStart(func(context.Context, *edgeA) error { close(entered); <-release; return nil }).
		OnDrain(func(context.Context, *edgeA) error { return nil })
	started := make(chan error, 1)
	go func() { started <- app.Start(t.Context()) }()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := app.Stop(ctx)
	close(release)
	if err := <-started; !errors.Is(err, di.ErrStopped) {
		t.Errorf("Start of a scope stopped mid-start = %v, want ErrStopped", err)
	}
	if !errors.Is(err, context.Canceled) || !strings.Contains(fmt.Sprint(err), "edgeA: OnStart did not return") {
		t.Errorf("got %v", err)
	}
}

// A service whose start step failed owes no drain: the rollback's sweep marks
// it drained without running the hook.
func TestDrainSkipsAFailedStart(t *testing.T) {
	app := di.New()
	errStart := errors.New("start failed")
	drained := false
	app.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).Eager().
		OnStart(func(context.Context, *edgeA) error { return errStart }).
		OnDrain(func(context.Context, *edgeA) error { drained = true; return nil })
	if err := app.Start(t.Context()); !errors.Is(err, errStart) {
		t.Fatalf("got %v", err)
	}
	if drained {
		t.Error("OnDrain ran for a service whose start failed")
	}
}

// A Stop whose context ends while another Stop of a child is draining it
// reports both waits it gave up: on the child's drain phase, and on the
// child's stop.
func TestStopGivesUpOnAChildAnotherStopOwns(t *testing.T) {
	app := di.New()
	child := app.Child("child")
	entered, release := make(chan struct{}), make(chan struct{})
	child.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).
		OnDrain(func(context.Context, *edgeA) error { close(entered); <-release; return nil })
	_ = child.Get[*edgeA]()
	childStopped := make(chan error, 1)
	go func() { childStopped <- child.Stop(t.Context()) }()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := app.Stop(ctx)
	close(release)
	if err := <-childStopped; err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"waiting for scope child to drain", "waiting for scope child to stop"} {
		if !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("want %q in %v", want, err)
		}
	}
}

// A Wrap built in a grandchild leaves the route alone above a scope that has
// already recorded it, by resolving the key itself.
func TestWrapRouteStopsAtTheRecordAboveIt(t *testing.T) {
	app := di.New()
	app.Value(&edgeA{})
	child := app.Child("child")
	inner := child.Get[*edgeA]()
	grandchild := child.Child("grandchild")
	grandchild.Wrap[*edgeA](func(a *edgeA) *edgeA { return a })
	if got := grandchild.Get[*edgeA](); got != inner {
		t.Errorf("the wrapper returned %p, want the parent's %p", got, inner)
	}
}

// A child's Stop that lost its drain phase to the root's sweep reads its
// drain generation and waits; a build announced in the child meanwhile fails
// its seal, so it sweeps the child again and meets the root's next pass on
// the late service. Whichever reaches the drain hook second waits for the
// first, and the hook runs once. synctest steps both Stops: Wait returns once
// every goroutine is blocked on a channel.
func TestChildResweepMeetsTheRootsDrain(t *testing.T) {
	for _, patient := range []bool{true, false} {
		t.Run(fmt.Sprintf("patient=%v", patient), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				app := di.New()
				child := app.Child("child")
				first, late := make(chan struct{}), make(chan struct{})
				var drains atomic.Int32
				child.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).
					OnDrain(func(context.Context, *edgeA) error { <-first; return nil })
				child.Provide(func(*di.Scope) *edgeB { return &edgeB{} }).
					OnDrain(func(context.Context, *edgeB) error { drains.Add(1); <-late; return nil })
				_ = child.Get[*edgeA]()

				// The waiting Stop runs out of time when not patient, and
				// fake time only moves once every goroutine is blocked.
				ctx := t.Context()
				if !patient {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, time.Minute)
					defer cancel()
				}
				rootStopped, childStopped := make(chan error, 1), make(chan error, 1)
				go func() { rootStopped <- app.Stop(ctx) }()
				synctest.Wait() // the root's sweep owns the child's phase, inside *edgeA's hook
				go func() { childStopped <- child.Stop(ctx) }()
				synctest.Wait() // the child's Stop read its generation and waits for the phase
				_ = child.Get[*edgeB]()
				close(first)
				synctest.Wait() // one sweep is inside *edgeB's hook, the other waits for it

				if patient {
					close(late)
					for _, err := range []error{<-rootStopped, <-childStopped} {
						if err != nil {
							t.Error(err)
						}
					}
				} else {
					// The waiter gives up when its deadline passes, while the
					// hook is still running; then the hook is let go.
					var err error
					rest := rootStopped
					select {
					case err = <-rootStopped:
						rest = childStopped
					case err = <-childStopped:
					}
					close(late)
					t.Logf("the Stop that ran the hook: %v", <-rest)
					if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(fmt.Sprint(err), "edgeB: another Stop did not finish OnDrain") {
						t.Errorf("the Stop that waited reported %v", err)
					}
				}
				if n := drains.Load(); n != 1 {
					t.Errorf("*edgeB's drain hook ran %d times, want 1", n)
				}
			})
		})
	}
}

// A build finishing in a child whose own Stop has not begun, while the root
// is already stopped, is undone under the root's Stop context: the root
// stops its children in order, and the first holds it in an OnStop hook.
func TestLateBuildUnderAStoppedRootUsesTheRootsStop(t *testing.T) {
	app := di.New()
	first, second := app.Child("first"), app.Child("second")
	stopping, releaseStop := make(chan struct{}), make(chan struct{})
	first.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).
		OnStop(func(context.Context, *edgeA) error { close(stopping); <-releaseStop; return nil })
	_ = first.Get[*edgeA]()
	building, releaseBuild := make(chan struct{}), make(chan struct{})
	second.Provide(func(*di.Scope) *edgeB { close(building); <-releaseBuild; return &edgeB{} })

	resolved := make(chan error, 1)
	go func() { _, err := second.Resolve[*edgeB](); resolved <- err }()
	<-building
	stopped := make(chan error, 1)
	go func() { stopped <- app.Stop(t.Context()) }()
	<-stopping // the root is stopped; the second child's Stop has not begun

	close(releaseBuild)
	if err := <-resolved; !errors.Is(err, di.ErrStopped) {
		t.Errorf("Resolve = %v, want ErrStopped", err)
	}
	close(releaseStop)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// An Override that replaces a child's wrapper drops the wrapper's mark as it
// commits, so the child's teardown finds nothing to drop, and the root's
// registration can be overridden again once the child is gone.
func TestTeardownOfAWrapperAnOverrideReplaced(t *testing.T) {
	app := di.New()
	app.Value(&edgeA{})
	child := app.Child("child")
	child.Wrap[*edgeA](func(a *edgeA) *edgeA { return a })
	_ = child.Validate() // commits the wrapper
	child.Value(&edgeA{}).Override()
	_ = child.Validate() // commits the Override over it
	if err := child.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	app.Value(&edgeA{}).Override()
	if err := app.Validate().Err(); err != nil {
		t.Fatal(err)
	}
}

// A Stop whose sweep reaches a service still in its start step waits for the
// step, then drains the service it started.
func TestDrainWaitsOutAStartStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := di.New()
		release := make(chan struct{})
		var drained atomic.Bool
		app.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).Eager().
			OnStart(func(context.Context, *edgeA) error { <-release; return nil }).
			OnDrain(func(context.Context, *edgeA) error { drained.Store(true); return nil })
		started, stopped := make(chan error, 1), make(chan error, 1)
		go func() { started <- app.Start(t.Context()) }()
		synctest.Wait() // Start is inside OnStart
		go func() { stopped <- app.Stop(t.Context()) }()
		synctest.Wait() // Stop's sweep waits for the start step
		close(release)
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		t.Logf("Start, stopped as it finished: %v", <-started)
		if !drained.Load() {
			t.Error("the started service was not drained")
		}
	})
}

// A start phase whose deadline passes during one step ends before the next,
// whether the step is an eager build or a start hook.
func TestStartDeadlineEndsTheStartBetweenSteps(t *testing.T) {
	for _, inHook := range []bool{false, true} {
		t.Run(map[bool]string{false: "build", true: "hook"}[inHook], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var ran []string
				slow := func() { time.Sleep(40 * time.Millisecond) } // past the deadline, on the bubble's clock
				s := di.New()
				a := s.Provide(func(*di.Scope) *edgeA {
					if !inHook {
						slow()
					}
					return &edgeA{}
				}).Eager()
				if inHook {
					a.OnStart(func(context.Context, *edgeA) error { slow(); return nil })
				}
				s.Provide(func(*di.Scope) *edgeB { ran = append(ran, "build"); return &edgeB{} }).Eager().
					OnStart(func(context.Context, *edgeB) error { ran = append(ran, "start"); return nil })
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
				defer cancel()
				if err := s.Start(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Start = %v, want DeadlineExceeded", err)
				}
				want := map[bool]string{false: "", true: "build"}[inHook]
				if got := strings.Join(ran, ","); got != want {
					t.Errorf("the next step ran past the deadline: %q, want %q", got, want)
				}
			})
		})
	}
}

// A service built after Start whose start step outlasts a Stop is refused:
// the resolution that started it returns ErrStopped once the step ends.
func TestLateStartOutlastingAStopIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		s := di.New()
		s.Provide(func(*di.Scope) *edgeA { return &edgeA{} }).
			OnStart(func(context.Context, *edgeA) error { <-release; return nil })
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		resolved, stopped := make(chan error, 1), make(chan error, 1)
		go func() { _, err := s.Resolve[*edgeA](); resolved <- err }()
		synctest.Wait() // the resolution is inside OnStart
		go func() { stopped <- s.Stop(t.Context()) }()
		synctest.Wait() // Stop has sealed the scope and waits for the start step
		close(release)
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		if err := <-resolved; !errors.Is(err, di.ErrStopped) {
			t.Errorf("Resolve = %v, want ErrStopped", err)
		}
	})
}
