package di_test

// Tests for the recorded dependency graph and the two renderings of it.
//
// Explain output is compared whole rather than by substring, because the
// shape of the tree is most of what it is for. compact drops the two things
// that cannot be written down in a test: the registration site, which is an
// absolute path, and the package qualifier, which is the same on every line.

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.yandex/di"
)

type (
	xA     struct{}
	xB     struct{}
	xC     struct{}
	xD     struct{}
	xCfg   struct{ dsn string }
	xPlate struct{ n int }
	xOpt   struct{} // asked for optionally, and provided late or not at all
)

var explainSite = regexp.MustCompile(` \(provided at [^)]*\)`)

func compact(s string) string {
	s = explainSite.ReplaceAllString(s, "")
	return strings.ReplaceAll(s, "golang.yandex/di_test.", "")
}

func wantExplain(t *testing.T, got, want string) {
	t.Helper()
	if compact(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", compact(got), want)
	}
}

// A constructor's dependencies are recorded as it resolves them, so the tree
// is the shape of the graph that was actually built.
func TestExplainTree(t *testing.T) {
	s := di.New()
	s.Value(xCfg{dsn: "pg://x"})
	s.Provide(func(sc *di.Scope) *xD { _ = sc.Get[xCfg](); return &xD{} })
	s.Provide(func(sc *di.Scope) *xC { _ = sc.Get[*xD](); return &xC{} })
	s.Provide(func(sc *di.Scope) *xB { _ = sc.Get[*xC](); return &xB{} })
	s.Get[*xB]()

	wantExplain(t, s.Explain[*xB](), `*xB: singleton in root, built
└── *xC: singleton in root, built
    └── *xD: singleton in root, built
        └── xCfg: value in root, built
`)
}

// A dependency reached twice is expanded once. Without that a diamond is
// drawn twice, and a deep one exponentially.
func TestExplainDiamondIsExpandedOnce(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) *xC { _ = sc.Get[*xD](); return &xC{} })
	s.Provide(func(sc *di.Scope) *xB { _ = sc.Get[*xD](); return &xB{} })
	s.Provide(func(sc *di.Scope) *xA { _ = sc.Get[*xB](); _ = sc.Get[*xC](); return &xA{} })
	s.Get[*xA]()

	wantExplain(t, s.Explain[*xA](), `*xA: singleton in root, built
├── *xB: singleton in root, built
│   └── *xD: singleton in root, built
└── *xC: singleton in root, built
    └── *xD: see above
`)
}

// The instances that needed a service are as much of an answer as the ones it
// needed, and they are the half a build order cannot give.
func TestExplainNamesWhatNeededIt(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) *xC { _ = sc.Get[*xD](); return &xC{} })
	s.Provide(func(sc *di.Scope) *xB { _ = sc.Get[*xD](); return &xB{} })
	s.Get[*xB]()
	s.Get[*xC]()

	wantExplain(t, s.Explain[*xD](), `*xD: singleton in root, built
needed by: *xB in root, *xC in root
`)
}

func TestExplainNotProvided(t *testing.T) {
	wantExplain(t, di.New().Explain[*xA](), "*xA: not provided\n")
}

// Explain resolves nothing: a service that has not been built is reported
// with its registration and left alone.
func TestExplainDoesNotBuild(t *testing.T) {
	var builds atomic.Int32
	s := di.New()
	s.Provide(func(*di.Scope) *xA { builds.Add(1); return &xA{} })

	wantExplain(t, s.Explain[*xA](), "*xA: singleton in root, not built\n")
	if builds.Load() != 0 {
		t.Fatalf("Explain ran the constructor %d times", builds.Load())
	}
}

// Eagerness is registration, not lifecycle, and it is half the answer to why
// a service exists at all.
func TestExplainReportsEagerAndStarted(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xA { return &xA{} }).Eager().
		OnStart(func(context.Context, *xA) error { return nil })
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantExplain(t, s.Explain[*xA](), "*xA: singleton in root, eager, started\n")
}

