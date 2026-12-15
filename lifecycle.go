package di

// The lifecycle: an instance's phase machine, the hooks that move it through
// its start, drain and stop steps, and Start and Stop, which drive that
// machine for a scope tree. Every phase is read and written under the owning
// state's mutex, and every user hook is called through callHook.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// phase is an instance's position in the build/start/stop sequence, read and
// written only under the owning state's mutex.
type phase int8

const (
	phaseNew      phase = iota // no value yet
	phaseBuilding              // a resolution has claimed the build step
	phaseBuilt                 // constructor ran; the start step has not
	phaseStarting              // a goroutine has claimed the start step
	phaseStarted               // the start step succeeded
	phaseFailed                // the build or the start step failed
	phaseStopped               // the stop step ran, or was skipped for good
)

// drainPhase tracks OnDrain as phase tracks the other steps: a drain in
// progress is waited for, so it must be told from one that has finished.
type drainPhase int8

const (
	drainNone drainPhase = iota // OnDrain has not been considered
	draining                    // a Stop is running OnDrain now
	drained                     // OnDrain ran, or was skipped for good
)

// dep is one recorded dependency edge: an instance a constructor resolved,
// and the scope holding it. The holder is carried because an instance does
// not know its scope, and the scope it was resolved from may be gone when the
// edge is read.
type dep struct {
	in     *instance
	holder *state
}

// instance is one built value of a binding, owned by the state that stops it.
type instance struct {
	b     *binding
	ph    phase // guarded by the owning state's mutex
	value any
	err   error // guarded by the owning state's mutex
	// settled is set when the build step has finished.
	settled bool       // guarded by the owning state's mutex
	dr      drainPhase // guarded by the owning state's mutex

	// ready is the settled phase on success, zero otherwise.
	ready atomic.Int32

	// deps are recorded under the holder's mutex, and immutable after publish.
	deps []dep

	// declines are the optional keys the constructor asked for and did not
	// find; reads are the groups it read, with the members each read returned.
	// Both are guarded by the same mutex as deps and for the same reason, and
	// neither guards anything: they are how Explain can say which values were
	// built on an answer that has since changed.
	declines []decline
	reads    []groupRead

	// Each step another goroutine may have to wait for has a channel closed
	// when the step is done. The first goroutine that has to wait makes it
	// (waitOn); the owner of the step closes it if it exists (wake). Both
	// happen under the owning state's mutex, in the critical section that
	// changes the phase, so a waiter never picks up the channel of a later
	// step and an owner that finishes first leaves nil behind. Nil is the
	// normal state: nothing is allocated unless someone waits. Never receive
	// from one of these fields directly; go through waitOn.
	settledCh  chan struct{} // closed by settle when the build ends
	startingCh chan struct{} // closed when the start step is no longer in flight
	drainedCh  chan struct{} // closed when OnDrain has finished

	// builder is the resolution running the build step, guarded by the
	// container graph's mutex. It is the edge that makes a cycle between
	// concurrent builds visible.
	builder *resolver

	// Worker bookkeeping, ordered by the phase machine rather than a mutex:
	// cancel and runDone are written by start and read by stop, which runs
	// only after ensureStarted has moved the phase past phaseStarting under
	// the owning mutex. runErr is written before runDone is closed and read
	// only after a receive from it.
	cancel  context.CancelFunc
	runDone chan struct{}
	runErr  error
}

// refresh publishes the phase under the holder's mutex.
func (in *instance) refresh() {
	var ready phase
	if in.settled && in.err == nil {
		ready = in.ph
	}
	in.ready.Store(int32(ready))
}

// available is the warm path's counterpart of await. A built instance
// still owes its start step once the holder is running.
func (in *instance) available(holder *state) bool {
	ph := phase(in.ready.Load())
	if ph == phaseBuilt {
		_, running := holder.runContext()
		return !running
	}
	return ph == phaseStarted
}

// wake closes a step's channel if a waiter made one.
func wake(ch chan struct{}) {
	if ch != nil {
		close(ch)
	}
}

// waitOn returns a step's channel, making it on first use. Called under the
// owning state's mutex, in the critical section that read the phase.
func waitOn(ch *chan struct{}) chan struct{} {
	if *ch == nil {
		*ch = make(chan struct{})
	}
	return *ch
}

