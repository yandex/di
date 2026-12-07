package di

// Rendering the graph. Nothing here takes part in resolution or teardown: it
// reads the edges resolve.go records while constructors run, under the
// instance's owning mutex and never two of those at once, and the dependency
// lists Wire and Wrap declare, read only once committed, since Needs edits
// them until then.

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Explain renders what T resolves to and what it was built from: the
// dependency tree, each node with its lifetime, scope, lifecycle state and
// registration site, followed by what needed it.
//
// A built service has a recorded tree. One that has not been built is
// reported as such; if it was registered with Wire or Wrap, its declared
// dependencies are drawn under it with dashed edges, each continuing as a
// recorded tree where built and a declared one where not, and "declared by"
// lists the unbuilt services that declare it, each in the scope it would be
// built in: a Scoped one in this scope when this scope resolves it. A closure
// that has not run ends its branch, and so does a key nothing provides. A key
// served by a group is explained member by member, and a dependency reached
// twice is expanded once and named on later visits. Every node is one line,
// a multi-line error included.
//
// A registration that came too late for somebody lists what it missed: a key
// a constructor was told nothing provides, or a group member registered after
// something read the group. Both answers were about the scope chain as it
// stood, so neither is rejected, and the values built on them do not have it.
//
// Explain builds nothing. It commits pending registrations as a resolution
// from this scope would, so a configuration this scope would reject is
// reported here by the same panic.
func (s *Scope) Explain[T any]() string {
	k := key{t: reflect.TypeFor[T]()}
	b, owner := s.st.lookup(k)
	members := s.groupMembers(k)
	if b == nil && len(members) == 0 {
		return fmt.Sprintf("%s: not provided\n", k)
	}

	var sb strings.Builder
	seen := map[*instance]bool{}
	if b != nil {
		s.explainOne(&sb, b, owner, seen)
	}
	for _, m := range members {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		s.explainOne(&sb, m.b, m.owner, seen)
	}
	return sb.String()
}

// found is a binding and the scope that registered it.
type found struct {
	b     *binding
	owner *state
}

// groupMembers lists the group registered for k across the scope chain, in
// the order All resolves them: the outermost scope first, each scope's
// members in registration order.
func (s *Scope) groupMembers(k key) []found {
	var out []found
	for _, st := range s.st.lineage() {
		st.freeze()
		for _, b := range st.reg.Load().groups[k] { // immutable: freeze appends to a copy
			out = append(out, found{b: b, owner: st})
		}
	}
	return out
}

// explainOne renders one binding's tree, and the instances that needed it.
func (s *Scope) explainOne(sb *strings.Builder, b *binding, owner *state, seen map[*instance]bool) {
	holder := b.holderIn(owner, s.st)
	holder.mu.Lock()
	in := holder.instanceAt(b)
	holder.mu.Unlock()
	// A Scoped binding this scope has never resolved has no instance; a
	// singleton always has one, built or not.
	phase, deps, fresh := "not built", []dep(nil), true
	if in != nil {
		phase, deps, fresh = dep{in: in, holder: holder}.inspect()
	}
	sb.WriteString(describe(b, holder, phase) + "\n")

	var by []dep
	if fresh {
		s.declaredInto(sb, b, holder, "", seen, map[step]bool{{b, holder}: true})
	} else {
		seen[in] = true
		explainInto(sb, deps, "", seen)
		by = dependentsOf(s.st.root(), in)
	}
	if len(by) > 0 {
		sb.WriteString("needed by: " + strings.Join(namesOf(by), ", ") + "\n")
	}
	if declared := s.declaredBy(b, by); len(declared) > 0 {
		sb.WriteString("declared by: " + strings.Join(declared, ", ") + "\n")
	}
	if missed := missersOf(s.st.root(), found{b, owner}); len(missed) > 0 {
		sb.WriteString("missed by: " + strings.Join(namesOf(missed), ", ") + "\n")
	}
}

// namesOf renders instances as "key in scope", the way a dependency list
// names them.
func namesOf(deps []dep) []string {
	names := make([]string, len(deps))
	for i, d := range deps {
		names[i] = d.in.b.key.String() + " in " + d.holder.name
	}
	return names
}