// A Scoped instance is named by the scope holding it, and what it resolved
// from an outer scope by that scope.
func TestExplainScopedNamesEachHolder(t *testing.T) {
	root := di.New()
	root.Provide(func(*di.Scope) *xD { return &xD{} })
	root.Provide(func(sc *di.Scope) *xA { _ = sc.Get[*xD](); return &xA{} }).Scoped()

	req := root.Child("request")
	req.Get[*xA]()

	wantExplain(t, req.Explain[*xA](), `*xA: scoped in request, built
└── *xD: singleton in root, built
`)
	// The same binding from a scope that never resolved it has no instance.
	other := root.Child("other")
	wantExplain(t, other.Explain[*xA](), "*xA: scoped in other, not built\n")
}

// A failed build is exactly when the question gets asked, so the instance is
// reported with the error it cached rather than as absent.
func TestExplainReportsAFailedBuild(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xA { panic("boom") })
	if _, err := s.Resolve[*xA](); err == nil {
		t.Fatal("expected the constructor panic to surface")
	}
	got := compact(s.Explain[*xA]())
	if !strings.HasPrefix(got, "*xA: singleton in root, failed: ") || !strings.Contains(got, "boom") {
		t.Fatalf("got %q", got)
	}
	// It never became an instance the scope holds, so the graph has no node.
	if strings.Contains(s.Graph(), "xA") {
		t.Fatalf("a failed build appears in the graph:\n%s", s.Graph())
	}
}

// A key served only by a group still resolves, through All, so reporting it
// as not provided would be a lie. Each member is explained in turn.
func TestExplainGroupMembers(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) xPlate { _ = sc.Get[*xD](); return xPlate{1} }).Group()
	s.Provide(func(*di.Scope) xPlate { return xPlate{2} }).Group()
	_ = s.All[xPlate]()

	wantExplain(t, s.Explain[xPlate](), `xPlate: singleton group member in root, built
└── *xD: singleton in root, built

xPlate: singleton group member in root, built
`)
}

// An optional dependency wired after its consumer was built is reported the
// same way a late group member is: the value keeps the answer it got, and
// Explain names it. (fx review)
func TestExplainReportsAnOptionalWiredTooLate(t *testing.T) {
	s := di.New()
	s.Provide(func(sc *di.Scope) *xD { _, _ = sc.Maybe[*xOpt](); return &xD{} })
	_ = s.Get[*xD]()

	s.Value(&xOpt{})
	wantExplain(t, s.Explain[*xOpt](), `*xOpt: value in root, not built
missed by: *xD in root
`)
}

// The report is about what a value holds, not about what was registered when,
// so a key that arrived while the build ran is reported too: the constructor
// had already been told there was none. (fx review)
func TestExplainReportsAKeyThatArrivedDuringTheBuild(t *testing.T) {
	s := di.New()
	s.Provide(func(sc *di.Scope) *xD {
		_, _ = sc.Maybe[*xOpt]() // the answer this value keeps
		sc.Value(&xOpt{})
		return &xD{}
	})
	_ = s.Get[*xD]()

	if got := compact(s.Explain[*xOpt]()); !strings.Contains(got, "missed by: *xD in root") {
		t.Fatalf("the value that missed it is not reported:\n%s", got)
	}
}

// A constructor that registers the default itself has a value for the key, so
// it missed nothing: "needed by" and "missed by" must never name one instance
// for one key. (fx review)
func TestExplainReportsNoMissWhenTheAskerGotItAnyway(t *testing.T) {
	s := di.New()
	s.Provide(func(sc *di.Scope) *xD {
		if _, ok := sc.Maybe[*xOpt](); !ok {
			sc.Value(&xOpt{}) // register-a-default-if-absent, inside a build
		}
		_ = sc.Get[*xOpt]()
		return &xD{}
	})
	_ = s.Get[*xD]()

	wantExplain(t, s.Explain[*xOpt](), `*xOpt: value in root, built
needed by: *xD in root
`)
}

