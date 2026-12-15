package di

// Registration: what a binding is, the methods that make one, and the typed
// handle that refines it. Nothing here builds anything; a binding's build
// func is called by the resolution in resolve.go.

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"slices"
	"sync/atomic"
)

// binding is one registration: its key, lifetime, hooks and build func.
type binding struct {
	key      key
	site     string
	module   string // the Module this was registered from, or ""
	group    bool
	scoped   bool
	eager    bool
	override bool   // declared to replace an earlier registration of the key
	isValue  bool   // registered with Value: lifetimes do not apply
	declares bool   // wants lists every dependency besides what a wrapper wraps
	wants    []want // excludes the injected context or wrapped value
	build    func(*Scope) any

	// inner is the registration a Wrap composes over, bound when Wrap is
	// called, and innerAt the scope that registered it; both nil otherwise.
	inner   *binding
	innerAt *state

	onStart func(context.Context, any) error
	onDrain func(context.Context, any) error
	onStop  func(context.Context, any) error
	worker  func(context.Context, any) error

	guard // what stops this registration being replaced; see guard

	single *instance // the singleton; scoped bindings keep one instance per state
}

// where names the registration for a message: its site, and the module it was
// registered from when there is one, as in "storage (wire.go:12)".
func (b *binding) where() string {
	if b.module == "" {
		return b.site
	}
	return b.module + " (" + b.site + ")"
}

// holderIn returns the scope that holds b's instance when b, registered in
// owner, is resolved from resolving: the owner for a singleton, the resolving
// scope for a Scoped binding.
func (b *binding) holderIn(owner, resolving *state) *state {
	if b.scoped {
		return resolving
	}
	return owner
}

// rejectSecond rejects a second registration of a hook the binding already
// carries: a binding has one of each, so assigning over the first would drop
// work the caller asked for. Unlike validate this cannot wait for freeze — the
// field is written here — so it names the site of the second call.
func (b *binding) rejectSecond(what string, cur func(context.Context, any) error, at string) {
	if cur != nil {
		panic(fmt.Sprintf("di: %s (provided at %s): a second %s is registered at %s; one binding has one %s", b.key, b.where(), what, at, what))
	}
}

// validate rejects lifetime and hook combinations that cannot be honoured. It
// runs at freeze, so the order the builder methods were called in does not
// matter.
func (b *binding) validate() {
	bad := func(what, why string) {
		panic(fmt.Sprintf("di: %s (provided at %s): %s %s", b.key, b.where(), what, why))
	}
	switch {
	case b.eager && b.scoped:
		// Rejected even if a later registration overrides it; whether an
		// override inherits eagerness is decided in deriveEager.
		bad("Eager", "does not apply to a Scoped binding: it is not built once")
	case b.isValue && b.scoped:
		bad("Scoped", "is meaningless for a Value binding: the instance already exists")
	case b.group && b.override:
		bad("Override", "does not apply to a group member: members accumulate rather than replace one another")
	case b.inner != nil && b.group:
		bad("Group", "does not apply to a wrapper: it serves the key it wraps")
	case b.inner != nil && b.inner.group:
		bad("Wrap", "does not apply to a group member: the registration it wraps, at "+b.inner.where()+", was marked Group")
	case b.inner != nil && b.override:
		bad("Override", "does not apply to a wrapper: it composes over the registration it wraps rather than replacing it")
	}
}

// Binding is the typed handle returned by a registration. Its methods
// refine the registration; they must be called before the scope
// commits its registrations, which the first thing to read them does: a
// resolution through the scope or below it, Start, Validate, Explain or
// Modules. Each hook may be set once.
type Binding[T any] struct {
	s *Scope
	b *binding
}

// register makes a binding and queues it for the next freeze. init runs
// before the binding is queued: once it is in pending, freeze and teardown
// read it under the scope's mutex, and a field written afterwards races both.
func (s *Scope) register(k key, build func(*Scope) any, init func(*binding)) *binding {
	b := &binding{key: k, site: callsite(2), module: s.module, build: build}
	b.single = &instance{b: b}
	if init != nil {
		init(b)
	}
	if b.inner != nil && b.innerAt != s.st {
		b.markAbove()
	}
	s.st.mu.Lock()
	if b.inner != nil {
		if why := s.st.admitWrapLocked(b); why != "" {
			s.st.mu.Unlock()
			if b.innerAt != s.st {
				b.inner.dropWrapper(b)
			}
			b.rejectWrap(why)
		}
	}
	s.st.pending = append(s.st.pending, b)
	s.st.hasPending.Store(true)
	stopped := s.st.isStopped()
	s.st.mu.Unlock()
	if stopped && b.inner != nil {
		// A stopped scope never serves the key, and its teardown collected
		// its wrappers before this one was queued, or never will, for a scope
		// made under a stopped one: drop the mark here.
		b.inner.dropWrapper(b)
	}
	return b
}