// declaredInto draws the dependencies b declares under an unbuilt node, with
// dashed edges, looking each up from holder as the build would. A built one
// continues as its recorded tree; an unbuilt one as its own declaration, or
// ends the branch if it is a closure. drawn keeps a declared node, a binding
// in the scope it would be built in as Validate's step is, from being expanded
// twice, which a cycle needs.
func (s *Scope) declaredInto(sb *strings.Builder, b *binding, holder *state, prefix string, seen map[*instance]bool, drawn map[step]bool) {
	edges := declared(b, holder)
	for i, e := range edges {
		branch, pad := "├╌╌ ", "│   "
		if i == len(edges)-1 {
			branch, pad = "└╌╌ ", "    "
		}
		sb.WriteString(prefix + branch)
		target, owner := e.b, e.owner
		if target == nil {
			if e.optional {
				sb.WriteString(e.k.String() + ": not provided, optional\n")
				continue
			}
			sb.WriteString(e.k.String() + ": not provided\n")
			continue
		}
		th := target.holderIn(owner, holder)
		th.mu.Lock()
		in := th.instanceAt(target)
		th.mu.Unlock()
		if in != nil {
			if seen[in] {
				sb.WriteString(seeAbove(target, th))
				continue
			}
			if phase, next, fresh := (dep{in: in, holder: th}).inspect(); !fresh {
				seen[in] = true
				sb.WriteString(describe(target, th, phase) + "\n")
				explainInto(sb, next, prefix+pad, seen)
				continue
			}
		}
		if drawn[step{target, th}] {
			sb.WriteString(seeAbove(target, th))
			continue
		}
		drawn[step{target, th}] = true
		sb.WriteString(describe(target, th, "not built") + "\n")
		s.declaredInto(sb, target, th, prefix+pad, seen, drawn)
	}
}

// declaredBy lists the declared bindings, in any scope of the container, that
// wrap b or would resolve b's key to b where they would be built, leaving out
// the instances already named as needing it. A Scoped one is built in this
// scope when this scope resolves it, and in its own otherwise. It reads only
// committed registrations and commits nothing: a root Explain must not be the
// call that rejects a descendant's pending batch.
func (s *Scope) declaredBy(b *binding, except []dep) []string {
	var out []string
	for _, st := range walkScopes(s.st.root()) {
		for _, d := range st.live() {
			holder := st
			if d.scoped && s.st.resolves(d, st) {
				holder = s.st
			}
			if d == b || slices.ContainsFunc(except, func(e dep) bool { return e.in.b == d && e.holder == holder }) {
				continue
			}
			if d.inner != b && !reaches(d, b, holder) {
				continue
			}
			out = append(out, d.key.String()+" in "+holder.name)
		}
	}
	return out
}

// reaches reports whether d's parameters would resolve to b from st. A key
// and a group of one type are different bindings, so the kind of the parameter
// decides which of the two a declaration reaches: a plain one what the index
// serves, an AllOf one every member of the group.
func reaches(d, b *binding, st *state) bool {
	return slices.ContainsFunc(d.wants, func(w want) bool {
		switch {
		case w.k != b.key:
			return false
		case w.kind == wantGroup:
			return b.group && inGroupFrom(st, b)
		}
		return !b.group && peek(st, b.key) == b
	})
}

// inGroupFrom reports whether b is in the group for its key as a build in st
// would read it, among the registrations already committed.
func inGroupFrom(st *state, b *binding) bool {
	for ; st != nil; st = st.parent {
		if slices.Contains(st.reg.Load().groups[b.key], b) {
			return true
		}
	}
	return false
}

// peek is lookup without the freeze: the binding k resolves to from st among
// the registrations already committed.
func peek(st *state, k key) *binding {
	for ; st != nil; st = st.parent {
		if b, ok := st.reg.Load().index[k]; ok {
			return b
		}
	}
	return nil
}

// explainInto writes one level of the tree and recurses.
func explainInto(sb *strings.Builder, deps []dep, prefix string, seen map[*instance]bool) {
	for i, d := range deps {
		branch, pad := "├── ", "│   "
		if i == len(deps)-1 {
			branch, pad = "└── ", "    "
		}
		sb.WriteString(prefix + branch)
		if seen[d.in] {
			// The same instance by another route: named without its subtree,
			// which says it is one value rather than two of a type.
			sb.WriteString(seeAbove(d.in.b, d.holder))
			continue
		}
		seen[d.in] = true
		phase, next, _ := d.inspect()
		sb.WriteString(describe(d.in.b, d.holder, phase) + "\n")
		explainInto(sb, next, prefix+pad, seen)
	}
}