// once is a teardown phase that runs at most once per scope: the first caller
// runs it, and every later or concurrent caller waits for that run, bounded by
// its own context. Its fields are guarded by the state's mutex, so claiming
// the phase and recording what the claim decided are one critical section.
type once struct {
	result *phaseResult
}

type phaseResult struct {
	done     chan struct{} // created by the first waiter
	err      error
	complete bool
}

// claim reports whether this caller owns the run. The owner must call settle
// exactly once; everyone else calls wait. claimed, if non-nil, runs in the
// critical section that picks the winner.
func (o *once) claim(st *state, claimed func()) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if o.result != nil {
		return false
	}
	o.result = &phaseResult{}
	if claimed != nil {
		claimed()
	}
	return true
}

// settle publishes the run's result and releases the waiters.
func (o *once) settle(st *state, err error) {
	st.mu.Lock()
	o.result.err, o.result.complete = err, true
	wake(o.result.done)
	st.mu.Unlock()
}

// wait blocks until the owning run has finished and reports its error, or
// reports false if ctx expires first. Only a caller whose claim returned
// false may wait: an unclaimed phase has no channel.
func (o *once) wait(st *state, ctx context.Context) (bool, error) {
	st.mu.Lock()
	r := o.result
	if !r.complete {
		done := waitOn(&r.done)
		st.mu.Unlock()
		if !finished(ctx, done) {
			return false, nil
		}
	} else {
		st.mu.Unlock()
	}
	return true, r.err
}

// finished waits for done or ctx and reports whether done was closed. A step
// that has finished wins over a ctx that has expired too, which select alone
// would pick between at random.
func finished(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
}

// runShared lets a caller stop waiting without cancelling the work it claimed.
func runShared(wait func(<-chan struct{}) error, work func() (any, error)) (any, error) {
	var v any
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		v, err = work()
	}()
	if waitErr := wait(done); waitErr != nil {
		return nil, waitErr
	}
	return v, err
}

// hookKey marks a context as belonging to a lifecycle hook.
type hookKey struct{}

// inHook tags the context a hook is called with, so a Stop made with that
// context can report the misuse instead of waiting for the step the caller is
// itself running. A hook that passes a context of its own is not seen.
func inHook(ctx context.Context, st *state) context.Context {
	return context.WithValue(ctx, hookKey{}, st)
}

// hookOwner returns the scope whose hook ctx belongs to, or nil.
func hookOwner(ctx context.Context) *state {
	st, _ := ctx.Value(hookKey{}).(*state)
	return st
}

// callHook runs a lifecycle hook and reports a panic as its error. A panic
// that escaped a hook would leave stopOnce claimed and never settled: every
// later Stop would wait for ever, and nothing behind it would be released.
func callHook(ctx context.Context, hook func(context.Context, any) error, v any) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			if a, ok := rec.(abort); ok {
				err = a.err // a nested resolution failed; report that cause
			} else {
				err = panicError(rec)
			}
		}
	}()
	return hook(ctx, v)
}

// panicError reports a recovered panic as an error, keeping the chain of one
// that carried an error, as Get's does at top level.
func panicError(rec any) error {
	if err, ok := rec.(error); ok {
		return fmt.Errorf("panic: %w", err)
	}
	return fmt.Errorf("panic: %v", rec)
}

// A child's deadline can end its wait, not its parent's start step.
func (d dep) start(ctx context.Context, op *startup) error {
	if op.forScope(d.holder) == op {
		return d.in.ensureStarted(ctx, d.holder, op)
	}
	_, err := runShared(op.wait, func() (any, error) {
		return nil, d.in.ensureStarted(ctx, d.holder, nil)
	})
	return err
}

// start runs OnStart and launches the worker. The worker's context is
// detached from ctx so that Stop cancels it, in dependency order, rather than
// the application context.
func (in *instance) start(ctx context.Context, owner *state, op *startup) error {
	// A resolution from a hook can reach this instance ahead of build order.
	for _, d := range in.deps {
		if phase(d.in.ready.Load()) == phaseStarted {
			continue
		}
		if dctx, running := d.holder.runContext(); running {
			if err := d.start(dctx, op); err != nil {
				return err
			}
		}
	}
	b := in.b
	if b.onStart != nil {
		t0 := time.Now()
		err := callHook(inHook(op.context(ctx), owner), b.onStart, in.value)
		owner.report(EventStart, b, t0, err)
		if err != nil {
			return err
		}
	}
	if b.worker != nil {
		rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		in.cancel, in.runDone = cancel, make(chan struct{})
		hctx := inHook(rctx, owner)
		go func() {
			defer close(in.runDone)
			// Through callHook, so a panicking worker is a failed worker
			// rather than a crash with no OnStop and no event.
			err := callHook(hctx, b.worker, in.value)
			if err == nil {
				return
			}
			if rctx.Err() != nil && onlyCancellation(err) {
				return // we cancelled it and it reported just that
			}
			// The worker's own failure goes to Shutdown even if the scope
			// was already stopping. It is wrapped once and kept, so Stop and
			// Run report one failure rather than two.
			in.runErr = fmt.Errorf("di: %s: %w", b.key, err)
			(&Scope{st: owner}).Shutdown(in.runErr)
		}()
	}
	return nil
}