// Provide registers a lazily built singleton. T is inferred from the
// constructor's return type; dependencies are pulled with s.Get[...]()
// through the Scope the constructor is handed, never one it captured. A panic
// in ctor fails the build, and every later resolution of it, with that panic
// as the error, a configuration rejection the constructor runs into included.
func (s *Scope) Provide[T any](ctor func(*Scope) T) Binding[T] {
	if ctor == nil {
		panic(fmt.Sprintf("di: Provide[%s]: constructor is nil", typeName(reflect.TypeFor[T]())))
	}
	return Binding[T]{s, s.register(key{t: reflect.TypeFor[T]()}, func(s *Scope) any { return ctor(s) }, nil)}
}

// ProvideContext is [Scope.Provide] with an initialization context. During
// startup, work driven by [Scope.Start] or [Scope.Run] receives the startup
// context, including [StartTimeout]. Otherwise it receives [Scope.Context].
// Use the context for construction only, not for the lifetime of the service.
func (s *Scope) ProvideContext[T any](ctor func(context.Context, *Scope) T) Binding[T] {
	if ctor == nil {
		panic(fmt.Sprintf("di: ProvideContext[%s]: constructor is nil", typeName(reflect.TypeFor[T]())))
	}
	return Binding[T]{s, s.register(key{t: reflect.TypeFor[T]()}, func(s *Scope) any {
		return ctor(s.buildContext(), s)
	}, nil)}
}

// Value registers an already-built instance.
func (s *Scope) Value[T any](v T) Binding[T] {
	b := s.register(key{t: reflect.TypeFor[T]()}, func(*Scope) any { return v }, func(b *binding) { b.isValue = true })
	return Binding[T]{s, b}
}

// callsite is the file:line skip frames above its caller. register passes 2,
// for itself and the registration method the user called, so every
// registration method must call register directly.
func callsite(skip int) string {
	_, file, line, _ := runtime.Caller(skip + 1)
	return fmt.Sprintf("%s:%d", file, line)
}

// Wire registers a lazily built singleton from a constructor of any arity,
// whose parameters are its dependencies:
//
//	s.Wire[*Server](NewServer) // func NewServer(cfg Config, repo *Repo) *Server
//
// ctor must be a function returning T, or T and an error, and is read with
// reflection once, here. Each parameter is resolved as a Provide closure would
// resolve it, so lifetimes, cycles, hooks and error paths are the same; what
// Wire adds is that the dependencies are known at registration. A variadic
// ...T is a []T parameter like any other, which Needs fills with the group
// for T, and a context.Context parameter is a key like any other, served only
// if something provides one. Use [Scope.WireContext] for an initialization
// context instead. A non-nil error from ctor aborts the build as s.Must does.
//
// T is spelled out because it cannot be inferred from an untyped argument. A
// result merely assignable to T is accepted, so a concrete constructor may
// serve an interface key: s.Wire[Repository](NewPGRepo).
func (s *Scope) Wire[T any](ctor any) Binding[T] {
	served := reflect.TypeFor[T]()
	invoke, ft, fails := function("Wire["+typeName(served)+"]", "constructor", ctor, served)
	wants := params(ft, 0)
	b := s.register(key{t: served}, func(s *Scope) any {
		args := make([]reflect.Value, len(wants))
		s.arguments(wants, args)
		return call(invoke, args, fails, served)
	}, func(b *binding) { b.wants, b.declares = wants, true })
	return Binding[T]{s, b}
}