// Likewise for a group read twice: the later read decides, so a member the
// constructor did get is not reported against it. (fx review)
func TestExplainReportsNoMissWhenALaterReadSawIt(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) xPlate { return xPlate{1} }).Group()
	s.Provide(func(sc *di.Scope) *xD {
		_ = sc.All[xPlate]() // sees one member
		sc.Provide(func(*di.Scope) xPlate { return xPlate{2} }).Group()
		if got := sc.All[xPlate](); len(got) != 2 {
			t.Fatalf("the second read saw %d members", len(got))
		}
		return &xD{}
	})
	_ = s.Get[*xD]()

	if got := compact(s.Explain[xPlate]()); strings.Contains(got, "missed by") {
		t.Fatalf("a member the later read saw was reported as missed:\n%s", got)
	}
}

// A build that failed holds nothing, so its miss is nobody's answer. (fx review)
func TestExplainReportsNoMissForAFailedBuild(t *testing.T) {
	s := di.New()
	s.Provide(func(sc *di.Scope) *xD {
		_, _ = sc.Maybe[*xOpt]()
		_ = sc.Get[*xA]() // nothing provides *xA: the build fails
		return &xD{}
	})
	if _, err := s.Resolve[*xD](); err == nil {
		t.Fatal("expected the build to fail")
	}

	s.Value(&xOpt{})
	if got := s.Explain[*xOpt](); strings.Contains(got, "missed by") {
		t.Fatalf("a failed build was reported as missing it:\n%s", got)
	}
}

// Only an asker whose chain reached the scope the key was registered in
// missed it: a sibling branch was never going to see it, and an asker below
// it was. (fx review)
func TestExplainMissedOptionalFollowsTheChain(t *testing.T) {
	root := di.New()
	root.Provide(func(sc *di.Scope) *xD { _, _ = sc.Maybe[*xOpt](); return &xD{} }).Scoped()
	sibling := root.Child("sibling")
	_ = sibling.Get[*xD]() // asks from the sibling branch

	other := root.Child("other")
	other.Value(&xOpt{})
	if got := compact(other.Explain[*xOpt]()); strings.Contains(got, "missed by") {
		t.Fatalf("a sibling branch's ask was reported as a miss:\n%s", got)
	}

	root.Value(&xOpt{})
	if got := compact(root.Explain[*xOpt]()); !strings.Contains(got, "missed by: *xD in sibling") {
		t.Fatalf("the asker below the scope was not reported:\n%s", got)
	}
}

// A group grows by design, so a member registered after something read the
// group is not rejected. Explain says who missed it, which is the answer to
// why a member that looks registered is not serving. (fx review)
func TestExplainReportsAMemberReadTooLate(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) xPlate { return xPlate{1} }).Group()
	s.Provide(func(sc *di.Scope) *xD { _ = sc.All[xPlate](); return &xD{} })
	_ = s.Get[*xD]()

	s.Provide(func(*di.Scope) xPlate { return xPlate{2} }).Group()

	wantExplain(t, s.Explain[xPlate](), `xPlate: singleton group member in root, built
needed by: *xD in root

xPlate: singleton group member in root, not built
missed by: *xD in root
`)
}

// The member that was there when the group was read is not reported, and
// neither is a reader that arrived after the member. (fx review)
func TestExplainReportsNoMemberReadInTime(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) xPlate { return xPlate{1} }).Group()
	s.Provide(func(*di.Scope) xPlate { return xPlate{2} }).Group()
	s.Provide(func(sc *di.Scope) *xD { _ = sc.All[xPlate](); return &xD{} })
	_ = s.Get[*xD]()

	if got := s.Explain[xPlate](); strings.Contains(got, "missed by") {
		t.Fatalf("a member read in time was reported as missed:\n%s", got)
	}
}

