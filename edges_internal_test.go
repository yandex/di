package di

// Branches only an unexported call reaches; edges_test.go has the rest.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestWantKindString(t *testing.T) {
	for k, want := range map[wantKind]string{wantValue: "a dependency", wantOptional: "Optional", wantGroup: "AllOf"} {
		if got := k.String(); got != want {
			t.Errorf("%d: got %q, want %q", k, got, want)
		}
	}
}

func TestModuleNameOfNil(t *testing.T) {
	if got := moduleName(nil); got != "" {
		t.Errorf("got %q", got)
	}
}

// emptyJoin unwraps to no errors at all, which no stdlib error does.
type emptyJoin struct{}

func (emptyJoin) Error() string   { return "empty" }
func (emptyJoin) Unwrap() []error { return nil }

func TestOnlyCancellation(t *testing.T) {
	failure := errors.New("failure")
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"canceled", context.Canceled, true},
		{"wrapped", fmt.Errorf("worker: %w", context.Canceled), true},
		{"joined cancellations", errors.Join(context.Canceled, context.Canceled), true},
		{"deadline", context.DeadlineExceeded, false},
		{"failure", failure, false},
		{"joined with a failure", errors.Join(context.Canceled, failure), false},
		{"wrapped failure", fmt.Errorf("worker: %w", failure), false},
		{"empty join", emptyJoin{}, false},
	} {
		if got := onlyCancellation(c.err); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// An abort that escapes, as Get's does from a constructor's goroutine, crashes
// with its message rather than an address. (pre-1.0 review)
func TestEscapedAbortPrintsItsError(t *testing.T) {
	if os.Getenv("DI_ESCAPED_ABORT") == "1" {
		done := make(chan struct{})
		go func() { panic(abort{errors.New("di: *app.DB: not provided")}) }()
		<-done
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestEscapedAbortPrintsItsError$")
	cmd.Env = append(os.Environ(), "DI_ESCAPED_ABORT=1")
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "panic: di: *app.DB: not provided") {
		t.Fatalf("crash output:\n%s", out)
	}
}

type holdThing struct{}

// replacedBinding returns a binding of *holdThing that an Override has
// replaced since it was looked up, and the scope that registered both.
func replacedBinding(t *testing.T) (*Scope, *binding, *state) {
	t.Helper()
	s := New()
	s.Value(&holdThing{})
	b, owner := s.st.lookup(key{t: reflect.TypeFor[*holdThing]()})
	s.Value(&holdThing{}).Override()
	s.st.freeze()
	if owner.reg.Load().index[b.key] == b {
		t.Fatal("the Override did not replace the binding")
	}
	return s, b, owner
}

// A resolution holding a binding found by key gives up when an Override has
// replaced it: counted in, it sees another binding serving the key; locked
// out, it waits for the freeze to decide and sees the same.
func TestHoldRefusesAReplacedBinding(t *testing.T) {
	_, b, owner := replacedBinding(t)
	if b.hold(owner, true) {
		t.Error("hold of a replaced binding succeeded")
	}
	if !b.lockOut() {
		t.Fatal("lockOut failed with no resolution in flight")
	}
	if b.hold(owner, true) {
		t.Error("hold of a replaced, locked-out binding succeeded")
	}
	b.letIn()
	if n := b.resolving.Load(); n != 0 {
		t.Errorf("resolving = %d after both refusals, want 0", n)
	}
}

// resolveBy reports a binding an Override replaced after the lookup, building
// nothing, so the caller looks the key up again.
func TestResolveByReportsAReplacedBinding(t *testing.T) {
	s, b, owner := replacedBinding(t)
	if v, ok := s.enter().resolveBy(b, owner, true); ok || v != nil {
		t.Errorf("resolveBy = %v, %v; want nil, false", v, ok)
	}
	if b.used.Load() {
		t.Error("the replaced binding was marked used")
	}
}

// A Module declared in package main has no import path in its name, so
// nothing is cut; a function reflect makes has none either and stands in.
func TestModuleNameWithoutAnImportPath(t *testing.T) {
	m := reflect.MakeFunc(reflect.TypeFor[Module](), func([]reflect.Value) []reflect.Value { return nil }).Interface().(Module)
	full := runtime.FuncForPC(reflect.ValueOf(m).Pointer()).Name()
	if strings.Contains(full, "/") {
		t.Fatalf("%q has an import path, so it no longer stands in for a Module from package main", full)
	}
	if got := moduleName(m); got != full {
		t.Errorf("got %q, want %q", got, full)
	}
}

// A freeze that read hasPending before another freeze committed the batch
// finds nothing pending under the mutex and commits nothing.
func TestFreezeFindsTheBatchAlreadyCommitted(t *testing.T) {
	s := New()
	s.Value(&holdThing{})
	s.st.freeze()
	before := s.st.reg.Load()
	s.st.hasPending.Store(true) // as the losing freeze read it
	s.st.freeze()
	if s.st.reg.Load() != before {
		t.Error("a freeze with nothing pending committed a registry")
	}
}

// An Override is refused as resolved when one resolution of the key has
// finished while another still holds it, so the lockout fails.
func TestOverrideOfAKeyResolvedAndStillHeld(t *testing.T) {
	s := New()
	s.Value(&holdThing{})
	b, owner := s.st.lookup(key{t: reflect.TypeFor[*holdThing]()})
	if !b.hold(owner, true) {
		t.Fatal("hold failed with no freeze in flight")
	}
	defer b.resolving.Add(-1)
	b.used.Store(true)
	s.Value(&holdThing{}).Override()
	defer func() {
		if r := recover(); !strings.Contains(fmt.Sprint(r), "it has already been resolved") {
			t.Errorf("got %v", r)
		}
	}()
	s.st.freeze()
}

// claimStart leaves an instance whose start step has already run to whoever
// ran it.
func TestClaimStartRefusesAStartedInstance(t *testing.T) {
	s := New()
	s.Provide(func(*Scope) *holdThing { return &holdThing{} }).Eager().
		OnStart(func(context.Context, *holdThing) error { return nil })
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, owner := s.st.lookup(key{t: reflect.TypeFor[*holdThing]()})
	if b.single.claimStart(owner) {
		t.Error("claimed the start step of a started instance")
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
}