// WireContext is [Scope.Wire] with the initialization context described by
// [Scope.ProvideContext] as the constructor's first parameter:
//
//	s.WireContext[*DB](Dial) // func Dial(context.Context, Config) (*DB, error)
//
// Only the remaining parameters are dependencies, including any further
// context.Context parameters. [Binding.Needs] applies to those parameters.
func (s *Scope) WireContext[T any](ctor any) Binding[T] {
	served := reflect.TypeFor[T]()
	name := "WireContext[" + typeName(served) + "]"
	invoke, ft, fails := function(name, "constructor", ctor, served)
	if ft.NumIn() == 0 || ft.In(0) != reflect.TypeFor[context.Context]() {
		panic(fmt.Sprintf("di: %s: constructor %s must take context.Context as its first parameter", name, ft))
	}
	wants := params(ft, 1)
	b := s.register(key{t: served}, func(s *Scope) any {
		args := make([]reflect.Value, len(wants)+1)
		args[0] = reflect.ValueOf(s.buildContext())
		s.arguments(wants, args[1:])
		return call(invoke, args, fails, served)
	}, func(b *binding) { b.wants, b.declares = wants, true })
	return Binding[T]{s, b}
}

// Wrap registers a wrapper over the registration that serves T when Wrap is
// called: the latest one in this scope, or the one an ancestor provides. fn
// takes the value being wrapped first and its other dependencies after it,
// read with reflection as Wire reads a constructor, and returns T, or T and
// an error:
//
//	s.Wrap[Store](func(next Store, c *Cache) Store { return &caching{next, c} })
//
// What is wrapped keeps its registration, hooks and lifetime: it is built
// first, as the wrapper's dependency, and stopped after it. The wrapper serves
// T from this scope down; in a child scope it wraps the parent's value for
// that child alone. Wrappers chain in registration order and take the
// lifetime of what they wrap; Scoped() on the wrapper makes it one per
// resolving scope over a shared inner value. An Override registered afterwards
// replaces the wrapper and everything it wrapped. Nothing to wrap is rejected
// here, and a group cannot be wrapped. A key this scope has already resolved
// is rejected at the next resolution, as an Override is.
func (s *Scope) Wrap[T any](fn any) Binding[T] {
	served := reflect.TypeFor[T]()
	name := "Wrap[" + typeName(served) + "]"
	invoke, ft, fails := function(name, "wrapper", fn, served)
	if ft.NumIn() == 0 || !served.AssignableTo(ft.In(0)) {
		panic(fmt.Sprintf("di: %s: wrapper %s must take the %s it wraps as its first parameter", name, ft, typeName(served)))
	}
	k := key{t: served}
	// This scope is read pending batch included, without committing it:
	// committing here would end the batch for every registration so far.
	// Ancestors are looked up as a resolution would look them up.
	inner, at := s.st.current(k)
	if inner == nil && s.st.parent != nil {
		inner, at = s.st.parent.lookup(k)
	}
	if inner == nil {
		panic(fmt.Sprintf("di: %s: nothing provides %s in scope %s or above; a group is read with All and cannot be wrapped", name, k, s.st.name))
	}
	wants := params(ft, 1)
	reg := s.st
	b := s.register(k, func(s *Scope) any {
		args := make([]reflect.Value, len(wants)+1)
		// Above the wrapper's own scope, which has k: a claim marks the
		// scopes below it.
		if reg != at {
			reg.parent.markBound(at, k)
		}
		// Resolved as a dependency, which records the edge, keeps build order
		// and catches a wrapper that reaches back into itself.
		args[0] = argument(s.enter().resolve(inner, at), ft.In(0))
		s.arguments(wants, args[1:])
		return call(invoke, args, fails, served)
	}, func(b *binding) {
		b.inner, b.innerAt, b.wants, b.declares = inner, at, wants, true // freeze gives it the inner's lifetime; register marks inner
	})
	return Binding[T]{s, b}
}

// servesThrough reports whether inner is b or what b's chain of wrappers
// wraps.
func servesThrough(b, inner *binding) bool {
	for ; b != nil; b = b.inner {
		if b == inner {
			return true
		}
	}
	return false
}

// markAbove marks what this wrapper wraps in an ancestor, in that owner's
// critical section, which a freeze holds from its lockOut to its commit: an
// Override that committed first shows in the owner's registry and the Wrap is
// rejected, and one deciding later sees the mark. The committed registry only,
// since a pending Override may yet be refused. The target still serves if the
// owner's wrappers registered since compose over it.
func (w *binding) markAbove() {
	at := w.innerAt
	at.mu.Lock()
	cur := at.reg.Load().index[w.key]
	ok := servesThrough(cur, w.inner)
	if ok {
		w.inner.addWrapper(w)
	}
	at.mu.Unlock()
	if !ok {
		for cur.inner != nil && cur.innerAt == at {
			cur = cur.inner // name the registration, not a wrapper over it
		}
		w.rejectWrap("the registration at " + cur.where() + " replaced it")
	}
}

