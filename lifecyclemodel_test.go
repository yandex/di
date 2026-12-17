package di_test

// A model of the instance lifecycle, checked against the sequential machine.
//
// machine_test.go predicts nothing, because a model of the whole container
// could be wrong in the same way as the code, and property_test.go models
// registration alone. What happens to an instance once it exists is
// different: given that a constructor ran, in a scope, for a binding with a
// known set of hooks, the rest is a small state machine the package documents
// completely, and counting hooks against each other cannot see one that
// should have run and did not. So the model takes builds as given, from the
// constructors themselves, and predicts everything downstream:
//
//	M1  No hook of an instance runs twice.
//	M2  For one instance the order is OnStart, then OnDrain, then OnStop.
//	M3  An instance owes a stop step when its start step succeeded, or when
//	    it was built and has no OnStart to pair with -- either the binding
//	    declares none, or the scope was never started. Every instance that
//	    owes one gets one; one that does not, does not.
//	M4  An instance that owes a drain gets one, under the same predicate.
//	    The concurrent driver cannot check this: an instance built during
//	    the phase may legitimately miss it. Sequentially the phase has a
//	    boundary, and drain hooks here build nothing.
//	M5  Instances stop innermost scope first, and in reverse build order
//	    within a scope.
//	M6  An instance built into a running scope runs its start step as part
//	    of being built.
//
// Whether the start step ran is observed rather than predicted, because a
// rollback stops what had started at the moment it failed and predicting that
// would mean predicting the failure. What the observation feeds is still a
// prediction: M3 and M4 are the package's own rule for what is owed.

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// The machine starts each scope with a context naming that scope, so which
// Start governs a scope can be read back off Scope.Context. The model
// observes this rather than predicting it: whether a rejected Start had
// already recorded its context depends on which panic came first, which the
// package does not promise, and the answer changes while a Start is running,
// which is the window an eager build happens in.
type machineStartKey struct{}

func machineStartCtx(scope int) context.Context {
	return context.WithValue(context.Background(), machineStartKey{}, scope)
}

// governedBy names the scope whose Start this one answers to: the nearest
// scope, itself included, that Start has been called on.
func (l *lifecycle) governedBy(scope int) (int, bool) {
	v := l.m.scopes[scope].Context().Value(machineStartKey{})
	if v == nil {
		return 0, false
	}
	return v.(int), true
}

// refusedAsSecondStart reports the one Start failure that changes nothing:
// the scope had already been started.
func refusedAsSecondStart(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "Start called twice")
}

type hookSet struct{ start, drain, stop bool }

// hooksOfShape says which hooks each registration shape of the sequential
// machine declares. It is the one place the model has to agree with regShape.
func hooksOfShape(reg uint8) hookSet {
	switch reg {
	case shapeHooks, shapeGroup:
		return hookSet{start: true, stop: true}
	case shapeValue, shapeScoped, shapeWorker, shapeRegisters, shapeRegistersOwn:
		return hookSet{stop: true}
	case shapeDraining:
		return hookSet{drain: true, stop: true}
	case shapeStartDrain:
		return hookSet{start: true, drain: true, stop: true}
	}
	return hookSet{}
}

type scopePhase int

const (
	scopeNew scopePhase = iota
	scopeStarted
	scopeStopped
)

// modelInstance is what the model believes about one built value.
type modelInstance struct {
	value  any
	scope  int // the scope holding it, which is the one that stops it
	hooks  hookSet
	built  int // global order, so M5 can read reverse build order off it
	ran    map[string]int
	at     map[string]int // hook -> when it ran
	live   bool           // the model expects this instance to be startable
	expect map[string]bool
}

type lifecycle struct {
	m         *machine
	seq       int
	instances []*modelInstance
	byValue   map[any]*modelInstance
	phase     [numScopes]scopePhase
	// startUnknown marks the scopes whose start outcome the model could not
	// determine; see ranAndStopped.
	startUnknown [numScopes]bool
	fails        []string
}

func newLifecycle(m *machine) *lifecycle {
	return &lifecycle{m: m, byValue: map[any]*modelInstance{}}
}

func (l *lifecycle) failf(format string, args ...any) {
	l.fails = append(l.fails, fmt.Sprintf(format, args...))
}

// under reports whether scope a is at or below b.
func under(a, b int) bool {
	for s := a; s >= 0; s = parentOf[s] {
		if s == b {
			return true
		}
	}
	return false
}

// everStarted reports whether Start was called on this scope or an ancestor,
// which is what makes an OnStop a paired teardown rather than a plain
// destructor.
func (l *lifecycle) everStarted(scope int) bool {
	_, ok := l.governedBy(scope)
	return ok
}

// running reports whether the Start that governs this scope has passed its
// hook phase, which is when an instance built later starts as part of being
// built. The governing scope becomes the scope itself the moment its own
// Start records its context, before it builds its eager bindings, so an
// eager build during that window does not start; it starts in the phase that
// follows, if the call gets there. Walking to the nearest finished Start
// instead answered for a running ancestor and predicted a start step for an
// instance whose own scope's Start went on to fail.
func (l *lifecycle) running(scope int) bool {
	s, ok := l.governedBy(scope)
	return ok && l.phase[s] == scopeStarted
}

