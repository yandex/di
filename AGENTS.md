# Working on `golang.yandex/di`

This dependency injection container uses Go 1.27+ generic methods. Keep the
root module free of external dependencies. Use built-ins and standard library
functions instead of reimplementing them. Keep comments short: state the
invariant, not the edit history.

Read [the design and source map](docs/DESIGN.md) before changing resolution or
lifecycle behavior. Update it when the model changes. Record library behavior
changes in [CHANGELOG.md](CHANGELOG.md), not docs-only or site-only edits.

## Invariants

- A singleton belongs to the registering scope; a `Scoped` instance belongs to
  the resolving scope. Identify a resolution by binding **and** holder.
- `freeze` validates the whole pending batch on copies, then publishes an
  immutable registry. A failed batch must leave the registry untouched.
- Keep warm singleton reads free of locks in the owning scope. Change `ph`,
  `err` or `settled` under the holder's mutex and call `refresh` before unlocking.
  Take the state mutex before `graph.mu`, never the reverse.
- Keep `StartTimeout` off the scope and worker contexts. Run hooks through
  `callHook` so a panic becomes a reported failure. A hook must never call
  `Stop` on its own scope or an ancestor. Use `Shutdown` to signal `Run`.
- Drain before stopping. Release children before parents and instances in
  reverse build order. A deadline limits the wait, not the cleanup owed.
  Never run `OnStop` while the instance's drain hook or worker is still running.

## Verification

- Quick check: `go test -race -count=1 ./...` from the root. Before finishing,
  run the [full gate](CONTRIBUTING.md#development), then review the diff and
  address findings. For resolution or teardown changes, run both fuzz targets.
- Hand-written tests alone must cover every statement on every run.
  `TestMachine*`, `TestProperty*` and `FuzzMachine*` don't count toward coverage.
- Use `t.Context()` in tests. Control races with channels or `testing/synctest`,
  not sleeps. Verify regression tests fail before the fix and pass afterward.
- Root `./...` skips `digrpc/`, `examples/` and `benchmarks/`. Run the relevant
  [CI commands](.github/workflows/ci.yml) in each changed module. Match CI's
  `golangci-lint` version.

## Adapters and generated files

- Keep equivalent fixes in `dihttp/` and `digrpc/` in sync. The gRPC module
  depends on a released `di`: release the root first, then bump `digrpc/go.mod`.
  Never add a local `replace` there. Tag it as `digrpc/vX.Y.Z`.
- Edit embedded examples in `examples/`, not in `README.md` or `docs/GUIDE.md`.
  Run `gofmt` first, then [regenerate both documents](CONTRIBUTING.md#development).
- For guide changes, read [site/README.md](site/README.md). Refresh changed
  golden output with `cd examples && go test ./guide -update` and review the diff.