// admitWrapLocked decides, with this scope's mutex held and so in one critical
// section with the append, whether the wrapper w may be queued here, and makes
// its mark when its target is in this scope. The key must be served here by
// what Wrap looked up: its target in this scope, or nothing when the target
// is an ancestor's. It returns why not, or "".
func (st *state) admitWrapLocked(w *binding) string {
	cur, _ := st.currentLocked(w.key)
	want := w.inner
	if w.innerAt != st {
		want = nil
	}
	if cur != want {
		return "the registration at " + cur.where() + " took the key in this scope"
	}
	if w.innerAt == st {
		w.inner.addWrapper(w)
	}
	return ""
}

// rejectWrap panics for a wrapper that lost its target while Wrap was
// registering it, saying why.
func (w *binding) rejectWrap(why string) {
	panic(fmt.Sprintf("di: %s (provided at %s) cannot be wrapped at %s: %s while the Wrap was being registered",
		w.key, w.inner.where(), w.where(), why))
}

// guard is what stops a registration being replaced once that would leave two
// live values for its key, or a wrapper over a registration nothing else can
// reach: a value served, a resolution in flight, a wrapper in a live scope.
// The fourth guard, a scope that handed the key down from an ancestor, is
// state.served, since it belongs to that scope.
//
// resolve writes used and resolving from whichever scope is resolving, without
// the owner's mutex, which keeps a warm resolution off that mutex; so they are
// atomics. wraps is a small set, replaced whole by compare-and-swap.
type guard struct {
	// used is set once this binding has served a value. A failed resolution
	// built nothing and leaves the key re-registerable.
	used atomic.Bool

	// resolving counts the resolutions of this binding that have not served a
	// value yet, the window used cannot cover: a constructor that registers
	// over its own key and resolves the replacement would otherwise hand the
	// nested call the new value and the outer call the old one. A freeze
	// deciding whether to replace or wrap the binding holds it at replacing,
	// so the lockout and a resolution's count are one variable: whichever comes
	// second sees the first.
	resolving atomic.Int32

	// wraps holds the Wraps bound to this binding that can still serve, in
	// registration order: Wrap adds itself, and the scope that registered a
	// wrapper removes it as it stops, as does the Override that replaces it.
	// It is a set because sibling scopes wrap one parent registration
	// independently, and one stopping must not release the others. It
	// changes rarely, so it is an immutable slice, nil while empty.
	wraps atomic.Pointer[[]*binding]
}

// against says why replacer may not replace or wrap b, a registration in st,
// or returns "" when nothing stops it. The reasons read as the end of a
// sentence: "cannot be overridden at wire.go:9: it has already been resolved".
func (b *binding) against(replacer *binding, st *state) string {
	if b.used.Load() {
		return "it has already been resolved"
	}
	if replacer.inner != nil {
		return ""
	}
	// An Override replaces every link of b's chain registered in st, so a
	// wrapper over any of them from outside the chain would go on serving a
	// value built from something nothing else can reach.
	var above *binding
	for r := b; ; r = r.inner {
		if w := r.wrapperBesides(above); w != nil {
			return "it is wrapped at " + w.where()
		}
		if r.inner == nil || r.innerAt != st {
			return ""
		}
		above = r
	}
}

// replacing is what a freeze holds resolving at while it decides; far enough
// below zero that no count of resolutions brings it back up.
const replacing = math.MinInt32 / 2

// lockOut holds off new resolutions while a freeze decides whether to replace
// or wrap the guarded registration, and fails if one is in flight. used is
// read after it, so a resolution that finished first is seen by against.
func (g *guard) lockOut() bool { return g.resolving.CompareAndSwap(0, replacing) }

// letIn ends a lockOut.
func (g *guard) letIn() { g.resolving.Add(-replacing) }

// hold counts a resolution of b in, so no freeze replaces or wraps b until it
// is counted out. While a freeze in owner has b locked out, it waits for that
// freeze to decide. A binding found by key is held only if it still serves
// the key, and otherwise the caller looks the key up again. One reached
// another way, as a group member or what a wrapper wraps, is never replaced:
// a lockout of it is a same-scope Wrap's, and an Override of it is rejected.
func (b *binding) hold(owner *state, byKey bool) bool {
	for {
		if b.resolving.Add(1) > 0 {
			if !byKey || owner.reg.Load().index[b.key] == b {
				return true
			}
			b.resolving.Add(-1)
			return false
		}
		b.resolving.Add(-1)
		owner.mu.Lock() // the freeze that locked b out holds it until it has decided
		replaced := byKey && owner.reg.Load().index[b.key] != b
		owner.mu.Unlock()
		if replaced {
			return false
		}
	}
}