// built is called by every constructor the machine registers, with the scope
// the constructor ran in, which is the scope that holds the instance.
func (l *lifecycle) built(scope int, reg uint8, v any) {
	if _, seen := l.byValue[v]; seen {
		l.failf("the same value was built twice")
		return
	}
	l.seq++
	in := &modelInstance{
		value: v, scope: scope, hooks: hooksOfShape(reg), built: l.seq,
		ran: map[string]int{}, at: map[string]int{}, expect: map[string]bool{},
		live: l.phase[scope] != scopeStopped,
	}
	// M6. A constructor that runs while its own scope is stopping is undone
	// instead, which the machine cannot reach sequentially.
	if in.live && in.hooks.start && l.running(scope) {
		in.expect["OnStart"] = true
	}
	l.instances = append(l.instances, in)
	l.byValue[v] = in
}

// hookRan is called by every hook the machine registers.
func (l *lifecycle) hookRan(v any, hook string) {
	in := l.byValue[v]
	if in == nil {
		l.failf("%s ran for a value no constructor reported", hook)
		return
	}
	l.seq++
	in.ran[hook]++
	if in.ran[hook] > 1 { // M1
		l.failf("%s ran %d times for one instance in %s", hook, in.ran[hook], l.m.names[in.scope])
	}
	if _, seen := in.at[hook]; !seen {
		in.at[hook] = l.seq
	}
}

// started records the outcome of a Start. A failed one rolls back, which the
// model hears about as a stop; a refused second Start changes nothing.
func (l *lifecycle) started(scope int, err error) {
	if err != nil {
		if !refusedAsSecondStart(err) {
			l.stopping(scope)
		}
		return
	}
	if l.phase[scope] == scopeNew {
		l.phase[scope] = scopeStarted
	}
	// Everything alive in the subtree has now had its start step run,
	// whether it was built before or during the call.
	for _, in := range l.instances {
		if in.live && in.hooks.start && under(in.scope, scope) {
			in.expect["OnStart"] = true
		}
	}
}

// ranAndStopped records a Scope.Run: the scope was started and then stopped,
// and the model cannot tell from outside whether the hook phase was reached
// before the start failed. So the OnStart prediction is dropped for that
// subtree and only that; M3, M4 and M5 rest on whether the start step ran,
// which is observed, so they stay exact through a Run.
func (l *lifecycle) ranAndStopped(scope int, err error) {
	if refusedAsSecondStart(err) {
		return // refused before anything happened
	}
	for s := range numScopes {
		if under(s, scope) {
			l.startUnknown[s] = true
		}
	}
	l.stopping(scope)
}

// stopping records a Stop of a scope, and settles what its subtree owed.
func (l *lifecycle) stopping(scope int) {
	if l.phase[scope] == scopeStopped {
		return
	}
	for s := range numScopes {
		if under(s, scope) {
			l.phase[s] = scopeStopped
		}
	}
	for _, in := range l.instances {
		if !in.live || !under(in.scope, scope) {
			continue
		}
		in.live = false
		// M3 and M4: owed when the start step succeeded, or when OnStop has
		// nothing to pair with and is a plain destructor.
		paired := in.hooks.start && l.everStarted(in.scope)
		owed := in.ran["OnStart"] > 0 || !paired
		in.expect["OnStop"] = in.hooks.stop && owed
		in.expect["OnDrain"] = in.hooks.drain && owed
	}
}

// check reports what the model expected and the container did not do, or did
// and should not have.
func (l *lifecycle) check() []string {
	for _, in := range l.instances {
		where := l.m.names[in.scope]
		for _, hook := range []string{"OnStart", "OnDrain", "OnStop"} {
			if hook == "OnStart" && l.startUnknown[in.scope] {
				continue
			}
			want, got := in.expect[hook], in.ran[hook] > 0
			switch {
			case want && !got: // M3, M4, M6
				l.failf("an instance in %s owed %s and never got one", where, hook)
			case !want && got:
				l.failf("an instance in %s ran %s when none was owed", where, hook)
			}
		}
		// M2
		for _, pair := range [][2]string{{"OnStart", "OnDrain"}, {"OnDrain", "OnStop"}, {"OnStart", "OnStop"}} {
			a, b := in.at[pair[0]], in.at[pair[1]]
			if a > 0 && b > 0 && a > b {
				l.failf("an instance in %s ran %s before %s", where, pair[1], pair[0])
			}
		}
	}
	// M5
	stopped := make([]*modelInstance, 0, len(l.instances))
	for _, in := range l.instances {
		if in.at["OnStop"] > 0 {
			stopped = append(stopped, in)
		}
	}
	slices.SortFunc(stopped, func(a, b *modelInstance) int { return a.at["OnStop"] - b.at["OnStop"] })
	for i, in := range stopped {
		for _, later := range stopped[i+1:] {
			if in.scope == later.scope && in.built < later.built {
				l.failf("%s stopped two instances in build order, not in reverse", l.m.names[in.scope])
			}
			if in.scope != later.scope && under(later.scope, in.scope) {
				l.failf("%s stopped before %s, which is under it",
					l.m.names[in.scope], l.m.names[later.scope])
			}
		}
	}
	return l.fails
}

func (l *lifecycle) report() {
	if msgs := l.check(); len(msgs) > 0 {
		l.m.fail("the lifecycle model disagrees:\n  %s", strings.Join(msgs, "\n  "))
	}
}
