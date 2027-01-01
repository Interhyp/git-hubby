# Performance benchmarks

Local-only performance harness for the reconciliation loop. Run with:

```sh
make bench         # full suite: tier 1 + tier 2 (needs envtest binaries)
make bench-fake    # fake-client tier only (no envtest binaries needed)
make bench-latency # reconcile benchmarks with simulated GitHub latency (LATENCY_MS=50 by default)
```

## Layout

| File | Scope |
| --- | --- |
| `harness_test.go` | Shared fixtures: happy-path GitHub mock (every read matches the desired state so a converged org triggers no mutations), call counter, factory wiring, fake-client builder |
| `perf_suite_test.go` | Lazy envtest bootstrap (skips envtest benchmarks when binaries are missing) |
| `tier1_mapper_bench_test.go` | Pure-Go microbenchmarks: diff mappers, response cache hit/miss, `idresolver.New` warm-up at org scales |
| `tier2_org_reconcile_bench_test.go` | End-to-end org reconciles: full factory + executor against a fake client and against envtest (real API server, cached client, field index); isolated status-apply cost |
| `tier2_repo_bench_test.go` | End-to-end repository reconciles (envtest only — see the fake-client SSA note below), free-plan fixture org so rulesets/actions components skip |
| `../internal/reconciler/orgrec/perf_components_bench_test.go` | Per-component timing (unexported component funcs): org, custom properties, rulesets, code security configurations, actions settings |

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

## Why the repository tier has no fake-client benchmarks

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
and happens before any type converter is consulted.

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