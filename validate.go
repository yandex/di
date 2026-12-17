package di

// Checking the declared graph. Wire and Wrap declare their dependencies; a
// Provide closure reveals them as it runs and is reported as unchecked.
// Nothing here resolves or builds: it reads bindings and their declared lists
// after committing pending registrations, as a lookup would.

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Validation is what Validate found.
type Validation struct {
	// Errors are the failures the declared graph proves: a dependency nothing
	// provides, a cycle among declared constructors, or a singleton that would
	// build a Scoped service in its own scope, where that service's
	// dependencies are not provided. Each wraps ErrNotProvided or ErrCycle.
	Errors []error
	// Owed lists the dependencies of Scoped bindings that this scope does not
	// provide, one human-readable line each. A Scoped service is built in the
	// scope that resolves it, so these are left to that scope: called from
	// there, Validate no longer owes what that scope provides, and still owes
	// what it does not. Only stubs make them errors: given any Provided stub,
	// nothing is owed, and what neither the scope nor the stubs provide is in
	// Errors.
	Owed []string
	// Unchecked lists the Provide closures in the chain, whose dependencies
	// are known only once they run, one human-readable line each.
	Unchecked []string
}

// Err joins Errors, or is nil when the declared graph proves no failure.
func (v Validation) Err() error { return errors.Join(v.Errors...) }

// Validate checks the wiring visible from this scope without building
// anything. A singleton is checked against the scope that registered it,
// since that is where it is built. A Scoped binding is checked as if resolved
// from this scope, and what this scope does not provide for it is reported as
// Owed rather than as an error, because a descendant may:
//
//	v := app.Validate() // *http.Request is owed to a request scope
//
// The stubs say what such a descendant will hold, so the check is made as
// that descendant would make it, and a dependency neither this scope nor the
// stubs provide is an error:
//
//	err := app.Validate(di.Provided[*http.Request]()).Err()
//
// Like Explain, Validate commits pending registrations as a resolution would,
// so a configuration this scope would reject is reported by the same panic.
func (s *Scope) Validate(stubs ...Stub) Validation {
	v := &validator{seen: map[string]bool{}, done: map[visit]bool{}, stubs: map[key]bool{}}
	for _, st := range stubs {
		v.stubs[st.k] = true
	}
	for _, st := range s.st.frozenChain() {
		for _, b := range st.live() {
			switch {
			case b.isValue:
			case b.scoped && !s.st.resolves(b, st):
				// A Scoped registration this scope shadows is never built here.
			case !b.declares:
				v.out.Unchecked = append(v.out.Unchecked, fmt.Sprintf("%s (provided at %s)", b.key, b.where()))
			case b.scoped:
				v.walk(step{b, s.st}, lenient, nil)
			default:
				v.walk(step{b, st}, strict, nil)
			}
		}
	}
	return v.out
}

// frozenChain commits the pending registrations of this scope and its
// ancestors, as a resolution would, and returns them root first, so a report
// reads top-down like the scope tree.
func (st *state) frozenChain() []*state {
	var chain []*state
	for ; st != nil; st = st.parent {
		st.freeze()
		chain = append(chain, st)
	}
	slices.Reverse(chain)
	return chain
}

// live returns the bindings that can serve a key from this scope, in
// registration order: what index and groups hold, without the registrations
// an Override replaced. A wrapper's whole chain is live, since what it wraps
// is built underneath it.
func (st *state) live() []*binding {
	reg := st.reg.Load()
	serving := map[*binding]bool{}
	chain := func(b *binding) {
		for ; b != nil && !serving[b]; b = b.inner {
			serving[b] = true
		}
	}
	for _, b := range reg.index {
		chain(b)
	}
	for _, bs := range reg.groups {
		for _, b := range bs {
			chain(b)
		}
	}
	var out []*binding
	for _, b := range reg.all {
		if serving[b] {
			out = append(out, b)
		}
	}
	return out
}

// resolves reports whether a resolution from st reaches b, which owner
// registered, by b's key: b is what st finds for the key or a link of that
// registration's wrapper chain, or b is a group member on st's chain.
func (st *state) resolves(b *binding, owner *state) bool {
	if b.group {
		return st.descendsFrom(owner)
	}
	return servesThrough(peek(st, b.key), b)
}

type validator struct {
	out    Validation
	seen   map[string]bool // lines already reported
	cycles [][]step        // cycles already reported, by their members
	done   map[visit]bool  // nodes fully explored, so a diamond is walked once
	stubs  map[key]bool    // what the resolving scope will hold, by the caller's word; any at all describe it, so nothing is owed
}

// Stub names a key the scope resolving a Scoped binding will provide, for
// Validate to take as given. Make one with Provided.
type Stub struct{ k key }

// Provided is a Stub for T: the resolving scope will hold a T, as a request
// scope holds an *http.Request.
func Provided[T any]() Stub { return Stub{k: key{t: reflect.TypeFor[T]()}} }