// A read from a sibling branch was never going to see the member, so it is
// not a miss; a read from below the member's scope is. (fx review)
func TestExplainMissersAreOnlyReadersThatReachedTheScope(t *testing.T) {
	root := di.New()
	root.Provide(func(sc *di.Scope) *xD { _ = sc.All[xPlate](); return &xD{} }).Scoped()
	sibling := root.Child("sibling")
	sibling.Provide(func(*di.Scope) xPlate { return xPlate{1} }).Group()
	_ = sibling.Get[*xD]() // reads the group from the sibling branch

	other := root.Child("other")
	other.Provide(func(*di.Scope) xPlate { return xPlate{2} }).Group()
	if got := compact(other.Explain[xPlate]()); strings.Contains(got, "missed by") {
		t.Fatalf("a sibling branch's read was reported as a miss:\n%s", got)
	}

	// The same reader, against a member in the scope it read through.
	root.Provide(func(*di.Scope) xPlate { return xPlate{3} }).Group()
	if got := compact(root.Explain[xPlate]()); !strings.Contains(got, "missed by: *xD in sibling") {
		t.Fatalf("the reader below the member's scope was not reported:\n%s", got)
	}
}

// A plain registration and a group of the same type are different bindings.
// Explain shows both, because Get and All each resolve one of them.
func TestExplainPlainBindingAndGroupTogether(t *testing.T) {
	s := di.New()
	s.Value(xPlate{9})
	s.Provide(func(*di.Scope) xPlate { return xPlate{1} }).Group()
	s.Get[xPlate]()
	_ = s.All[xPlate]()

	wantExplain(t, s.Explain[xPlate](), `xPlate: value in root, built

xPlate: singleton group member in root, built
`)
}

// One edge per distinct dependency, however many times it was asked for.
func TestEdgesAreRecordedOnce(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) *xA {
		for range 5 {
			_ = sc.Get[*xD]()
		}
		return &xA{}
	})
	s.Get[*xA]()

	wantExplain(t, s.Explain[*xA](), `*xA: singleton in root, built
└── *xD: singleton in root, built
`)
}

// A Get made outside a constructor has nobody to tell, which is what keeps
// the recording off the warm path.
func TestNoEdgeForATopLevelGet(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(*di.Scope) *xA { return &xA{} })
	s.Get[*xD]()
	s.Get[*xA]()
	s.Get[*xD]()

	if strings.Contains(s.Graph(), "->") {
		t.Fatalf("a top-level Get recorded an edge:\n%s", s.Graph())
	}
}

// A resolution through a Scope a constructor kept is a new path, so it is not
// recorded as a dependency, by the same rule that stops it being a cycle.
func TestNoEdgeThroughAScopeKeptPastItsConstructor(t *testing.T) {
	s := di.New()
	var kept *di.Scope
	s.Provide(func(sc *di.Scope) *xA { kept = sc; return &xA{} })
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Get[*xA]()
	_ = kept.Get[*xD]()

	wantExplain(t, s.Explain[*xA](), "*xA: singleton in root, built\n")
}

// A constructor resolving from several goroutines lands its edges on one
// instance concurrently. Run with -race; the order is not fixed, so only the
// set is checked.
func TestEdgesFromGoroutinesInsideAConstructor(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xB { return &xB{} })
	s.Provide(func(*di.Scope) *xC { return &xC{} })
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) *xA {
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() { _, _ = sc.Resolve[*xB]() })
			wg.Go(func() { _, _ = sc.Resolve[*xC]() })
			wg.Go(func() { _, _ = sc.Resolve[*xD]() })
		}
		wg.Wait()
		return &xA{}
	})
	s.Get[*xA]()

	lines := strings.Split(strings.TrimSuffix(compact(s.Explain[*xA]()), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want the root and three dependencies, got:\n%s", strings.Join(lines, "\n"))
	}
	for _, want := range []string{"*xB", "*xC", "*xD"} {
		if !strings.Contains(compact(s.Explain[*xA]()), want+": singleton in root, built") {
			t.Fatalf("%s missing:\n%s", want, compact(s.Explain[*xA]()))
		}
	}
}