// seeAbove names a node drawn earlier in the tree, with its scope when it is
// Scoped, since the tree can hold one under more than one scope.
func seeAbove(b *binding, holder *state) string {
	if b.scoped {
		return b.key.String() + " in " + holder.name + ": see above\n"
	}
	return b.key.String() + ": see above\n"
}

// Graph renders everything built in this scope and its descendants as
// Graphviz DOT: one box per instance, one cluster per scope that holds any,
// and an arrow from each instance to what its constructor resolved.
//
// It changes nothing, not even the pending registrations, so it is safe to
// call from a handler or a hook. Nodes are numbered in creation and build
// order, so the same run renders the same document. A stopped scope no longer
// holds its instances and contributes nothing. Use Explain for one service in
// full.
func (s *Scope) Graph() string {
	scopes := walkScopes(s.st)
	type node struct {
		d     dep
		id    int
		phase string
		deps  []dep
	}
	ids := map[*instance]int{}
	byScope := make([][]node, len(scopes))
	for i, st := range scopes {
		st.mu.Lock()
		built := slices.Clone(st.started)
		st.mu.Unlock()
		for _, in := range built {
			d := dep{in: in, holder: st}
			phase, deps, _ := d.inspect()
			ids[in] = len(ids)
			byScope[i] = append(byScope[i], node{d: d, id: ids[in], phase: phase, deps: deps})
		}
	}

	var sb strings.Builder
	sb.WriteString("digraph di {\n")
	sb.WriteString("  rankdir=LR;\n")
	sb.WriteString("  node [shape=box, fontname=\"monospace\"];\n")
	for i, st := range scopes {
		if len(byScope[i]) == 0 {
			continue
		}
		fmt.Fprintf(&sb, "  subgraph cluster%d {\n", i)
		fmt.Fprintf(&sb, "    label=%s;\n", dotLabel(scopePath(st, s.st)))
		for _, n := range byScope[i] {
			fmt.Fprintf(&sb, "    n%d [label=%s];\n", n.id,
				dotLabel(n.d.in.b.key.String(), lifetime(n.d.in.b)+", "+n.phase))
		}
		sb.WriteString("  }\n")
	}
	// Edges last and outside every cluster: one declared inside a cluster is
	// drawn wrong when it crosses the boundary.
	for _, nodes := range byScope {
		for _, n := range nodes {
			for _, d := range n.deps {
				if to, ok := ids[d.in]; ok {
					fmt.Fprintf(&sb, "  n%d -> n%d;\n", n.id, to)
				}
				// An edge into a stopped scope, or one above the scope Graph
				// was called on, is dropped rather than given a node.
			}
		}
	}
	sb.WriteString("}\n")
	return sb.String()
}

// ---- rendering helpers -----------------------------------------------------

// inspect reads one instance's phase and edges together, in one critical
// section, and reports whether the instance is unbuilt, in which case what
// the binding declares stands in for the edges. Nothing is
// held across the recursion, so two scopes' mutexes are never held at once.
func (d dep) inspect() (phase string, deps []dep, fresh bool) {
	d.holder.mu.Lock()
	defer d.holder.mu.Unlock()
	return phaseWord(d.in), slices.Clone(d.in.deps), d.in.ph == phaseNew
}

// oneLine joins the lines of an error, which a node's line embeds.
var oneLine = strings.NewReplacer("\r\n", "; ", "\n", "; ", "\r", "; ")

// phaseWords names each phase but phaseFailed, which phaseWord spells with
// its error.
var phaseWords = [...]string{
	phaseNew:      "not built",
	phaseBuilding: "building",
	phaseBuilt:    "built",
	phaseStarting: "starting",
	phaseStarted:  "started",
	phaseStopped:  "stopped",
}

// phaseWord names where an instance is in its lifecycle, on one line, since
// it is part of a node's line. A failed instance always carries its error.
// Called with the owning state's mutex held.
func phaseWord(in *instance) string {
	if in.ph == phaseFailed {
		return "failed: " + oneLine.Replace(in.err.Error())
	}
	return phaseWords[in.ph]
}

// lifetime names how a binding is kept, in the words the API uses.
func lifetime(b *binding) string {
	life := "singleton"
	switch {
	case b.isValue:
		life = "value"
	case b.scoped:
		life = "scoped"
	}
	if b.group {
		life += " group member"
	}
	if b.inner != nil {
		life += " wrapper"
	}
	return life
}