// update replaces the guard's wrappers with what f makes of them, retrying if
// another update landed first. f must not modify the slice it is given.
func (g *guard) update(f func(cur []*binding) []*binding) {
	for {
		old := g.wraps.Load()
		var cur []*binding
		if old != nil {
			cur = *old
		}
		next := f(cur)
		var p *[]*binding
		if len(next) > 0 {
			p = &next
		}
		if g.wraps.CompareAndSwap(old, p) {
			return
		}
	}
}

// addWrapper records a Wrap bound to the guarded registration.
func (g *guard) addWrapper(w *binding) {
	g.update(func(cur []*binding) []*binding { return append(slices.Clip(cur), w) })
}

// dropWrapper forgets a Wrap that can no longer serve. A wrapper is added
// before anything can drop it, so one not in the set was dropped already.
func (g *guard) dropWrapper(w *binding) {
	if p := g.wraps.Load(); p == nil || !slices.Contains(*p, w) {
		return
	}
	g.update(func(cur []*binding) []*binding {
		return slices.DeleteFunc(slices.Clone(cur), func(x *binding) bool { return x == w })
	})
}

// wrapperBesides returns the first Wrap bound to the guarded registration
// other than skip, or nil.
func (g *guard) wrapperBesides(skip *binding) *binding {
	if p := g.wraps.Load(); p != nil {
		if i := slices.IndexFunc(*p, func(w *binding) bool { return w != skip }); i >= 0 {
			return (*p)[i]
		}
	}
	return nil
}

var errorType = reflect.TypeFor[error]()

// function checks that fn is a function returning served, or served and an
// error, and returns how to call it, its type and whether it declares the
// error. A variadic fn is called with its last argument as the slice it is.
// name and role label the message: "di: Wire[*app.Server]: constructor must
// be a function".
func function(name, role string, fn any, served reflect.Type) (invoke func([]reflect.Value) []reflect.Value, ft reflect.Type, fails bool) {
	fv := reflect.ValueOf(fn)
	switch {
	case !fv.IsValid() || fv.Kind() != reflect.Func:
		panic(fmt.Sprintf("di: %s: %s must be a function, got %T", name, role, fn))
	case fv.IsNil():
		panic(fmt.Sprintf("di: %s: %s is nil", name, role))
	}
	ft = fv.Type()
	switch {
	case ft.NumOut() == 0 || ft.NumOut() > 2:
		panic(fmt.Sprintf("di: %s: %s %s must return T or (T, error)", name, role, ft))
	case !ft.Out(0).AssignableTo(served):
		panic(fmt.Sprintf("di: %s: %s %s returns %s", name, role, ft, typeName(ft.Out(0))))
	case ft.NumOut() == 2 && ft.Out(1) != errorType:
		panic(fmt.Sprintf("di: %s: %s %s must return T or (T, error)", name, role, ft))
	}
	invoke = fv.Call
	if ft.IsVariadic() {
		invoke = fv.CallSlice
	}
	return invoke, ft, ft.NumOut() == 2
}

// A want describes the type requested and how to fill it.
type want struct {
	param    reflect.Type
	kind     wantKind
	variadic bool // the constructor's ...T, which is a []T like any other
}

// Only a group is looked up by its element type.
func (w want) key() key {
	if w.kind == wantGroup {
		return key{t: w.param.Elem()}
	}
	return key{t: w.param}
}

// hint is what an error that w is not provided adds.
func (w want) hint() string {
	if !w.variadic || w.kind != wantValue {
		return ""
	}
	return variadicHint(w.param.Elem())
}

// variadicHint says how a ...elem parameter is filled.
func variadicHint(elem reflect.Type) string {
	return fmt.Sprintf("; the variadic ...%s is filled as a []%s, and Needs(di.AllOf[%s]()) fills it with the group", elem, elem, elem)
}

// wantKind says how a parameter is resolved: as Get, as Maybe, or as All.
type wantKind uint8

const (
	wantValue wantKind = iota
	wantOptional
	wantGroup
)