// claimStart takes the start step for this goroutine, or reports that another
// one has it, the instance is past starting, or the scope has stopped.
func (in *instance) claimStart(owner *state) bool {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if in.ph != phaseBuilt || owner.isStopped() {
		return false
	}
	in.ph = phaseStarting
	in.refresh()
	return true
}

// ensureStarted runs the start step or shares the result of its owner.
func (in *instance) ensureStarted(ctx context.Context, owner *state, op *startup) error {
	if !in.claimStart(owner) {
		owner.mu.Lock()
		if in.ph == phaseStarting {
			done := waitOn(&in.startingCh)
			owner.mu.Unlock()
			if err := op.wait(done); err != nil {
				return err
			}
			owner.mu.Lock()
		}
		err := in.err
		owner.mu.Unlock()
		return err
	}
	if !in.gateStart(owner) {
		return nil
	}
	err := in.start(ctx, owner, op)
	owner.mu.Lock()
	if err == nil {
		in.ph = phaseStarted
	} else {
		in.ph = phaseFailed
		err = fmt.Errorf("di: starting %s (provided at %s): %w", in.b.key, in.b.where(), err)
		if in.err == nil {
			in.err = err
		}
	}
	in.refresh()
	wake(in.startingCh)
	owner.mu.Unlock()
	return err
}

// paired reports whether the instance's OnStop has an OnStart to pair with:
// the binding declares one and the scope has been started. It walks the
// parent chain, so it is answered before the owning state's mutex is taken.
func (in *instance) paired(owner *state) bool {
	return in.b.onStart != nil && owner.everStarted()
}

// owes reports whether the instance owes its drain and stop steps: it
// started, or it was built with no start step to pair with, so OnStop is a
// plain destructor. Called with the owning state's mutex held.
func (in *instance) owes(paired bool) bool {
	return in.ph == phaseStarted || (!paired && (in.ph == phaseBuilt || in.ph == phaseFailed))
}

// stopIfNeeded runs the stop step once, if it is owed, after waiting out any
// step another goroutine is still running for the instance, so the release
// never runs against a value a hook holds. That wait is what makes Stop
// synchronous, and it is safe because a hook may not Stop its own scope.
//
// If ctx expires, the caller must finish the returned work before releasing
// the next instance.
func (in *instance) stopIfNeeded(ctx context.Context, owner *state) (func(), error) {
	paired := in.paired(owner)
	for {
		owner.mu.Lock()
		step, what := in.outstanding()
		if step == nil {
			owed := in.owes(paired)
			in.ph = phaseStopped
			in.refresh()
			owner.mu.Unlock()
			if !owed {
				return nil, nil
			}
			return in.stop(ctx, owner)
		}
		owner.mu.Unlock()
		if !finished(ctx, step) {
			err := fmt.Errorf("di: stopping %s: %s did not return: %w", in.b.key, what, ctx.Err())
			return func() { _, _ = in.stopIfNeeded(context.WithoutCancel(ctx), owner) }, err
		}
	}
}

// outstanding names the step another goroutine is running for this instance,
// with the channel it will close, or nil. Called with the owning state's
// mutex held, so the phase and the channel are read together.
func (in *instance) outstanding() (chan struct{}, string) {
	switch {
	case in.ph == phaseStarting:
		return waitOn(&in.startingCh), "OnStart"
	case in.dr == draining:
		return waitOn(&in.drainedCh), "OnDrain"
	}
	return nil, ""
}