// describe is one line of a tree: the service, where it lives, its phase and
// its registration site.
func describe(b *binding, holder *state, phase string) string {
	attrs := []string{lifetime(b) + " in " + holder.name}
	if b.eager {
		attrs = append(attrs, "eager")
	}
	attrs = append(attrs, phase)
	return fmt.Sprintf("%s: %s (provided at %s)", b.key, strings.Join(attrs, ", "), b.site)
}

// dependentsOf finds the built instances whose constructors resolved target.
// It searches from the container root, since a dependent lives in the scope
// that holds it or below, never above what it depends on.
func dependentsOf(from *state, target *instance) []dep {
	return startedWhere(from, func(in *instance) bool {
		return slices.ContainsFunc(in.deps, func(d dep) bool { return d.in == target })
	})
}

// startedWhere lists the built instances in from and every scope under it
// that keep reports, reading each under its holder's mutex.
func startedWhere(from *state, keep func(*instance) bool) []dep {
	var out []dep
	for _, st := range walkScopes(from) {
		st.mu.Lock()
		for _, in := range st.started {
			if keep(in) {
				out = append(out, dep{in: in, holder: st})
			}
		}
		st.mu.Unlock()
	}
	return out
}

// missersOf finds the built instances that asked about target's key and were
// answered before it was registered, so their values do not have it: a
// constructor told nothing provides the key, or one that read the group
// without this member. Both answers are about the chain as it stood, which is
// why they are reported and not rejected.
//
// It searches from the container root, as dependentsOf does, and counts only
// an asker whose chain reached the scope target was registered in: one that
// asked from a sibling branch was never going to see it.
func missersOf(from *state, target found) []dep {
	missed := func(in *instance) bool {
		if target.b.group {
			// Reported only when no read that reached the scope had the member:
			// a constructor may read a group twice, and the later read decides.
			reached, had := false, false
			for _, r := range in.reads {
				if r.k == target.b.key && r.from.descendsFrom(target.owner) {
					reached = true
					had = had || slices.Contains(r.seen, target.b)
				}
			}
			return reached && !had
		}
		// A miss means nothing on the chain served the key when it was asked,
		// so the registration came later. Unless the constructor went on to
		// resolve the key anyway — registering the default itself, say — in
		// which case its value has one and it missed nothing.
		return slices.ContainsFunc(in.declines, func(d decline) bool {
			return d.k == target.b.key && d.from.descendsFrom(target.owner)
		}) && !slices.ContainsFunc(in.deps, func(d dep) bool {
			return d.in.b.key == target.b.key
		})
	}
	return startedWhere(from, missed)
}

// walkScopes lists st and every scope under it, parents before children and
// in creation order, so a rendering is stable across runs.
func walkScopes(st *state) []*state {
	st.mu.Lock()
	children := slices.Clone(st.children)
	st.mu.Unlock()
	out := []*state{st}
	for _, c := range children {
		out = append(out, walkScopes(c)...)
	}
	return out
}

// root returns the topmost scope of this container.
func (st *state) root() *state {
	for st.parent != nil {
		st = st.parent
	}
	return st
}

// scopePath names st relative to from, so two scopes with the same name are
// told apart by where they hang.
func scopePath(st, from *state) string {
	var parts []string
	for ; st != nil; st = st.parent {
		parts = append(parts, st.name)
		if st == from {
			break
		}
	}
	slices.Reverse(parts)
	return strings.Join(parts, "/")
}

// dotEscape is what a DOT quoted string needs escaped inside it.
var dotEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// dotLabel quotes the parts as one DOT label, one per line. Scope names come
// from the caller, so they are escaped.
func dotLabel(parts ...string) string {
	esc := make([]string, len(parts))
	for i, p := range parts {
		esc[i] = dotEscape.Replace(p)
	}
	return `"` + strings.Join(esc, `\n`) + `"`
}

// Modules renders the modules registered into this scope and its ancestors:
// what each provides, what it needs and which module serves it, what it
// wraps, and which of its constructors are closures whose needs are unknown
// until they run. A need only a resolving scope can provide is reported as
// owed, as Validate reports it. A dependency a module serves for itself is
// left out. Registrations made outside any module are grouped as "registered
// directly".
//
// Like Explain, it builds nothing and commits pending registrations as a
// resolution would, so a configuration this scope would reject is reported
// by the same panic.
func (s *Scope) Modules() string {
	var live []found
	for _, st := range s.st.frozenChain() {
		for _, b := range st.live() {
			live = append(live, found{b, st})
		}
	}
	r := modulesReport{byName: map[string]*moduleReport{}, names: keyNames(live)}
	for _, f := range live {
		r.add(f.b, f.b.holderIn(f.owner, s.st))
	}
	return r.String()
}