// params lists the parameter types of ft from index from on, each resolved by
// key until Needs says otherwise.
func params(ft reflect.Type, from int) []want {
	wants := make([]want, ft.NumIn()-from)
	for i := range wants {
		wants[i] = want{param: ft.In(i + from)}
	}
	if ft.IsVariadic() && len(wants) > 0 {
		wants[len(wants)-1].variadic = true
	}
	return wants
}

// arguments resolves each of wants from s into the corresponding slot of
// args, by the kind Needs left on it.
func (s *Scope) arguments(wants []want, args []reflect.Value) {
	res := s.enter()
	for i, w := range wants {
		if w.kind != wantGroup {
			v, _ := res.resolveKey(w)
			args[i] = argument(v, w.param)
			continue
		}
		members := res.all(w.key())
		if len(members) == 0 {
			args[i] = reflect.Zero(w.param) // the nil slice All returns
			continue
		}
		slice := reflect.MakeSlice(w.param, len(members), len(members))
		for j, v := range members {
			slice.Index(j).Set(argument(v, w.param.Elem()))
		}
		args[i] = slice
	}
}

// current is the registration serving k in this scope as of now, pending or
// committed, read without committing anything.
func (st *state) current(k key) (*binding, *state) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.currentLocked(k)
}

// currentLocked is current with the scope's mutex held.
func (st *state) currentLocked(k key) (*binding, *state) {
	for _, b := range slices.Backward(st.pending) {
		if b.key == k && !b.group {
			return b, st
		}
	}
	if b, ok := st.reg.Load().index[k]; ok {
		return b, st
	}
	return nil, nil
}

// argument makes a stored value into an argument of type t. A nil interface
// is a legitimate service, and reflect.ValueOf(nil) is not a value of any
// type; see as.
func argument(v any, t reflect.Type) reflect.Value {
	if v == nil {
		return reflect.Zero(t)
	}
	return reflect.ValueOf(v)
}

// call runs a constructor through reflect and turns a declared, returned
// error into the abort s.Must would raise. The value is stored as the
// registered type, not the result type: registration accepted any assignable
// result, and a chan int stored for a <-chan int key would pass every check
// until Get asserted it. An interface key needs no conversion.
func call(invoke func([]reflect.Value) []reflect.Value, args []reflect.Value, fails bool, served reflect.Type) any {
	out := invoke(args)
	if fails && !out[1].IsNil() {
		panic(abort{out[1].Interface().(error)})
	}
	v := out[0]
	if v.Type() != served && served.Kind() != reflect.Interface {
		v = v.Convert(served)
	}
	return v.Interface()
}

// edit applies a builder method to the binding, rejecting one made after the
// scope committed the registration.
func (b Binding[T]) edit(f func(*binding)) Binding[T] {
	b.s.st.mu.Lock()
	defer b.s.st.mu.Unlock()
	if b.s.st.reg.Load() != emptyRegistry && !slices.Contains(b.s.st.pending, b.b) {
		panic(fmt.Sprintf("di: %s (provided at %s) modified after scope %s committed its registrations: refine a binding before anything resolves through the scope or reads its registrations",
			b.b.key, b.b.where(), b.s.st.name))
	}
	f(b.b)
	return b
}

// Group makes the binding a member of the multi-binding group for T instead
// of the binding for T: it neither shadows nor is shadowed by another
// registration of T, and the members are read back together with s.All[T]().
// A member keeps its own lifetime and hooks.
func (b Binding[T]) Group() Binding[T] {
	return b.edit(func(b *binding) { b.group = true })
}

// Override declares that this registration replaces an earlier one of the same
// key in the same scope. Without it a second registration of a key is rejected
// at the next resolution, naming both sites. With it the later registration
// serves the key and inherits its eagerness, which is the test seam:
//
//	s := di.Test(t, app.Production)
//	s.Value(&DB{DSN: "sqlite://memory"}).Override()
//
// There must be something to override in this scope, or that is rejected too,
// since a fake for a renamed service would otherwise be a registration nobody
// resolves. A child scope shadows its parent without Override. A key that has
// already served a value cannot be overridden at all.
func (b Binding[T]) Override() Binding[T] {
	return b.edit(func(b *binding) { b.override = true })
}

// Need says how a declared parameter is resolved, for Binding.Needs.
// Make one with Optional or AllOf.
type Need struct {
	k    key
	kind wantKind
}