// One box per instance, one cluster per scope that holds any, and an arrow
// for every recorded edge.
func TestGraphClustersScopesAndDrawsEdges(t *testing.T) {
	root := di.New()
	root.Provide(func(*di.Scope) *xD { return &xD{} })
	root.Provide(func(sc *di.Scope) *xA { _ = sc.Get[*xD](); return &xA{} }).Scoped()
	req := root.Child("request")
	req.Get[*xA]()

	want := `digraph di {
  rankdir=LR;
  node [shape=box, fontname="monospace"];
  subgraph cluster0 {
    label="root";
    n0 [label="*xD\nsingleton, built"];
  }
  subgraph cluster1 {
    label="root/request";
    n1 [label="*xA\nscoped, built"];
  }
  n1 -> n0;
}
`
	if got := compact(root.Graph()); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Nodes are numbered by scope creation order and then build order, so the
// same run of the same program renders the same document.
func TestGraphIsDeterministic(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) *xC { _ = sc.Get[*xD](); return &xC{} })
	s.Provide(func(sc *di.Scope) *xB { _ = sc.Get[*xC](); return &xB{} })
	s.Get[*xB]()
	first := s.Graph()
	for range 20 {
		if got := s.Graph(); got != first {
			t.Fatalf("Graph differs between calls:\n%s\n%s", first, got)
		}
	}
}

func TestGraphOfAnEmptyScope(t *testing.T) {
	want := "digraph di {\n  rankdir=LR;\n  node [shape=box, fontname=\"monospace\"];\n}\n"
	if got := di.New().Graph(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Graph reads and changes nothing, so a rejected configuration is not its
// business. Explain looks a key up, which commits the pending registrations,
// so it reports the rejection as a resolution would.
func TestGraphDoesNotCommitRegistrationsButExplainDoes(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xA { return &xA{} }).Scoped().Eager() // cannot be honoured

	if got := s.Graph(); !strings.HasPrefix(got, "digraph di {") {
		t.Fatalf("Graph did not render a pending rejection scope: %q", got)
	}
	mustPanic(t, "does not apply to a Scoped binding", func() { _ = s.Explain[*xA]() })
}

// A stopped scope holds no instances, so it contributes none.
func TestGraphAfterStop(t *testing.T) {
	s := di.New()
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Get[*xD]()
	if !strings.Contains(s.Graph(), "xD") {
		t.Fatal("the built instance is missing before Stop")
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.Graph(), "xD") {
		t.Fatalf("a stopped scope still reports instances:\n%s", s.Graph())
	}
}

// Scope names come from the caller, so a quote in one must not end the DOT
// label it is written into.
func TestGraphEscapesScopeNames(t *testing.T) {
	root := di.New()
	root.Provide(func(*di.Scope) *xD { return &xD{} }).Scoped()
	kid := root.Child(`we"ird\one`)
	kid.Get[*xD]()
	if !strings.Contains(root.Graph(), `label="root/we\"ird\\one"`) {
		t.Fatalf("scope name not escaped:\n%s", root.Graph())
	}
}

// Explain and Graph are read-only, so a hook may call them while the scope is
// winding down without waiting for anything.
func TestExplainAndGraphFromInsideAHook(t *testing.T) {
	s := di.New()
	var seen string
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) *xA { _ = sc.Get[*xD](); return &xA{} }).
		OnStop(func(context.Context, *xA) error {
			seen = compact(s.Explain[*xA]()) + s.Graph()
			return nil
		})
	s.Get[*xA]()
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen, "*xA: singleton in root, stopped") {
		t.Fatalf("a hook did not see its own instance stopping:\n%s", seen)
	}
	if !strings.Contains(seen, "*xD") {
		t.Fatalf("a hook did not see the graph:\n%s", seen)
	}
}

// Explain from inside the constructor of the very thing being explained must
// not wait for the build it is part of.
func TestExplainFromInsideAConstructor(t *testing.T) {
	s := di.New()
	var seen string
	s.Provide(func(*di.Scope) *xD { return &xD{} })
	s.Provide(func(sc *di.Scope) *xA {
		_ = sc.Get[*xD]()
		seen = compact(sc.Explain[*xA]())
		return &xA{}
	})
	done := make(chan struct{})
	go func() { defer close(done); s.Get[*xA]() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Explain from inside a constructor did not return")
	}
	if !strings.HasPrefix(seen, "*xA: singleton in root, building") {
		t.Fatalf("got %q", seen)
	}
}