// drainIfNeeded runs OnDrain once, if it is owed, and reports whether this
// call ran or waited for the hook, so a drain pass can tell that it did work.
// A drain another Stop has begun is waited for, or this Stop would go on to
// run OnStop under it. A start step in flight is waited for as well, since a
// service that is starting owes a drain as soon as it has started.
func (in *instance) drainIfNeeded(ctx context.Context, owner *state) (bool, error) {
	b := in.b
	if b.onDrain == nil {
		return false, nil
	}
	paired := in.paired(owner)
	for {
		owner.mu.Lock()
		if in.dr == drained {
			owner.mu.Unlock()
			return false, nil
		}
		if in.dr == draining {
			done := waitOn(&in.drainedCh)
			owner.mu.Unlock()
			if !finished(ctx, done) {
				return true, fmt.Errorf("di: draining %s: another Stop did not finish OnDrain: %w", b.key, ctx.Err())
			}
			return true, nil
		}
		if in.ph == phaseStarting {
			starting := waitOn(&in.startingCh)
			owner.mu.Unlock()
			if !finished(ctx, starting) {
				return false, fmt.Errorf("di: draining %s: OnStart did not return: %w", b.key, ctx.Err())
			}
			continue
		}
		if !owner.isStopped() && in.ph == phaseBuilt && paired {
			// Built and waiting for its start step, so whether it will owe a
			// drain is not decided yet: left alone rather than marked drained.
			// A claim announces itself and sends the sweep round again; a seal
			// nothing announced to means it never starts and owes nothing.
			owner.mu.Unlock()
			return false, nil
		}
		if owner.isStopped() || !in.owes(paired) {
			// Not owed, or built into a scope whose own Stop is past draining
			// while an ancestor's sweep is still running: winding down for
			// work it can no longer take is not what the hook is for.
			in.dr = drained
			owner.mu.Unlock()
			return false, nil
		}
		in.dr = draining
		owner.mu.Unlock()
		break
	}

	t0 := time.Now()
	err := callHook(inHook(ctx, owner), b.onDrain, in.value)
	owner.report(EventDrain, b, t0, err)

	owner.mu.Lock()
	in.dr = drained
	wake(in.drainedCh)
	owner.mu.Unlock()

	if err != nil {
		return true, fmt.Errorf("di: draining %s: %w", b.key, err)
	}
	return true, nil
}

// stop cancels the worker, waits for it within ctx, then runs OnStop. A
// worker that outlasts ctx still holds the value, so the missed deadline is
// reported and the release finishes when the worker returns.
func (in *instance) stop(ctx context.Context, owner *state) (func(), error) {
	b := in.b
	if in.cancel == nil && b.onStop == nil {
		return nil, nil
	}
	t0 := time.Now()
	if in.cancel != nil {
		in.cancel()
		if !finished(ctx, in.runDone) {
			err := fmt.Errorf("di: stopping %s: worker did not return: %w", b.key, ctx.Err())
			return func() {
				<-in.runDone
				_ = in.release(context.WithoutCancel(ctx), owner, t0, err)
			}, err
		}
	}
	return nil, in.release(ctx, owner, t0, nil)
}

// release ends a stop step once the worker, if any, has returned: it runs
// OnStop and emits the instance's single EventStop, carrying missed, the
// deadline Stop already reported, with the worker's and the hook's results.
func (in *instance) release(ctx context.Context, owner *state, t0 time.Time, missed error) error {
	errs := []error{missed, in.runErr}
	if in.b.onStop != nil {
		if err := callHook(inHook(ctx, owner), in.b.onStop, in.value); err != nil {
			errs = append(errs, fmt.Errorf("di: stopping %s: %w", in.b.key, err))
		}
	}
	err := errors.Join(errs...)
	owner.report(EventStop, in.b, t0, err)
	return err
}

// onlyCancellation reports whether err says nothing beyond context.Canceled.
// errors.Is would call errors.Join(ctx.Err(), failure) a cancellation and
// drop the failure with it.
func onlyCancellation(err error) bool {
	if err == context.Canceled {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() []error }:
		errs := u.Unwrap()
		if len(errs) == 0 {
			return false
		}
		for _, e := range errs {
			if !onlyCancellation(e) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		inner := u.Unwrap()
		return inner != nil && onlyCancellation(inner)
	}
	return false
}

// A startup travels with the work Start drives, never with the scope.
type startup struct {
	rec  *startRec
	ctx  context.Context
	done atomic.Bool
}

type startupKey struct{}