// The same step can have different obligations on different walks.
type visit struct {
	at   step
	mode mode
}

// mode says what a missing dependency means on the current walk.
type mode uint8

const (
	strict     mode = iota // a singleton's own graph: missing is an error
	lenient                // a Scoped binding as this scope would resolve it: missing is owed to a descendant
	cyclesOnly             // a singleton reached from elsewhere: its own turn reports what it misses
)

// step is one node on a walk's path. The holder is part of the identity, as
// on a resolution path at run time: a Scoped binding reached again under
// another holder is another instance, not a cycle.
type step struct {
	b      *binding
	holder *state
}

// target is the declared node a build in st would reach, or the zero step.
func (st *state) target(b *binding, owner *state) step {
	if b == nil {
		return step{}
	}
	return step{b, b.holderIn(owner, st)}
}

// walk inherits the current mode for Scoped dependencies. A singleton
// reports its own misses on its own turn, so only its cycles matter here.
func (v *validator) walk(at step, md mode, path []step) {
	node := visit{at, md}
	if v.done[node] {
		return
	}
	path = append(path, at)
	for _, e := range at.declared() {
		next := e.to
		switch i := slices.Index(path, next); {
		case next.b == nil:
			v.missing(e.want, at, md, path)
		case i >= 0:
			v.cycle(path[i:], next.b.key)
		case !next.b.declares:
			// A Provide closure or a Value declares nothing to follow.
		case next.b.scoped:
			v.walk(next, md, path)
		default:
			v.walk(next, cyclesOnly, path)
		}
	}
	v.done[node] = true
}

// missing reports an unmet requirement. Stubs apply only in the resolving scope.
func (v *validator) missing(w want, at step, md mode, path []step) {
	k := w.key()
	if w.kind == wantOptional || md == cyclesOnly || md == lenient && v.stubs[k] {
		return
	}
	hint, b := w.hint(), at.b
	switch {
	case md == lenient && len(v.stubs) > 0:
		v.err(fmt.Errorf("di: %s: %w by this scope or the stubs (needed by %s; scoped, provided at %s)%s", k, ErrNotProvided, keysOf(path), b.where(), hint))
	case md == lenient:
		v.owed(fmt.Sprintf("%s: needed by %s (scoped, provided at %s)%s", k, b.key, b.where(), hint))
	case len(path) > 1:
		v.err(fmt.Errorf("di: %s: %w in scope %s (needed by %s; %s is Scoped, so the singleton %s would build it there)%s",
			k, ErrNotProvided, at.holder.name, keysOf(path), b.key, path[0].b.key, hint))
	default:
		v.err(fmt.Errorf("di: %s: %w (needed by %s, provided at %s)%s", k, ErrNotProvided, keysOf(path), b.where(), hint))
	}
}

// cycle reports a cycle once however many turns reach it, telling cycles apart
// by their members, each a binding in the scope it would be built in, and
// naming each member's scope and site.
func (v *validator) cycle(members []step, closing key) {
	if slices.ContainsFunc(v.cycles, func(c []step) bool {
		return len(c) == len(members) && !slices.ContainsFunc(members, func(m step) bool { return !slices.Contains(c, m) })
	}) {
		return
	}
	v.cycles = append(v.cycles, slices.Clone(members))
	where := make([]string, len(members))
	for i, m := range members {
		where[i] = fmt.Sprintf("%s in %s, provided at %s", m.b.key, m.holder.name, m.b.where())
	}
	v.err(fmt.Errorf("di: %w: %s -> %s (%s)", ErrCycle, keysOf(members), closing, strings.Join(where, "; ")))
}

func (v *validator) err(e error) {
	if !v.seen[e.Error()] {
		v.seen[e.Error()] = true
		v.out.Errors = append(v.out.Errors, e)
	}
}

func (v *validator) owed(line string) {
	if !v.seen[line] {
		v.seen[line] = true
		v.out.Owed = append(v.out.Owed, line)
	}
}

// An edge carries the request even when nothing satisfies it.
type edge struct {
	want
	to step
}

// declared lists the wrapper's bound dependency first, then the parameters
// in order. A group contributes one edge per member.
func (n step) declared() []edge {
	b, holder := n.b, n.holder
	out := make([]edge, 0, len(b.wants)+1)
	if b.inner != nil {
		out = append(out, edge{want{param: b.key.t}, holder.target(b.inner, b.innerAt)})
	}
	for _, w := range b.wants {
		k := w.key()
		if w.kind == wantGroup {
			for _, m := range holder.groupMembers(k) {
				out = append(out, edge{w, holder.target(m.b, m.owner)})
			}
			continue
		}
		out = append(out, edge{w, holder.target(holder.lookup(k))})
	}
	return out
}

// keysOf renders a path the way a resolution error does.
func keysOf(path []step) string {
	keys := make([]string, len(path))
	for i, s := range path {
		keys[i] = s.b.key.String()
	}
	return fmt.Sprint(keys)
}