// An error a hook returns is not a wiring failure, so the shapes above must
// not have changed what Resolve reports.
func TestExplainLeavesResolutionAlone(t *testing.T) {
	s := di.New()
	s.Provide(func(sc *di.Scope) *xA { _ = sc.Get[*xD](); return &xA{} })
	_, err := s.Resolve[*xA]()
	if !errors.Is(err, di.ErrNotProvided) {
		t.Fatalf("got %v", err)
	}
}

// ---- declared edges --------------------------------------------------------

type (
	xReq  struct{}
	xUser struct{}
	xSvc  struct{}
)

func newXD(xCfg) *xD            { return &xD{} }
func newXC(*xD) *xC             { return &xC{} }
func newXB(*xC) *xB             { return &xB{} }
func newXUser(*xReq) *xUser     { return &xUser{} }
func newXSvc(*xC, *xUser) *xSvc { return &xSvc{} }

// A Wire binding that has not been built has no recorded tree, but it has
// declared one: drawn dashed, down to what is not provided at all.
func TestExplainDrawsDeclaredEdges(t *testing.T) {
	s := di.New()
	s.Value(xCfg{})
	s.Wire[*xD](newXD)
	s.Wire[*xC](newXC)
	s.Wire[*xB](newXB)
	s.Wire[*xSvc](newXSvc) // *xUser is not provided

	wantExplain(t, s.Explain[*xSvc](), `*xSvc: singleton in root, not built
├╌╌ *xC: singleton in root, not built
│   └╌╌ *xD: singleton in root, not built
│       └╌╌ xCfg: value in root, not built
└╌╌ *xUser: not provided
`)
	wantExplain(t, s.Explain[*xC](), `*xC: singleton in root, not built
└╌╌ *xD: singleton in root, not built
    └╌╌ xCfg: value in root, not built
declared by: *xB in root, *xSvc in root
`)
}

// Where a declared edge reaches something already built, the recorded tree
// takes over: solid below that point, and what has needed it is the built
// dependents plus the unbuilt declarers.
func TestExplainDeclaredEdgesMeetTheBuiltGraph(t *testing.T) {
	s := di.New()
	s.Value(xCfg{})
	s.Wire[*xD](newXD)
	s.Wire[*xC](newXC)
	s.Wire[*xB](newXB)
	s.Get[*xC]()

	wantExplain(t, s.Explain[*xB](), `*xB: singleton in root, not built
└╌╌ *xC: singleton in root, built
    └── *xD: singleton in root, built
        └── xCfg: value in root, built
`)
	wantExplain(t, s.Explain[*xD](), `*xD: singleton in root, built
└── xCfg: value in root, built
needed by: *xC in root
`)
	wantExplain(t, s.Explain[*xC](), `*xC: singleton in root, built
└── *xD: singleton in root, built
    └── xCfg: value in root, built
declared by: *xB in root
`)
}

// A closure declares nothing, so a declared edge that reaches one ends there.
func TestExplainDeclaredEdgeEndsAtAClosure(t *testing.T) {
	s := di.New()
	s.Provide(func(sc *di.Scope) *xC { _ = sc.Get[*xD](); return &xC{} })
	s.Wire[*xB](newXB)
	wantExplain(t, s.Explain[*xB](), `*xB: singleton in root, not built
└╌╌ *xC: singleton in root, not built
`)
}

// A declared cycle, which Validate reports, is drawn once and closed with
// "see above" rather than followed forever; a diamond is drawn once too.
func TestExplainDeclaredCycleAndDiamondAreDrawnOnce(t *testing.T) {
	s := di.New()
	s.Wire[*xA](func(*xB) *xA { return &xA{} })
	s.Wire[*xB](func(*xA) *xB { return &xB{} })
	wantExplain(t, s.Explain[*xA](), `*xA: singleton in root, not built
└╌╌ *xB: singleton in root, not built
    └╌╌ *xA: see above
declared by: *xB in root
`)

	d := di.New()
	d.Wire[*xD](func() *xD { return &xD{} })
	d.Wire[*xC](newXC)
	d.Wire[*xB](func(*xC, *xD) *xB { return &xB{} })
	wantExplain(t, d.Explain[*xB](), `*xB: singleton in root, not built
├╌╌ *xC: singleton in root, not built
│   └╌╌ *xD: singleton in root, not built
└╌╌ *xD: see above
`)
}