// forScope keeps a child's Start from setting its parent's initialization budget.
func (op *startup) forScope(st *state) *startup {
	if op != nil && !op.done.Load() {
		if r, _ := st.currentStart(); r == op.rec {
			return op
		}
	}
	return nil
}

func (op *startup) context(fallback context.Context) context.Context {
	if op != nil {
		return op.ctx
	}
	return fallback
}

// A startup deadline can end a wait, but ordinary cancellation is a shutdown request.
func (op *startup) wait(done <-chan struct{}) error {
	if op == nil {
		<-done
		return nil
	}
	if !finished(op.ctx, done) {
		if err := expired(op.ctx); err != nil {
			return err
		}
		<-done
	}
	return nil
}

// Start builds every Eager binding in registration order, then runs the
// start step of everything built so far in build order. A resolution during
// this phase can start a service early, dependencies first. If a constructor
// or start step fails, the scope stops, rolling back the services that
// did start, child scopes included; a service built but never started is not
// stopped, so acquire resources in OnStart when the binding declares one.
//
// A deadline ends startup between steps or while waiting for a shared
// build or start step. [Scope.Run] sets a separate [StartTimeout]. Start's
// rollback detaches ctx, so cleanup can outlast the deadline.
//
// After Start returns, a service built later starts as part of being built.
// Start may be called once, and builds only this scope's own Eager bindings.
func (s *Scope) Start(ctx context.Context) error {
	// The rollback detaches the caller's context: an already-cancelled ctx
	// must not skip the teardown.
	return s.start(ctx, ctx, func() error { return s.Stop(context.WithoutCancel(ctx)) })
}

// start is Start with the phase and the rollback bounded by the caller: Start
// uses its own context for both, detaching it for the rollback, and Run
// applies StartTimeout, StopTimeout and signals.
//
// ctx is the scope's context for as long as it runs. Only work driven
// by this call gets phase, never a worker or an unrelated resolution.
func (s *Scope) start(ctx, phase context.Context, rollback func() error) (err error) {
	defer recoverAbort(&err)
	s.st.freeze()
	rec := s.st.startRecord()
	if !rec.ctx.CompareAndSwap(nil, &ctx) {
		return errors.New("di: Start called twice")
	}
	op := &startup{rec: rec}
	op.ctx = context.WithValue(phase, startupKey{}, op)
	if err = s.startServices(op); err != nil {
		return errors.Join(err, rollback())
	}
	if s.st.isStopped() {
		return fmt.Errorf("di: Start: %w", ErrStopped)
	}
	close(rec.ready)
	return nil
}

// expired reports the start phase's deadline having passed, which ends the
// start where it stands. A cancelled context is not that: cancellation is how
// Run is asked to exit, and it finishes the start first, as it does for a
// signal, so that the rollback has everything to undo.
func expired(phase context.Context) error {
	if err := phase.Err(); errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("di: Start: %w", err)
	}
	return nil
}

// startServices turns a constructor failure into an error for Start's rollback.
func (s *Scope) startServices(op *startup) (err error) {
	defer op.done.Store(true)
	defer recoverAbort(&err)
	for _, b := range s.st.reg.Load().eager {
		if err := expired(op.ctx); err != nil {
			return err
		}
		res := s.enter()
		res.startup = op
		if b.group {
			// A group member is not reachable by key.
			res.resolve(b, s.st)
			continue
		}
		// By key, so whichever registration owns the key is what gets built.
		res.resolveKey(want{param: b.key.t})
	}
	s.st.running.Store(true)
	return s.st.startTree(op)
}

// startTree visits everything published before running was set. Later
// publications start in await. A child with its own Start drives its subtree.
func (st *state) startTree(op *startup) error {
	st.mu.Lock()
	started := st.started // append-only
	children := slices.Clone(st.children)
	st.mu.Unlock()
	for _, in := range started {
		if err := expired(op.ctx); err != nil {
			return err
		}
		if err := in.ensureStarted(*op.rec.ctx.Load(), st, op); err != nil {
			return err
		}
	}
	for _, c := range children {
		if r := c.start.Load(); r != nil && r.ctx.Load() != nil {
			continue
		}
		if err := c.startTree(op); err != nil {
			return err
		}
	}
	return expired(op.ctx)
}

