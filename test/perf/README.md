# Performance benchmarks

Local-only performance harness for the reconciliation loop. Run with:

```sh
make bench         # full suite: all tiers (needs envtest binaries)
make bench-fake    # fake-client tier only (no envtest binaries needed)
make bench-latency # reconcile benchmarks with simulated GitHub latency (LATENCY_MS=50 by default)
make bench-compare # compare current run against test/perf/baseline.txt via benchstat
make bench-update-baseline # regenerate baseline.txt after an intentional change
```

`bench-compare` / `bench-update-baseline` run the full suite `BENCH_COUNT`
times (default 3) per benchmark so benchstat can separate signal from noise.
They use the installed `benchstat` if present, otherwise fall back to
`go run golang.org/x/perf/cmd/benchstat@latest` (install permanently with
`go install golang.org/x/perf/cmd/benchstat@latest`). Regenerate and commit
`baseline.txt` only when a performance change is intended.

## Layout

| File | Scope |
| --- | --- |
| `harness_test.go` | Shared fixtures: happy-path GitHub mock (every read matches the desired state so a converged org triggers no mutations), call counter, factory wiring, fake-client builder |
| `perf_suite_test.go` | Lazy envtest bootstrap (skips envtest benchmarks when binaries are missing) |
| `tier1_mapper_bench_test.go` | Pure-Go microbenchmarks: diff mappers, response cache hit/miss, `idresolver.New` warm-up at org scales |
| `tier2_org_reconcile_bench_test.go` | End-to-end org reconciles: full factory + executor against a fake client and against envtest (real API server, cached client, field index); isolated status-apply cost |
| `tier2_repo_bench_test.go` | End-to-end repository reconciles against envtest (full reconcile — see the fake-client SSA note below), free-plan fixture org so rulesets/actions components skip; plus a fake-client factory-only benchmark (`CreateForRepo` performs no SSA writes, so it is safe there) |
| `tier3_scale_bench_test.go` | Org scale sweep (teams/roles/app-installations in the mocked idresolver responses) and an envtest restart-storm benchmark that converges 10 orgs back-to-back, mimicking a controller restart |
| `tier3_cache_bench_test.go` | Response-cache effectiveness: steady-state org reconcile with the `ghclient.CachingClient` injected via a custom client manager, warm vs cold |
| `baseline.txt` | Committed benchstat baseline for `make bench-compare` (regenerate with `make bench-update-baseline`) |
| `../internal/reconciler/orgrec/perf_components_bench_test.go` | Per-component timing (unexported component funcs): org, custom properties, rulesets, code security configurations, actions settings |
| `../internal/reconciler/reporec/perf_components_bench_test.go` | Per-component timing for the repository reconciler: repo, topics, custom properties, webhooks, autolinks, deploy keys (rulesets/actions skip on the free-plan private fixture, covered at org tier instead) |

## Design notes

- The mock is a **convergence oracle**: `GetOrganization` returns
  `mapper.OrgToGithubOrg(org)` so `OrgDiffers` is false, and every other read
  returns the operator's default value. Any unexpected mutation shows up as a
  counted `Set*`/`Edit*` call in the benchmark output instead of an error.
- `make bench` runs both packages with `-run '^$'` so only benchmarks execute
  (the orgrec ginkgo suite is not re-run here).
- The fake-client numbers are allocation-skewed (fake-client SSA is not
  production-like); trust the **Envtest** numbers for wall-clock cost and use
  the fake tier for fast iteration on call counts.
- Envtest benchmarks seed the client cache with `waitForCachedObject` after
  creating fixtures: field indexing pre-starts the Repository informer, which
  can serve a stale `NotFound` right after a direct `Create` (the informer
  already reports synced). Waiting for the cached `Get` to succeed makes the
  tier deterministic.

## Simulated remote latency

`PERF_REMOTE_LATENCY_MS` (default `0`) makes every mocked GitHub call sleep
before returning, so wall-clock benchmarks reflect real remote round-trips
(~50–200 ms per GitHub REST call) instead of pure in-process cost. The call
counters are unaffected. `make bench-latency` runs the reconcile benchmarks
with `LATENCY_MS` (default 50); e.g. `make bench-latency LATENCY_MS=150`.

## Why full repository reconciles have no fake-client benchmarks