// A Scoped binding's declared edges are looked up from the scope asking, as
// its build would be: the request scope provides what the root cannot.
func TestExplainDeclaredEdgesOfAScopedBindingFollowTheScope(t *testing.T) {
	root := di.New()
	root.Wire[*xUser](newXUser).Scoped()
	wantExplain(t, root.Explain[*xUser](), `*xUser: scoped in root, not built
└╌╌ *xReq: not provided
`)
	req := root.Child("request")
	req.Value(&xReq{})
	wantExplain(t, req.Explain[*xUser](), `*xUser: scoped in request, not built
└╌╌ *xReq: value in request, not built
`)
	req.Get[*xUser]()
	wantExplain(t, req.Explain[*xUser](), `*xUser: scoped in request, built
└── *xReq: value in request, built
`)
}

// A declared node is a binding in the scope it would be built in, as in
// Validate: a Scoped binding reached under two holders is drawn under both,
// and a repeat names its holder. Keyed by binding alone, the root branch,
// where *xReq is missing, read "see above". (readability review)
func TestExplainDeclaredScopedBindingIsDrawnPerHolder(t *testing.T) {
	root := di.New()
	root.Wire[*xUser](newXUser).Scoped()
	root.Wire[*xC](func(*xUser) *xC { return &xC{} })
	root.Wire[*xD](func(*xUser) *xD { return &xD{} })
	req := root.Child("request")
	req.Value(&xReq{})
	req.Wire[*xB](func(*xUser) *xB { return &xB{} }).Scoped()
	req.Wire[*xSvc](func(*xUser, *xB, *xC, *xD) *xSvc { return &xSvc{} })

	wantExplain(t, req.Explain[*xSvc](), `*xSvc: singleton in request, not built
├╌╌ *xUser: scoped in request, not built
│   └╌╌ *xReq: value in request, not built
├╌╌ *xB: scoped in request, not built
│   └╌╌ *xUser in request: see above
├╌╌ *xC: singleton in root, not built
│   └╌╌ *xUser: scoped in root, not built
│       └╌╌ *xReq: not provided
└╌╌ *xD: singleton in root, not built
    └╌╌ *xUser in root: see above
`)
	if err := req.Validate().Err(); !errors.Is(err, di.ErrNotProvided) {
		t.Fatalf("Validate: got %v, want the *xReq the root cannot provide", err)
	}
}

// Declared edges are drawn from what is registered, and drawing them builds
// nothing and commits nothing in a descendant.
func TestExplainDeclaredEdgesBuildNothing(t *testing.T) {
	var builds atomic.Int32
	s := di.New()
	s.Wire[*xD](func() *xD { builds.Add(1); return &xD{} })
	s.Wire[*xC](newXC)
	child := s.Child("child")
	child.Wire[*xB](newXB)
	child.Wire[*xB](newXB) // a collision, pending in the child, not this scope's to reject
	_ = s.Explain[*xC]()
	_ = s.Explain[*xD]()
	if builds.Load() != 0 {
		t.Fatalf("Explain ran a Wire constructor %d times", builds.Load())
	}
}

// A Needs parameter is part of the declared graph, so Explain draws it
// before anything is built: a group member by member, and an optional as
// what it is. (fx review)

type xRoute struct{}
type xTracer struct{}
type xRouter struct{}

func newXRouter([]xRoute, *xTracer) *xRouter { return &xRouter{} }

