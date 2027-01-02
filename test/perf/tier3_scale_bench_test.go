package perf

import (
	"context"
	"strconv"
	"testing"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
	"k8s.io/apimachinery/pkg/types"
)

// Tier 3 answers questions the reconcile tiers cannot: how does reconciliation
// scale with organization size, and what does a controller restart cost when it
// has to re-reconcile a backlog of organizations?

// ---------------------------------------------------------------------------
// Organization scale (fake client: in-process cost scales with teams/apps/roles)
// ---------------------------------------------------------------------------

// BenchmarkOrgReconcile_Scale measures a full steady-state org reconcile at
// different organization sizes. The org CR is identical across sub-benchmarks;
// the scale lives in the mocked GitHub responses that idresolver.New consumes
// (teams, org roles, app installations), which is what grows in real large orgs.
func BenchmarkOrgReconcile_Scale(b *testing.B) {
	scales := []struct {
		name  string
		scale orgScale
	}{
		{"20t-5r-3a", orgScale{teams: 20, roles: 5, apps: 3}},
		{"200t-10r-10a", orgScale{teams: 200, roles: 10, apps: 10}},
		{"1000t-20r-50a", orgScale{teams: 1000, roles: 20, apps: 50}},
	}
	for _, s := range scales {
		b.Run(s.name, func(b *testing.B) {
			ctx := context.Background()
			scheme := newTestScheme(b)
			org := newOrgFixture("scale-org")
			orgKey := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}

			cc := newCallCounter()
			m := newHappyPathMock(org, s.scale, cc)
			k8s := newFakeClient(scheme, org)
			f := newFactory(k8s, m)

			reconcileOnce(ctx, b, f, orgKey)
			cc.reset()

			b.ResetTimer()
			for b.Loop() {
				reconcileOnce(ctx, b, f, orgKey)
			}
			cc.reportPerIteration(b, "reconcile")
		})
	}
}

// ---------------------------------------------------------------------------
// Restart storm (envtest: real API cost of re-reconciling a backlog)
// ---------------------------------------------------------------------------

// stormOrgCount is the backlog size simulated by BenchmarkRestartStorm_Envtest.
const stormOrgCount = 10

// BenchmarkRestartStorm_Envtest simulates a controller restart: stormOrgCount
// organizations exist and every one of them has to be re-reconciled once. Each
// iteration is a full storm of reconciles through the production factory +
// executor against the real API server, so the reported time is the backlog
// drain cost including all per-org factory work and SSA writes.
func BenchmarkRestartStorm_Envtest(b *testing.B) {
	cfg := requireEnvtest(b)
	k8s, stop := newEnvtestManager(b, cfg)
	defer stop()
	ctx := context.Background()

	keys := make([]types.NamespacedName, 0, stormOrgCount)
	factories := make([]*reconcilerfactory.Factory, 0, stormOrgCount)
	for i := range stormOrgCount {
		org := newOrgFixture("storm-org-" + strconv.Itoa(i))
		key := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}
		if err := k8s.Create(ctx, org); err != nil {
			b.Fatalf("create org %d: %v", i, err)
		}
		defer func(o *githubv1alpha1.Organization) {
			_ = k8s.Delete(ctx, o)
		}(org)
		waitForCachedObject(ctx, b, k8s, key, &githubv1alpha1.Organization{})

		cc := newCallCounter()
		m := newHappyPathMock(org, defaultScale, cc)
		keys = append(keys, key)
		factories = append(factories, newFactory(k8s, m))
	}

	// Warm up: converge every org once (finalizers + status).
	for i, f := range factories {
		reconcileOnce(ctx, b, f, keys[i])
	}

	b.ResetTimer()
	for b.Loop() {
		for i, f := range factories {
			reconcileOnce(ctx, b, f, keys[i])
		}
	}
	b.ReportMetric(stormOrgCount, "orgs/iteration")
}
