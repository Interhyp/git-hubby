package perf

import (
	"context"
	"testing"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"k8s.io/apimachinery/pkg/types"
)

// The repository tier mirrors the org tier: a full steady-state reconciliation of a
// converged Repository CR through the production factory + executor, with a mocked
// GitHub client. The fixture org is on the free plan, so the repo reconciler skips
// rulesets (non-public repo) and actions settings (free plan); the remaining
// components each issue their read calls, which the counter reports per iteration.
//
// Unlike the org tier, this tier runs against envtest only. The controller-runtime
// fake client re-types metadata-only apply configs into the typed struct before the
// managed-fields machinery sees them (see convertFromUnstructuredOrPartialObjectMetaIfNecessary
// in its client.go), which materializes zero-valued spec fields and clobbers live
// values. That is a known, unfixable-in-general fake-client artifact
// (kubernetes-sigs/controller-runtime#1669), not something the harness can work
// around. Production uses typed apply builders against the real API server, which
// keeps apply configs unstructured and is unaffected.
//
// Set PERF_REMOTE_LATENCY_MS (e.g. 50) to simulate real GitHub latency per mocked
// call and see remote round-trips reflected in wall-clock numbers.

// newRepoFixturePair builds the org + repo CRs for the repository tier.
func newRepoFixturePair(repoName string) (*githubv1alpha1.Organization, *githubv1alpha1.Repository) {
	orgName := repoName + "-org"
	return newRepoTierOrgFixture(orgName), newRepoFixture(repoName, orgName)
}

// ---------------------------------------------------------------------------
// Envtest tier — real API server, real SSA writes, cached client.
// ---------------------------------------------------------------------------

// BenchmarkRepoReconcile_Envtest measures a full steady-state repository
// reconciliation against a real API server.
func BenchmarkRepoReconcile_Envtest(b *testing.B) {
	cfg := requireEnvtest(b)
	k8s, stop := newEnvtestManager(b, cfg)
	defer stop()
	ctx := context.Background()

	org, repo := newRepoFixturePair("envtest-repo")
	orgKey := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}
	repoKey := types.NamespacedName{Name: repo.Name, Namespace: repo.Namespace}

	if err := k8s.Create(ctx, org); err != nil {
		b.Fatalf("create org: %v", err)
	}
	defer func() {
		_ = k8s.Delete(ctx, org)
	}()
	if err := k8s.Create(ctx, repo); err != nil {
		b.Fatalf("create repo: %v", err)
	}
	defer func() {
		_ = k8s.Delete(ctx, repo)
	}()

	// The Repository informer is pre-started by the manager's field indexing, so it
	// can serve a stale NotFound right after the direct Create. Wait until the
	// cached client sees both fixtures before warming up the reconcile.
	waitForCachedObject(ctx, b, k8s, orgKey, &githubv1alpha1.Organization{})
	waitForCachedObject(ctx, b, k8s, repoKey, &githubv1alpha1.Repository{})

	cc := newCallCounter()
	m := newRepoHappyPathMock(org, repo, defaultScale, cc)
	f := newFactory(k8s, m)

	reconcileRepoOnce(ctx, b, f, repoKey)
	cc.reset()

	b.ResetTimer()
	for b.Loop() {
		reconcileRepoOnce(ctx, b, f, repoKey)
	}
	cc.reportPerIteration(b, "reconcile")
}

// BenchmarkRepoCreateForRepo_Envtest measures factory overhead only against envtest.
func BenchmarkRepoCreateForRepo_Envtest(b *testing.B) {
	cfg := requireEnvtest(b)
	k8s, stop := newEnvtestManager(b, cfg)
	defer stop()
	ctx := context.Background()

	org, repo := newRepoFixturePair("envtest-create-repo")
	orgKey := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}
	repoKey := types.NamespacedName{Name: repo.Name, Namespace: repo.Namespace}

	if err := k8s.Create(ctx, org); err != nil {
		b.Fatalf("create org: %v", err)
	}
	defer func() {
		_ = k8s.Delete(ctx, org)
	}()
	if err := k8s.Create(ctx, repo); err != nil {
		b.Fatalf("create repo: %v", err)
	}
	defer func() {
		_ = k8s.Delete(ctx, repo)
	}()

	waitForCachedObject(ctx, b, k8s, orgKey, &githubv1alpha1.Organization{})
	waitForCachedObject(ctx, b, k8s, repoKey, &githubv1alpha1.Repository{})

	cc := newCallCounter()
	m := newRepoHappyPathMock(org, repo, defaultScale, cc)
	f := newFactory(k8s, m)

	reconcileRepoOnce(ctx, b, f, repoKey)
	cc.reset()

	b.ResetTimer()
	for b.Loop() {
		if _, err := f.CreateForRepo(ctx, repoKey); err != nil {
			b.Fatalf("CreateForRepo: %v", err)
		}
	}
	cc.reportPerIteration(b, "create")
}
