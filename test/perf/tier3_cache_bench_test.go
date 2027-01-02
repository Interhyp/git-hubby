package perf

import (
	"context"
	"testing"
	"time"

	"github.com/Interhyp/git-hubby/internal/config"
	"github.com/Interhyp/git-hubby/internal/ghclient"
	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
	testmock "github.com/Interhyp/git-hubby/test/mock"
	"k8s.io/apimachinery/pkg/types"
)

// cachingClientManager hands out a single pre-built GitHub client so a benchmark
// can inject a ghclient.CachingClient in place of the raw mock.
type cachingClientManager struct {
	client ghclient.GitHubClient
}

func (c cachingClientManager) GetClient(_ context.Context, _ string, _ ghclient.AppConfig) (ghclient.GitHubClient, error) {
	return c.client, nil
}

// BenchmarkReconcile_ResponseCache measures how much GitHub traffic the ghclient
// response cache removes from a steady-state reconcile. The cache (production
// TTL: 5 minutes) covers the three bulk idresolver fetches — teams, org roles
// and app installations — which idresolver.New issues with a cache-enabled
// context on every CreateForOrg. With the cache warm, those calls disappear
// from the per-iteration counters; with PERF_REMOTE_LATENCY_MS set, the saved
// round-trips show up directly in the wall-clock numbers.
func BenchmarkReconcile_ResponseCache(b *testing.B) {
	b.Run("Disabled", func(b *testing.B) {
		reconcileWithOptionalCache(b, 0)
	})
	b.Run("Enabled", func(b *testing.B) {
		reconcileWithOptionalCache(b, 5*time.Minute)
	})
}

// reconcileWithOptionalCache runs the standard fake-client org reconcile with the
// client chain wrapped in a ghclient.CachingClient when ttl > 0.
func reconcileWithOptionalCache(b *testing.B, ttl time.Duration) {
	b.Helper()
	ctx := context.Background()
	scheme := newTestScheme(b)
	org := newOrgFixture("cache-org")
	orgKey := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}

	cc := newCallCounter()
	m := newHappyPathMock(org, defaultScale, cc)
	k8s := newFakeClient(scheme, org)

	var f *reconcilerfactory.Factory
	if ttl > 0 {
		f = &reconcilerfactory.Factory{
			ClientManager:    cachingClientManager{client: ghclient.NewCachingClient(m, ttl)},
			K8sClient:        k8s,
			SpreadingManager: &testmock.NoOpSpreadManager{},
			Config:           config.Config{},
		}
	} else {
		f = newFactory(k8s, m)
	}

	// Warm up: converge once, and (for the cached variant) fill the response cache.
	reconcileOnce(ctx, b, f, orgKey)
	cc.reset()

	b.ResetTimer()
	for b.Loop() {
		reconcileOnce(ctx, b, f, orgKey)
	}
	cc.reportPerIteration(b, "reconcile")
}