func TestExplainDrawsNeeds(t *testing.T) {
	s := di.New()
	s.Wire[xRoute](func() xRoute { return xRoute{} }).Group()
	s.Wire[xRoute](func(*xD) xRoute { return xRoute{} }).Group()
	s.Wire[*xD](func() *xD { return &xD{} })
	s.Wire[*xRouter](newXRouter).Needs(di.AllOf[xRoute](), di.Optional[*xTracer]())

	wantExplain(t, s.Explain[*xRouter](), `*xRouter: singleton in root, not built
├╌╌ xRoute: singleton group member in root, not built
├╌╌ xRoute: singleton group member in root, not built
│   └╌╌ *xD: singleton in root, not built
└╌╌ *xTracer: not provided, optional
`)
}

// Built, the recorded tree shows what it actually resolved, and the group
// member is a dependency like any other. (fx review)
func TestExplainNeedsOnceBuilt(t *testing.T) {
	s := di.New()
	s.Wire[xRoute](func() xRoute { return xRoute{} }).Group()
	s.Wire[*xRouter](newXRouter).Needs(di.AllOf[xRoute](), di.Optional[*xTracer]())
	_ = s.Get[*xRouter]()

	wantExplain(t, s.Explain[*xRouter](), `*xRouter: singleton in root, built
└── xRoute: singleton group member in root, built
`)
}

// A key and the group for that key are different bindings, so a declared
// AllOf reaches the members and not what the index serves. Getting that wrong
// put "declared by" on a registration the consumer never resolves, and left
// the members with none. (fx review)
func TestExplainDeclaredGroupReachesTheMembers(t *testing.T) {
	s := di.New()
	s.Wire[xRoute](func() xRoute { return xRoute{} })         // plain: not a member
	s.Wire[xRoute](func() xRoute { return xRoute{} }).Group() // the member
	s.Wire[*xRouter](newXRouter).Needs(di.AllOf[xRoute](), di.Optional[*xTracer]())

	wantExplain(t, s.Explain[xRoute](), `xRoute: singleton in root, not built

xRoute: singleton group member in root, not built
declared by: *xRouter in root
`)
}

// A Scoped declarer is built in the scope that resolves it, so from a request
// scope it declares the request it would be given there. Looked up from the
// root, where it was registered, it declared nothing. One the request scope
// shadows is not built there and declares nothing for it. (pre-1.0 review)
func TestExplainDeclaredByAScopedDeclarerFollowsTheScope(t *testing.T) {
	root := di.New()
	root.Wire[*xUser](newXUser).Scoped()
	req := root.Child("request")
	req.Value(&xReq{})
	wantExplain(t, req.Explain[*xReq](), `*xReq: value in request, not built
declared by: *xUser in request
`)
	req.Get[*xUser]()
	wantExplain(t, req.Explain[*xReq](), `*xReq: value in request, built
needed by: *xUser in request
`)

	own := root.Child("own")
	own.Value(&xReq{})
	own.Wire[*xUser](func() *xUser { return &xUser{} }).Scoped()
	wantExplain(t, own.Explain[*xReq](), `*xReq: value in own, not built
`)

	// Built in one request scope, the declarer is still unbuilt in another.
	app := di.New()
	app.Value(&xReq{})
	app.Wire[*xUser](newXUser).Scoped()
	app.Child("one").Get[*xUser]()
	wantExplain(t, app.Child("two").Explain[*xReq](), `*xReq: value in root, built
needed by: *xUser in one
declared by: *xUser in two
`)
}

// A node is one line however many lines its error has: the newlines of
// errors.Join broke the tree. (pre-1.0 review)
func TestExplainKeepsAFailedNodeOnOneLine(t *testing.T) {
	s := di.New()
	s.Wire[*xD](func() (*xD, error) { return nil, errors.Join(errors.New("first"), errors.New("second")) })
	s.Wire[*xC](newXC)
	if _, err := s.Resolve[*xC](); err == nil {
		t.Fatal("want the build to fail")
	}
	wantExplain(t, s.Explain[*xC](), `*xC: singleton in root, failed: di: building *xC: di: building *xD: first; second
`)

	r := di.New()
	r.Wire[*xD](func() (*xD, error) { return nil, errors.New("first\r\nsecond\rthird") })
	_, _ = r.Resolve[*xD]()
	wantExplain(t, r.Explain[*xD](), `*xD: singleton in root, failed: di: building *xD: first; second; third
`)
}