// String names the need the way it was written, for a message.
func (n Need) String() string {
	switch {
	case n.k.t == nil:
		return "the zero Need"
	case n.kind == wantGroup:
		return "AllOf[" + n.k.String() + "]"
	}
	return "Optional[" + n.k.String() + "]"
}

// Optional is a Need for a parameter of type T that may go unprovided: the
// constructor is given T if anything provides it and the zero value if
// nothing does, as Scope.Maybe resolves it.
func Optional[T any]() Need {
	return Need{k: key{t: reflect.TypeFor[T]()}, kind: wantOptional}
}

// AllOf is a Need for a []T parameter, or a variadic ...T, holding the group
// for T, as Scope.All resolves it: every member across the scope chain, the
// outermost scope's first and each scope's in registration order, and nothing
// at all when the group is empty.
func AllOf[T any]() Need {
	return Need{k: key{t: reflect.TypeFor[T]()}, kind: wantGroup}
}

// Needs says how to fill the parameters that are not plain dependencies, so
// that a constructor stays a function anyone can call:
//
//	// func NewRouter(rs []Route, t *Tracer) *Router
//	s.Wire[*Router](NewRouter).Needs(di.AllOf[Route](), di.Optional[*Tracer]())
//
//	// func NewClient(cfg Config, opts ...Option) *Client
//	s.Wire[*Client](NewClient).Needs(di.AllOf[Option]())
//
// Each Need is matched to the parameter it describes by type — Optional[T] to
// a T, AllOf[T] to a []T or a ...T — so the order of the parameters is the
// constructor's business and only the type has to agree. A Need matching no
// parameter is rejected here, as is a second Need for one parameter, and so
// is Needs on anything but Wire, WireContext or Wrap: a closure resolves what
// it needs itself.
//
// What this buys over Scope.Maybe and Scope.All is that the dependency stays
// declared: Scope.Validate checks it, Scope.Explain draws it before anything
// is built, and Scope.Modules lists it.
func (b Binding[T]) Needs(needs ...Need) Binding[T] {
	at := callsite(1)
	return b.edit(func(b *binding) {
		if !b.declares {
			panic(fmt.Sprintf("di: %s (provided at %s): Needs at %s applies to a Wire, WireContext or Wrap constructor; a closure resolves what it needs itself",
				b.key, b.where(), at))
		}
		for _, n := range needs {
			b.need(n, at)
		}
	})
}

// need applies one Need to the parameter it describes. A Need is matched by
// type, so it must match exactly one: two parameters of one type cannot be
// told apart here, and they would get one value anyway.
func (b *binding) need(n Need, at string) {
	bad := func(why string, args ...any) {
		panic(fmt.Sprintf("di: %s (provided at %s): Needs at %s %s", b.key, b.where(), at, fmt.Sprintf(why, args...)))
	}
	if n.k.t == nil {
		bad("was given the zero Need; make one with Optional or AllOf")
	}
	param := n.k.t
	if n.kind == wantGroup {
		param = reflect.SliceOf(param)
	}
	i, matches := -1, 0
	for j, w := range b.wants {
		if w.param == param {
			if matches == 0 {
				i = j
			}
			matches++
		}
	}
	switch {
	case i < 0 && n.kind == wantOptional && slices.ContainsFunc(b.wants, func(w want) bool { return w.variadic && w.param.Elem() == param }):
		bad("(%s) matches no %s parameter of the constructor%s, or Needs(di.Optional[[]%s]()) with nothing when nothing provides one",
			n, typeName(param), variadicHint(param), param)
	case i < 0:
		bad("(%s) matches no %s parameter of the constructor", n, typeName(param))
	case matches > 1:
		bad("(%s) matches %d %s parameters, which type cannot tell apart; a key has one value, so take it once",
			n, matches, typeName(param))
	case b.wants[i].kind != wantValue:
		bad("(%s) would change the %s parameter, already resolved as %s", n, typeName(param), b.wants[i].kind)
	}
	b.wants[i].kind = n.kind
}

// String names a kind the way the Need that set it was written.
func (k wantKind) String() string {
	switch k {
	case wantOptional:
		return "Optional"
	case wantGroup:
		return "AllOf"
	}
	return "a dependency"
}

// Scoped makes the binding one-per-scope: each scope that resolves it gets
// its own instance, built in that scope (so it can see that scope's values)
// and stopped with it. Declare request-scoped services once in the root and
// resolve them through the request scope.
func (b Binding[T]) Scoped() Binding[T] {
	return b.edit(func(b *binding) { b.scoped = true })
}