// modulesReport is what Modules renders: one report per module, in the order
// the modules first appear, and the name each key is written with.
type modulesReport struct {
	order  []*moduleReport
	byName map[string]*moduleReport
	names  map[reflect.Type]string
}

// moduleReport is one module's lines, by section.
type moduleReport struct {
	name                              string
	provides, needs, wraps, unchecked []string
}

// keyNames names every key the report mentions as code names it,
// storage.Store rather than its import path, unless another key would read
// the same, as math/rand's Rand and math/rand/v2's do: those keep the path.
func keyNames(live []found) map[reflect.Type]string {
	spelled := map[string][]reflect.Type{}
	note := func(t reflect.Type) {
		if !slices.Contains(spelled[t.String()], t) {
			spelled[t.String()] = append(spelled[t.String()], t)
		}
	}
	for _, f := range live {
		note(f.b.key.t)
		for _, w := range f.b.wants {
			note(w.k.t)
		}
	}
	names := map[reflect.Type]string{}
	for short, ts := range spelled {
		for _, t := range ts {
			names[t] = short
			if len(ts) > 1 {
				names[t] = typeName(t)
			}
		}
	}
	return names
}

// add puts b in its module's report: what it provides or wraps, and where
// each dependency it declares is served from, looked up from holder as the
// build would.
func (r *modulesReport) add(b *binding, holder *state) {
	label := moduleLabel(b)
	m := r.byName[label]
	if m == nil {
		m = &moduleReport{name: label}
		r.byName[label] = m
		r.order = append(r.order, m)
	}
	name := r.names[b.key.t]
	if b.inner != nil {
		addOnce(&m.wraps, name+" ← "+moduleLabel(b.inner))
	} else {
		addOnce(&m.provides, name)
	}
	switch {
	case b.isValue:
		return
	case !b.declares:
		addOnce(&m.unchecked, name)
		return
	}
	for _, w := range b.wants {
		if line, ok := r.needLine(b, w, holder); ok {
			addOnce(&m.needs, line)
		}
	}
}

// needLine is the line w adds under b's needs, or false for a dependency b's
// module serves for itself.
func (r *modulesReport) needLine(b *binding, w want, holder *state) (string, bool) {
	name := r.names[w.k.t]
	if w.kind == wantGroup {
		// A group is a set, not one registration, and every member names its
		// own module under "provides".
		return "all of " + name, true
	}
	to, _ := holder.lookup(w.k)
	var from string
	switch {
	case to == nil && w.kind == wantOptional:
		from = "not provided, optional"
	case to == nil && b.scoped:
		from = "owed to a resolving scope"
	case to == nil:
		from = "not provided"
	case moduleLabel(to) == moduleLabel(b):
		return "", false // the module's own business
	default:
		from = moduleLabel(to)
	}
	return name + " ← " + from, true
}

// addOnce appends line unless the section has it: a key is listed under
// provides and again under unchecked, so the dedupe is per section.
func addOnce(section *[]string, line string) {
	if !slices.Contains(*section, line) {
		*section = append(*section, line)
	}
}

func (r *modulesReport) String() string {
	var sb strings.Builder
	for _, m := range r.order {
		sb.WriteString(m.name + "\n")
		if len(m.provides) > 0 {
			writeSection(&sb, "provides", strings.Join(m.provides, ", "))
		}
		writeSection(&sb, "wraps", m.wraps...)
		writeSection(&sb, "needs", m.needs...)
		if len(m.unchecked) > 0 {
			writeSection(&sb, "unchecked", strings.Join(m.unchecked, ", ")+" (closures: needs known when they run)")
		}
	}
	return sb.String()
}

// writeSection writes one line per entry, naming the section on the first.
func writeSection(sb *strings.Builder, label string, lines ...string) {
	for _, l := range lines {
		fmt.Fprintf(sb, "  %-10s %s\n", label, l)
		label = ""
	}
}

// moduleLabel names the module a binding was registered from, or says that
// there was none.
func moduleLabel(b *binding) string {
	if b.module == "" {
		return "registered directly"
	}
	return b.module
}
