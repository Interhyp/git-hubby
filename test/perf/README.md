# Performance benchmarks

Local-only performance harness for the reconciliation loop. Run with:

```sh
make bench       # full suite: tier 1 + tier 2 (needs envtest binaries)
make bench-fake  # fake-client tier only (no envtest binaries needed)
```

## Layout

| File | Scope |
| --- | --- |
| `harness_test.go` | Shared fixtures: happy-path GitHub mock (every read matches the desired state so a converged org triggers no mutations), call counter, factory wiring, fake-client builder |
| `perf_suite_test.go` | Lazy envtest bootstrap (skips envtest benchmarks when binaries are missing) |
| `tier1_mapper_bench_test.go` | Pure-Go microbenchmarks: diff mappers, response cache hit/miss, `idresolver.New` warm-up at org scales |
| `tier2_org_reconcile_bench_test.go` | End-to-end reconciles: full factory + executor against a fake client and against envtest (real API server, cached client, field index); isolated status-apply cost |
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