// Eager builds the service during Start rather than on first use.
//
// Eagerness belongs to the key, not the registration: it means the service
// exists by the time Start returns. Overriding an eager binding keeps the key
// eager and builds the replacement; a replacement with a per-scope lifetime
// is rejected.
func (b Binding[T]) Eager() Binding[T] { return b.edit(func(b *binding) { b.eager = true }) }

// OnStart runs once the service is built. Only a hook that returns normally
// starts it: one that panics fails the start step, like a panicking
// constructor, and the service is never served.
//
// Hooks driven by [Scope.Run] share [StartTimeout]. Pass ctx to
// [Scope.ResolveContext] to include a dynamic dependency in that startup.
// Use [Scope.Context] for work that outlives startup.
//
// A binding has one OnStart, and a second is rejected: put the whole start in
// one hook.
func (b Binding[T]) OnStart(f func(context.Context, T) error) Binding[T] {
	at := callsite(1)
	h := b.hook("OnStart hook", f, at)
	return b.edit(func(b *binding) {
		b.rejectSecond("OnStart hook", b.onStart, at)
		b.onStart = h
	})
}

// OnDrain runs before anything is stopped: Stop drains the whole tree, from
// the innermost scope outwards and in reverse build order, while every scope
// still resolves. It is where a service stops accepting new work and waits
// for the work it already has, such as an HTTP server finishing in-flight
// requests whose handlers still need their request scope. Anything those
// handlers build, including a request scope, is drained before the phase
// ends. Use OnStop for the release that follows.
//
// A binding has one OnDrain, and a second is rejected.
func (b Binding[T]) OnDrain(f func(context.Context, T) error) Binding[T] {
	at := callsite(1)
	h := b.hook("OnDrain hook", f, at)
	return b.edit(func(b *binding) {
		b.rejectSecond("OnDrain hook", b.onDrain, at)
		b.onDrain = h
	})
}

// OnStop releases the service, in reverse build order, once its drain step
// and its child scopes are done. It runs when OnStart succeeded, or when there
// is no start step to pair with, in which case it is a plain destructor: the
// binding has no OnStart, or Start was never called on its scope or an
// ancestor, so OnStop runs although OnStart did not. A service whose start
// step failed is not stopped.
//
// A binding has one OnStop, and a second is rejected: release everything the
// service holds in one hook, so the order within it is the caller's.
func (b Binding[T]) OnStop(f func(context.Context, T) error) Binding[T] {
	at := callsite(1)
	h := b.hook("OnStop hook", f, at)
	return b.edit(func(b *binding) {
		b.rejectSecond("OnStop hook", b.onStop, at)
		b.onStop = h
	})
}

// Go registers a worker for T: a long-running function, such as a consumer
// loop, that runs in a goroutine of its own for as long as the service does,
// as errgroup's Go does for a group. The worker starts once the service has
// started; its context is cancelled when the service stops, and Stop waits
// for it to return, bounded by Stop's own context. A worker that outlasts
// that deadline is reported by Stop, and OnStop then waits for it rather
// than releasing the value underneath it.
//
// Returning a non-nil error calls Shutdown with it, stopping the application,
// even if the scope was already stopping. The exception is context.Canceled
// from a worker that was already cancelled. A worker that wants to stay quiet
// during shutdown should return nil.
//
// A binding has one worker, and a second Go is rejected: start the other
// goroutines from within the one worker, which is where their lifetime is
// already tied to the service's.
func (b Binding[T]) Go(f func(context.Context, T) error) Binding[T] {
	at := callsite(1)
	h := b.hook("Go worker", f, at)
	return b.edit(func(b *binding) {
		b.rejectSecond("Go worker", b.worker, at)
		b.worker = h
	})
}

// hook erases T from a hook, rejecting a nil one at the call that passed it.
func (b Binding[T]) hook(what string, f func(context.Context, T) error, at string) func(context.Context, any) error {
	if f == nil {
		panic(fmt.Sprintf("di: %s (provided at %s): the %s registered at %s is nil", b.b.key, b.b.where(), what, at))
	}
	return func(ctx context.Context, v any) error { return f(ctx, as[T](v)) }
}

// Owner returns the scope the binding was registered through, for code that
// adds hooks needing it, such as a worker waiting on Ready.
func (b Binding[T]) Owner() *Scope { return b.s }
