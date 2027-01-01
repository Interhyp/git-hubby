package perf

import (
	"context"
	"io"
	"testing"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/reconciler"
	"github.com/Interhyp/git-hubby/internal/reconciler/orgrec"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func newTestScheme(t testing.TB) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := githubv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add to scheme: %v", err)
	}
	return s
}

func init() {
	// Keep controller-runtime logging out of benchmark output.
	ctrllog.SetLogger(zap.New(zap.WriteTo(io.Discard), zap.UseDevMode(true)))
}

// ---------------------------------------------------------------------------
// Fake client tier — fast iteration, measures controller-loop CPU cost without
// API server latency.
// ---------------------------------------------------------------------------

// BenchmarkOrgReconcile_FakeClient measures a full steady-state reconciliation
// (factory + executor + all five org components against a converged org) using a
// fake Kubernetes client. Reports mocked GitHub API calls per reconcile.
func BenchmarkOrgReconcile_FakeClient(b *testing.B) {
	ctx := context.Background()
	scheme := newTestScheme(b)
	org := newOrgFixture("fake-org")
	key := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}

	cc := newCallCounter()
	m := newHappyPathMock(org, defaultScale, cc)
	k8s := newFakeClient(scheme, org)
	f := newFactory(k8s, m)

	// Warm up: converge the org once (adds finalizer + status).
	reconcileOnce(ctx, b, f, key)
	cc.reset()

	b.ResetTimer()
	for b.Loop() {
		reconcileOnce(ctx, b, f, key)
	}
	cc.reportPerIteration(b, "reconcile")
}

// BenchmarkOrgCreateForOrg_FakeClient measures only the factory overhead per
// reconcile: K8s get, sub-resource generation fetch, spreading check, client
// manager lookup and the idresolver warm-up (three bulk GitHub fetches).
func BenchmarkOrgCreateForOrg_FakeClient(b *testing.B) {
	ctx := context.Background()
	scheme := newTestScheme(b)
	org := newOrgFixture("fake-org")
	key := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}

	cc := newCallCounter()
	m := newHappyPathMock(org, defaultScale, cc)
	k8s := newFakeClient(scheme, org)
	f := newFactory(k8s, m)

	reconcileOnce(ctx, b, f, key)
	cc.reset()

	b.ResetTimer()
	for b.Loop() {
		if _, err := f.CreateForOrg(ctx, key); err != nil {
			b.Fatalf("CreateForOrg: %v", err)
		}
	}
	cc.reportPerIteration(b, "create")
}

// ---------------------------------------------------------------------------
// Envtest tier — real API server (etcd + kube-apiserver), real SSA status writes,
// cached client with field indexes like the production manager.
// ---------------------------------------------------------------------------

// newEnvtestManager starts a manager (cache + field indexes) against envtest and
// returns its client. The manager is stopped when the benchmark finishes.
func newEnvtestManager(b *testing.B, cfg *rest.Config) (client.Client, context.CancelFunc) {
	b.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	scheme := newTestScheme(b)

	mgr, err := manager.New(cfg, manager.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		cancel()
		b.Fatalf("manager new: %v", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &githubv1alpha1.Repository{}, "spec.organizationRef.name", func(o client.Object) []string {
		repo, ok := o.(*githubv1alpha1.Repository)
		if !ok {
			return nil
		}
		return []string{repo.Spec.OrganizationRef.Name}
	}); err != nil {
		cancel()
		b.Fatalf("index field: %v", err)
	}

	go func() {
		// Errors after ctx cancel are expected at benchmark teardown.
		_ = mgr.Start(ctx)
	}()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		cancel()
		b.Fatal("cache sync failed")
	}
	return mgr.GetClient(), cancel
}

// BenchmarkOrgReconcile_Envtest measures a full steady-state reconciliation against
// a real API server: factory overhead, cached reads, five reconcile components
// (mocked GitHub) and the two SSA status writes per reconcile.
func BenchmarkOrgReconcile_Envtest(b *testing.B) {
	cfg := requireEnvtest(b)
	k8s, stop := newEnvtestManager(b, cfg)
	defer stop()
	ctx := context.Background()

	org := newOrgFixture("envtest-org")
	key := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}

	admin := k8s
	if err := admin.Create(ctx, org); err != nil {
		b.Fatalf("create org: %v", err)
	}
	defer func() {
		_ = admin.Delete(ctx, org)
	}()

	cc := newCallCounter()
	m := newHappyPathMock(org, defaultScale, cc)
	f := newFactory(k8s, m)

	// Warm up: converge once.
	reconcileOnce(ctx, b, f, key)
	cc.reset()

	b.ResetTimer()
	for b.Loop() {
		reconcileOnce(ctx, b, f, key)
	}
	cc.reportPerIteration(b, "reconcile")
}

// BenchmarkOrgCreateForOrg_Envtest measures factory overhead only against envtest.
func BenchmarkOrgCreateForOrg_Envtest(b *testing.B) {
	cfg := requireEnvtest(b)
	k8s, stop := newEnvtestManager(b, cfg)
	defer stop()
	ctx := context.Background()

	org := newOrgFixture("envtest-create-org")
	key := types.NamespacedName{Name: org.Name, Namespace: org.Namespace}
	if err := k8s.Create(ctx, org); err != nil {
		b.Fatalf("create org: %v", err)
	}
	defer func() {
		_ = k8s.Delete(ctx, org)
	}()

	cc := newCallCounter()
	m := newHappyPathMock(org, defaultScale, cc)
	f := newFactory(k8s, m)

	reconcileOnce(ctx, b, f, key)
	cc.reset()

	b.ResetTimer()
	for b.Loop() {
		if _, err := f.CreateForOrg(ctx, key); err != nil {
			b.Fatalf("CreateForOrg: %v", err)
		}
	}
}

// BenchmarkStatusApply_Envtest quantifies the cost of a single server-side-apply
// status write. The executor applies status TWICE per reconciliation (before and
// after the components), so this cost is paid twice on every reconcile even when
// nothing changed.
func BenchmarkStatusApply_Envtest(b *testing.B) {
	cfg := requireEnvtest(b)
	k8s, stop := newEnvtestManager(b, cfg)
	defer stop()
	ctx := context.Background()

	org := newOrgFixture("envtest-status-org")
	if err := k8s.Create(ctx, org); err != nil {
		b.Fatalf("create org: %v", err)
	}
	defer func() {
		_ = k8s.Delete(ctx, org)
	}()

	rec := &orgrec.GitHubOrgReconciler{
		Kubernetes: reconciler.Kubernetes[*githubv1alpha1.Organization]{
			Client:   k8s,
			Resource: org,
		},
	}
	applyConfig := rec.BuildStatusApplyConfig()

	b.ResetTimer()
	for b.Loop() {
		if err := k8s.Status().Apply(ctx, applyConfig, client.ForceOwnership, client.FieldOwner("perf-bench")); err != nil {
			b.Fatalf("status apply: %v", err)
		}
	}
}