// Context returns the context passed to Start or Run on this scope or the
// nearest started ancestor. Before Start it returns context.Background().
// It never adds [StartTimeout]; use [Scope.WireContext] or [Scope.ProvideContext]
// for initialization that needs the startup deadline.
func (s *Scope) Context() context.Context {
	if ctx, _ := s.st.runContext(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// Ready returns a channel closed once the nearest Start at or above this
// scope, the one whose context Context returns, has returned nil: the eager
// services are built and the start steps Start ran have succeeded. It is
// never closed if that Start fails, so a waiter also selects on its own
// context, which the rollback cancels. Run's start counts as Start.
//
// The channel is fixed when Ready is called. Called where no Start has been
// called at or above this scope, it is the root's, and stays the root's if
// this scope is started later; a goroutine racing a Start below may likewise
// get the channel above it. A worker never does, since the Start that runs
// its start step has already recorded itself. Closed means that Start
// returned nil and says nothing about a Stop since. Start closes it only
// after every constructor and start hook it runs has returned, so none of
// those may wait on it.
//
// A worker waits on it to serve only once the whole start has succeeded, and
// on its context to release what its start hook took when the start rolls
// back, as [golang.yandex/di/dihttp.Serve] does and the [server example]
// spells out.
//
// [server example]: https://github.com/yandex/di/blob/main/examples/server/main.go
func (s *Scope) Ready() <-chan struct{} {
	for st := s.st; ; st = st.parent {
		if r := st.start.Load(); r != nil && r.ctx.Load() != nil {
			return r.ready
		}
		if st.parent == nil {
			return st.startRecord().ready
		}
	}
}

// Stop winds the scope down in three phases. First it drains: OnDrain hooks
// run from the innermost scope outwards, in reverse build order, while every
// scope still resolves, so work in flight can finish; a service or child scope
// that phase brings into being is drained too. Then the scope is marked
// stopped and its child scopes are stopped. Then OnStop hooks run in reverse
// build order. A service is stopped if it started, or if it has no start step
// to pair with: it declares no OnStart, or Start was never called on its scope
// or an ancestor, as under [Test]. OnStop is then a plain destructor. A
// paired OnStop runs only if its OnStart succeeded. Every failure is
// reported.
//
// Stop is synchronous: it waits out a start step, a drain hook or a worker
// another goroutine is still running, so when it returns the teardown has
// happened. Only an expired ctx cuts that short; the missed deadline is
// reported and the remaining releases finish in order on another goroutine.
// Afterwards the scope and its descendants refuse to resolve with
// ErrStopped, and a stopped child scope is detached from its parent.
//
// Stop is idempotent and concurrent calls are safe: the first tears the scope
// down and the others wait for it and report its result, bounded by their own
// context. Because Stop waits, a hook must not call Stop on its own scope or
// an ancestor; a hook that passes on its own context gets an error saying so.
// Call Shutdown, which does not wait for the stop.
func (s *Scope) Stop(ctx context.Context) error {
	if h := hookOwner(ctx); h != nil && h.descendsFrom(s.st) {
		return fmt.Errorf("di: a lifecycle hook of scope %s called Stop on scope %s, which it is inside: call Shutdown instead", h.name, s.st.name)
	}
	if !s.st.stopOnce.claim(s.st, func() { s.st.stopCtx = ctx }) { // only the first Stop claims
		finished, err := s.st.stopOnce.wait(s.st, ctx)
		if !finished {
			return fmt.Errorf("di: waiting for scope %s to stop: %w", s.st.name, ctx.Err())
		}
		return err
	}
	later, err := s.teardown(ctx)
	if later == nil {
		s.st.detach()
	} else {
		s.st.released = make(chan struct{})
		go func() {
			later()
			s.st.detach()
			close(s.st.released)
		}()
	}
	s.st.stopOnce.settle(s.st, err)
	return err
}

// teardown is the body of the first Stop.
func (s *Scope) teardown(ctx context.Context) (func(), error) {
	errs := []error{s.drain(ctx)}

	s.st.mu.Lock()
	children := slices.Clone(s.st.children)
	started := s.st.started
	s.st.started = nil // stopped was stored by drain's seal, before this snapshot
	var wrappers []*binding
	for _, bs := range [...][]*binding{s.st.reg.Load().all, s.st.pending} {
		for _, b := range bs {
			if b.inner != nil {
				wrappers = append(wrappers, b)
			}
		}
	}
	s.st.mu.Unlock()
	// The scope serves nothing from here on, so its wrappers stop guarding
	// what they wrap. Outside the mutex: the binding may be an ancestor's.
	for _, w := range wrappers {
		w.inner.dropWrapper(w)
	}

	var pending []*state
	for _, c := range children {
		// A child whose Stop already returned owes only its deferred releases.
		c.mu.Lock()
		returned := c.stopOnce.result != nil && c.stopOnce.result.complete
		c.mu.Unlock()
		if !returned {
			errs = append(errs, (&Scope{st: c}).Stop(ctx))
		}
		if !c.waitReleased(ctx) {
			pending = append(pending, c)
			if returned {
				errs = append(errs, fmt.Errorf("di: waiting for scope %s to release: %w", c.name, ctx.Err()))
			}
		}
	}
	if len(pending) != 0 {
		return func() {
			live := context.WithoutCancel(ctx)
			for _, c := range pending {
				c.waitReleased(live)
			}
			_, _ = s.st.stopInstances(live, started, nil)
		}, errors.Join(errs...)
	}
	return s.st.stopInstances(ctx, started, errs)
}

// waitReleased also waits for work the child's Stop handed off.
func (st *state) waitReleased(ctx context.Context) bool {
	done, _ := st.stopOnce.wait(st, ctx)
	return done && (st.released == nil || finished(ctx, st.released))
}

// stopInstances hands off the rest of the list at the first missed wait.
func (st *state) stopInstances(ctx context.Context, started []*instance, errs []error) (func(), error) {
	for i, in := range slices.Backward(started) {
		later, err := in.stopIfNeeded(ctx, st)
		errs = append(errs, err)
		if later != nil {
			return func() {
				later()
				_, _ = st.stopInstances(context.WithoutCancel(ctx), started[:i], nil)
			}, errors.Join(errs...)
		}
	}
	return nil, errors.Join(errs...)
}

func (st *state) detach() {
	if p := st.parent; p != nil {
		p.mu.Lock()
		p.children = slices.DeleteFunc(p.children, func(c *state) bool { return c == st })
		p.mu.Unlock()
	}
}

// drain runs the OnDrain hooks of this scope's subtree, innermost first and in
// reverse build order, and then seals the phase, which marks the scope
// stopped. Only the first drain of a scope runs its hooks; a Stop that reaches
// the scope by another route waits for it, or it would start releasing what
// those hooks are still using.
func (s *Scope) drain(ctx context.Context) error {
	g0 := s.st.drainGen.Load()
	var r *drainRun
	claimed := s.st.drainOnce.claim(s.st, nil)
	var err error
	if claimed {
		r = &drainRun{root: &drainScope{st: s.st}}
		err = r.sweepAll(ctx)
	} else {
		// The owner settles the phase with what this scope's own hooks
		// reported, and every Stop of the scope reports that.
		finished, werr := s.st.drainOnce.wait(s.st, ctx)
		if !finished {
			werr = fmt.Errorf("di: waiting for scope %s to drain: %w", s.st.name, ctx.Err())
		}
		err = werr
	}
	// Whoever ran the sweep, this Stop seals the scope against anything
	// announced since the sweep began, and sweeps again if there was any.
	for !s.st.seal(ctx, g0) {
		g0 = s.st.drainGen.Load()
		if r == nil {
			r = &drainRun{root: &drainScope{st: s.st}}
		}
		err = errors.Join(err, r.sweepAll(ctx))
	}
	if claimed {
		s.st.drainOnce.settle(s.st, err) // this scope's phase is the last to end
	}
	return err
}

// seal ends the drain phase and marks the scope stopped, unless drain work was
// announced in the subtree since g0; then it reports false and the caller
// sweeps again. An expired ctx seals regardless.
//
// seal and announce are a Dekker pair: seal stores sealed then reads drainGen,
// announce adds to drainGen then reads sealed, so neither can miss the other.
// Either the sweep goes round again and finds the work, or the announcer
// waits for this decision, which is two atomic reads away, never a hook.
func (st *state) seal(ctx context.Context, g0 uint64) bool {
	st.sealed.Store(true)

	ok := st.drainGen.Load() == g0 || ctx.Err() != nil
	if ok {
		st.stopped.Store(true)
	}

	// sealCh exists only if an announcer had to wait. It checks sealed and
	// makes the channel under the mutex, and this clears sealed and wakes it
	// under the same mutex, so the wake cannot fall between the two.
	st.mu.Lock()
	st.sealed.Store(false)
	wake(st.sealCh)
	st.sealCh = nil
	st.mu.Unlock()
	return ok
}

// announce records drain work in st's subtree, an instance published or a
// start step claimed, and reports whether a teardown has sealed an enclosing
// scope and stopped it. A claimed start then has to be undone. Called with
// no state mutex held, after the work is visible to a sweep.
func (st *state) announce() (stopped bool) {
	for a := st; a != nil; a = a.parent {
		a.drainGen.Add(1)
	}
	for a := st; a != nil; a = a.parent {
		if !a.sealed.Load() {
			continue
		}
		var ch chan struct{}
		a.mu.Lock()
		if a.sealed.Load() {
			ch = waitOn(&a.sealCh) // still sealed under the mutex: the wake is ahead of us
		}
		a.mu.Unlock()
		if ch != nil {
			<-ch
		}
	}
	return st.isStopped()
}

// gateStart announces a start step just claimed, and undoes the claim if an
// enclosing scope sealed and stopped first: the instance stays built and
// never starts. A waiter on the start step is released.
func (in *instance) gateStart(owner *state) bool {
	if !owner.announce() {
		return true
	}
	owner.mu.Lock()
	in.ph = phaseBuilt
	in.refresh()
	wake(in.startingCh)
	in.startingCh = nil
	owner.mu.Unlock()
	return false
}

// drainRun is the bookkeeping of one drain phase: the scopes it has reached,
// whether it owns each one's phase, and whether that phase has ended.
type drainRun struct {
	root *drainScope
	seen map[*state]*drainScope // the descendants visited; lazily made
}

type drainScope struct {
	st      *state
	ours    bool // for a descendant: this run claimed its phase; otherwise another Stop owns it
	settled bool // its phase has ended; for a descendant, when its own sweep does
}

// sweepAll sweeps the subtree until a pass finds no new work: the scope still
// resolves during this phase, so a hook may build a service or open a child
// scope that owes a drain too. ctx bounds the sweep as well as the hooks.
func (r *drainRun) sweepAll(ctx context.Context) error {
	var errs []error
	for {
		progress := false
		errs = append(errs, r.visit(ctx, r.root, &progress)...)
		if !progress || ctx.Err() != nil {
			return errors.Join(errs...)
		}
	}
}

// visit sweeps one scope this run owns and everything below it, innermost
// first and in reverse creation order. Every owned scope is swept on every
// pass, because a hook may build into a scope already visited.
//
// It returns the errors that belong to this scope's Stop. A descendant's are
// settled into that descendant's phase, so its own Stop reports them and they
// reach this caller through teardown, which joins what its children's Stop
// returns. Errors found in a descendant after its phase ended have nowhere
// else to go and bubble up here.
//
// A descendant's phase is claimed just before its subtree is swept and ended
// as soon as the sweep finishes, so while a hook runs the only unended phases
// this run holds are the scope being swept and its ancestors, which a hook may
// not Stop anyway. Claiming the whole subtree up front would deadlock a hook
// that stops a scope the walk has claimed but not yet reached. A scope another
// Stop already owns is waited for and then left alone, subtree included.
func (r *drainRun) visit(ctx context.Context, ds *drainScope, progress *bool) []error {
	var errs []error
	ds.st.mu.Lock()
	children := slices.Clone(ds.st.children)
	ds.st.mu.Unlock()
	for _, c := range slices.Backward(children) {
		cs := r.seen[c]
		if cs == nil {
			*progress = true
			cs = &drainScope{st: c}
			if r.seen == nil {
				r.seen = map[*state]*drainScope{}
			}
			r.seen[c] = cs
			if c.drainOnce.claim(c, nil) {
				cs.ours = true
			} else if finished, _ := c.drainOnce.wait(c, ctx); !finished {
				errs = append(errs, fmt.Errorf("di: waiting for scope %s to drain: %w", c.name, ctx.Err()))
			}
		}
		if cs.ours {
			errs = append(errs, r.visit(ctx, cs, progress)...)
		}
	}
	ds.st.mu.Lock()
	started := slices.Clone(ds.st.started)
	ds.st.mu.Unlock()
	for _, in := range slices.Backward(started) {
		ran, err := in.drainIfNeeded(ctx, ds.st)
		*progress = *progress || ran
		errs = append(errs, err)
	}
	if ds != r.root && !ds.settled {
		ds.st.drainOnce.settle(ds.st, errors.Join(errs...))
		ds.settled = true
		return nil // reported by this scope's own Stop, not by its parent's
	}
	return errs
}