The controller-runtime fake client re-types **metadata-only apply configs**
into the typed Go struct before the managed-fields machinery sees them
(`convertFromUnstructuredOrPartialObjectMetaIfNecessary` in its `client.go`):
it JSON round-trips the unstructured apply config into a typed `*Repository`
whose `Spec` is zero-valued, and `structuredmerge` then materializes those
zero values into the apply set. With `ForceOwnership` (which the operator's
field owner uses) the fake client writes `spec.name: ""` and empty
`spec.about` / `spec.organizationRef` over the live object, so subsequent
factory lookups fail with confusing "not found" errors.

This is a known limitation of the fake client, not a harness bug:
[kubernetes-sigs/controller-runtime#1669](https://github.com/kubernetes-sigs/controller-runtime/issues/1669)
was closed as "not a bug we can address (nor can it be fixed in general)".
There is no harness-side workaround because the conversion is scheme-driven
and happens before any type converter is consulted. One subtlety this exposed
in the harness itself: even a *factory-only* benchmark must not warm up with a
full reconcile first — the reconcile's SSA writes clobber the spec, and the
next `CreateForRepo` then fetches a repo with an empty `OrganizationRef` and
fails with `organizations.github.interhyp.de "" not found`. The factory-only
benchmark therefore warms up with `CreateForRepo` alone, which performs no
writes.

Two things worth knowing:

- **Production is safe.** The operator uses typed apply builders, and the
  real API server keeps apply configs unstructured (the CRD
  structured-merge path never re-types them), so zero values are never
  materialized. The debug traces confirmed the wire format is
  metadata-only.
- **The API types are latently fragile for any typed round-trip tooling**
  (fake client, code generators, CLI tooling that decodes into the typed
  struct): `spec.name` has no `omitempty`, and `spec.about` /
  `spec.organizationRef` are structs, so their `omitempty` is ineffective —
  a typed zero value always serializes. The org fake tier survives today
  only by luck: its zero values (`actionsSettings: {}`, empty
  code-security list, already-empty description) merge benignly into the
  live object.
## Findings

Measured with this harness; fixes are deliberately **not** part of this
branch — they belong on separate branches once the numbers are agreed.

1. **Three unconditional SSA writes dominate the envtest reconcile.** Every
   converged reconcile issues the same three server-side writes (spec force
   apply, status apply, and the metadata/ownership apply) even when nothing
   differs. Each costs ~0.95 ms against envtest
   (`StatusApply_Envtest` measures one in isolation), and together they are
   ~56 % of the ~4.7 ms `OrgReconcile_Envtest` wall clock. Applying only on
   detected drift would cut the steady-state reconcile to roughly
   5.0 ms → ~2.2 ms locally, and from ~1–1.5 s to ~300–400 ms at production
   latency (see the latency section: each avoided write is one avoided
   round-trip).
2. **`CreateForOrg`/`CreateForRepo` return `(nil, nil)` on NotFound — a
   nil-receiver hazard.** When the cached client serves a stale `NotFound`
   (informer not yet synced), the factory returns a nil executor with a nil
   error, and the caller's `executor.Reconcile(ctx)` then panics with a nil
   pointer dereference (`internal/reconciler/executor.go:40`). The harness
   works around this with `waitForCachedObject`, but production callers
   should not assume a non-nil executor without an error; an explicit
   "not found" signal (or a nil check at the call site) would make the
   contract safe.
3. **The API types are latently fragile for typed round-trips.** See the
   fake-client SSA note above: `spec.name` lacks `omitempty` and the struct
   fields (`spec.about`, `spec.organizationRef`) cannot be omitted, so any
   tool that decodes into the typed struct and re-serializes materializes
   zero values. Production SSA is unaffected, but adding `omitempty`/pointers
   where semantically safe would harden the types against fake-client and
   codegen surprises.
4. **The response cache removes 3 of 14 GitHub calls per reconcile.**
   `BenchmarkReconcile_ResponseCache` shows the steady-state org reconcile
   drops from 14 to 11 mocked calls with a warm `ghclient.CachingClient`
   (`GetAllTeamsForOrg`, `GetAllOrgRoles`, `GetGitHubAppsInstallations` are
   served from cache). Under `PERF_REMOTE_LATENCY_MS=50` that is ~150 ms of
   avoided wall-clock per reconcile; with the production 5-minute TTL the
   cache also absorbs restart storms and multi-org fan-out.
5. **Reconcile cost is flat across org scale.** The tier-3 sweep (20 → 1000
   teams, 5 → 20 roles, 3 → 50 app installations) moves `OrgReconcile` only
   from ~2.64 ms to ~2.81 ms on the fake tier: the mocked bulk responses grow
   but per-iteration work (diff + writes) does not, so idresolver warm-up map
   building is not a scaling concern at realistic org sizes.
6. **Restart drain is cheap per org.** `BenchmarkRestartStorm_Envtest`
   converges 10 orgs back-to-back in ~50 ms (~5 ms/org including factory +
   idresolver warm-up per org), i.e. a controller restart over a fleet of N
   orgs costs roughly N × 5 ms locally — dominated by the same unconditional
   writes as finding 1.
7. **Slowest repository components are the custom-properties pair.**
   `Component_RepoCustomProperties` (~5.7 µs) is the most expensive reporec
   component because it issues two GETs (values + org property
   definitions); topics, webhooks, autolinks and deploy keys are all sub-1.1
   µs. Not urgent, but the first place to look if repository-tier latency
   grows.

## Improvement candidates (profiling & critical-path analysis)

Beyond the findings above, the harness plus a CPU profile of
`OrgReconcile_Envtest` (`-cpuprofile`) and the latency bench point at these
concrete, later-branch candidates. Ordered by expected impact:

1. **Parallelize the actions-settings sub-reconciliations (biggest latency
   win).** `reconcileActionsSettings` runs six *independent* sub-reconciliations
   sequentially (`rec_actions_settings.go`: permissions, retention, allowed
   actions, default workflow permissions, self-hosted runner settings, runner
   groups), each issuing its own GET. It is the critical path of the org's
   parallel group: the other four components issue 1–2 calls each, and the
   component bench shows it ~10× slower than any sibling (7.7 µs vs ~0.8 µs).
   Under `PERF_REMOTE_LATENCY_MS=50` the org reconcile takes ~456 ms, and this
   component alone accounts for ~300 ms of it. Running the six concurrently
   (or splitting them into their own parallel group) would flatten the
   critical path to the depth of the slowest remaining component.
2. **Parallelize the idresolver bulk fetches.** `Resolver.loadLookUpMaps`
   (`internal/reconciler/common/idresolver/resolver.go`) fetches app
   installations, teams and org roles *serially* on every factory call
   (uncached path). The three reads are independent — an errgroup saves ~2×
   the per-call latency on every `CreateForOrg`/`CreateForRepo`, including
   every controller restart.
3. **Skip the redundant first status apply.** The executor applies status
   *before* running the components (`executor.go`, `updateStartCondition` +
   `applyStatus`). In steady state the Ready condition is unchanged, so this
   is a byte-identical SSA write. A dirty check (only apply when a condition
   actually changed) removes one of the three unconditional writes from
   finding 1 without changing behaviour.
4. **Widen response-cache coverage.** The cache currently covers three bulk
   reads (3 of 14 calls). `GetAllOrganizationCustomProperties`,
   `GetDefaultCodeSecurityConfigurations` and `GetSelfHostedRunnersSettings`
   are similarly stable, read-once-per-reconcile calls and are natural
   candidates — each one removed saves a full round-trip under latency.
   (Trade-off: staleness window vs. freshness; the existing 5-minute TTL
   policy applies.)
   **Parallelization safety note (GitHub secondary limits).** Items 1–2 raise
   the per-org request burst, which is what GitHub's secondary/abuse-detection
   limits punish. The existing `secondaryRateLimitGuard`
   (`internal/ghclient/ratelimit_guard.go`) already contains the failure mode:
   a secondary limit becomes a `RateLimitedError` (requeue, no worker parking),
   and once one request reveals a cooldown for an `(orgLogin, category)` pair
   the rest fail fast without touching the network. The proposed parallelisms
   are also the safe flavor — different endpoints, read-only diff-phase GETs —
   and the executor already runs 5 components in parallel per org. Mitigations
   for the implementing branch: cap concurrency (`errgroup.SetLimit(3)` is
   enough to flatten the critical path from 6 to 2), parallelize the read/diff
   phase but keep mutations sequential, and rely on the existing guard tests —
   real secondary limits cannot be simulated in this harness, only the
   wall-clock benefit via `PERF_REMOTE_LATENCY_MS`.
5. **CPU profile takeaway: the reconcile is I/O-bound, not CPU-bound.** The
   profile shows only ~15 % CPU busy; the operator-side hotspots are
   `applyStatus` (~14.5 % cumulative) and `applyMetadata` (~11 %), dominated
   by JSON (de)serialization, plus client-side decoding of API responses.
   The largest remaining cumulative cost is the informer watch decoder
   (~24 %), which is background manager-cache traffic. Conclusion: reducing
   the *number* of writes/reads (items 1–4 and finding 1) pays off directly;
   micro-optimising CPU work would not.

## Structural improvement candidates (beyond parallelization)

From reading the executor/component write paths alongside the benchmark
numbers. The steady-state reconcile issues **three SSA writes per resource**
(`applyStatus` start-condition, `applyMetadata`, `applyStatus` end) and in
steady state *all three are byte-identical to the previous run* — the labels,
finalizers and start condition never change between converged reconciles.

1. **Dirty-check the executor writes (biggest structural win, low risk).**
   - Skip `applyMetadata` when the desired labels/finalizers equal the
     in-memory current state (they are static after the first reconcile). The
     finalizer-first ordering is preserved: a missing finalizer *is* a
     difference, so the apply still runs when needed.
   - Skip the pre-component `applyStatus` when `updateStartCondition` did not
     actually change any condition.
   - Skip the final `applyStatus` when no component changed a condition.
   Together these take a converged org/repo reconcile from 3 writes to 0–1
   without any behaviour change — the executor already has everything it needs
   in memory to compare. This subsumes finding 1's "conditional apply".
2. **Incremental reconcile instead of full re-run on partial failure.** One
   `RateLimitedError` or transient component error re-runs the *whole*
   reconcile: all 14 GitHub calls and all writes, including components that
   already succeeded. The condition system already records per-component
   results (`updateConditionsFromResults`), so components whose condition is
   already True for the current sub-resource generation could be skipped —
   turning rate-limit storms and restart drains from "redo everything" into
   "redo what failed". Larger change; the sub-resource-generation plumbing
   (`CurrentSubResourceGenerations` / `ObservedSubResourceGeneration`) already
   exists for this.
3. **Hoist the duplicate `getReferencingK8sRepos`.** The actions-settings
   component lists the referencing repos twice per reconcile
   (`rec_actions_settings.go`: allowed-actions + runner-group paths). Cached
   List calls are cheap but trivially hoistable to once per reconcile.
4. **Per-org resolver registry.** `idresolver.New` rebuilds the lookup maps on
   every reconcile even when the response cache is warm (3 cache lookups + map
   build; ~18 µs at 1000 teams). A TTL'd per-org `Resolver` registry shared
   across reconciles would skip the rebuild entirely and help restart storms.
5. **Finer `refreshMaps` invalidation.** A single slug/name lookup miss
   invalidates the *whole* response cache and re-fetches all three bulk
   categories; fetching only the missing category would make the recovery path
   much cheaper at scale.
6. **Creation-path fan-in (low priority).** `triggerOrganizationReconciliation`
   writes a `time.Now()` annotation on the parent org — only on the repo-
   creation path, so not steady-state waste, but N concurrent repo creations
   mean N org annotation writes and N org reconciles. A debounced queue key
   would be cleaner if repo-creation bursts ever matter.
7. **Deletion polling (low priority).** Orgs blocked on dependents requeue
   every 30 s (`RequeueReasonDependentsExist`) until repos/teams are gone; a
   watch on referencing resources would remove the fixed-interval churn, but
   this only runs during the deletion window.

## Future ideas (nice to haves, not done)

- **CI regression gate**: a scheduled or per-PR CI job that runs
  `make bench-compare` against the committed `baseline.txt` and fails (or
  comments) on significant regressions in the stable fake-tier benchmarks.
  Envtest numbers are noisy enough that they should stay informational.
- **CPU/memory profiling on the envtest reconcile**: `go test -cpuprofile` /
  `-memprofile` (or `benchcpu`) over `OrgReconcile_Envtest` to see where the
  remaining ~4 ms actually goes (SSA serialization, informer bookkeeping, GC)
  before attempting the conditional-apply work from the findings above.
- **Per-component envtest variant**: the org/repo component benchmarks run on
  the fake client only; a component-level envtest tier would isolate which
  component's writes dominate against a real API server.
- **Queue/controller-level metrics**: measure reconcile throughput and requeue
  behavior end-to-end (controller-runtime metrics or a load profile with many
  orgs/repos), complementing the single-resource benchmarks here.
