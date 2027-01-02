package reporec

import (
	"context"
	"sync"
	"testing"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/mapper"
	"github.com/Interhyp/git-hubby/internal/reconciler"
	"github.com/Interhyp/git-hubby/test/mock/ghclientmock"
	"github.com/google/go-github/v93/github"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// This file contains per-component performance benchmarks for the repository
// reconciler. It lives in package reporec because the component functions
// (reconcileRepository, reconcileTopics, ...) are unexported.
//
// Run with: go test ./internal/reconciler/reporec/ -run '^$' -bench Component -benchmem
//
// The fixture is the converged-state repository used by test/perf: a private repo
// under a free-plan org, so the rulesets and actions-settings components skip and
// are not benchmarked here (the org tier covers their org-level counterparts).

type repoBenchCallCounter struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (c *repoBenchCallCounter) inc(method string) {
	c.mu.Lock()
	c.counts[method]++
	c.mu.Unlock()
}

func (c *repoBenchCallCounter) reset() {
	c.mu.Lock()
	c.counts = map[string]int64{}
	c.mu.Unlock()
}

func (c *repoBenchCallCounter) snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.counts))
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}

func (c *repoBenchCallCounter) reportPerIteration(b *testing.B) {
	snap := c.snapshot()
	for method, count := range snap {
		b.ReportMetric(float64(count)/float64(b.N), "calls/"+method)
	}
}

const repoBenchOrgName = "reporec-bench-org"

// benchRepoFixture builds the converged private-repo fixture (mirrors newRepoFixture
// in test/perf, which cannot be imported from here).
func benchRepoFixture(name string) *githubv1alpha1.Repository {
	return &githubv1alpha1.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: githubv1alpha1.RepositorySpec{
			Name:                name,
			OrganizationRef:     githubv1alpha1.OrganizationRef{Name: repoBenchOrgName},
			Visibility:          githubv1alpha1.VisibilityPrivate,
			DefaultBranch:       "main",
			Archived:            benchBoolPtr(false),
			HasIssues:           benchBoolPtr(true),
			HasProjects:         benchBoolPtr(false),
			HasWiki:             benchBoolPtr(false),
			HasDownloads:        benchBoolPtr(false),
			IsTemplate:          benchBoolPtr(false),
			DeleteBranchOnMerge: benchBoolPtr(true),
		},
	}
}

// benchRepoMock configures a MockGitHubClientWrapper for a fully converged
// repository: GetRepository echoes the desired state back so no component reports a
// difference; every other read returns the operator default. Mutation funcs are
// counted echo fallbacks so unexpected drift shows up in the reported call counts.
func benchRepoMock(repo *githubv1alpha1.Repository, cc *repoBenchCallCounter) *ghclientmock.MockGitHubClientWrapper {
	m := ghclientmock.NewMockGitHubClientWrapper()

	ghRepo := mapper.RepoToGithubRepo(repo)
	ghRepo.ID = benchInt64Ptr(777)

	m.GetRepositoryFunc = func(_ context.Context, _, _ string) (*github.Repository, error) {
		cc.inc("GetRepository")
		return ghRepo, nil
	}
	m.GetRepositoryByIDFunc = func(_ context.Context, _ int64) (*github.Repository, error) {
		cc.inc("GetRepositoryByID")
		return ghRepo, nil
	}

	m.GetAllCustomPropertyValuesFunc = func(_ context.Context, _, _ string) ([]*github.CustomPropertyValue, error) {
		cc.inc("GetAllCustomPropertyValues")
		return nil, nil
	}
	m.GetAllOrganizationCustomPropertiesFunc = func(_ context.Context, _ string) ([]*github.CustomProperty, error) {
		cc.inc("GetAllCustomProperties")
		return nil, nil
	}
	m.CreateOrUpdateRepositoryCustomPropertiesFunc = func(_ context.Context, _, _ string, _ []*github.CustomPropertyValue) error {
		cc.inc("CreateOrUpdateRepositoryCustomProperties")
		return nil
	}

	m.ListHooksFunc = func(_ context.Context, _, _ string, _ *github.ListOptions) ([]*github.Hook, error) {
		cc.inc("ListHooks")
		return nil, nil
	}
	m.CreateHookFunc = func(_ context.Context, _, _ string, h *github.Hook) (*github.Hook, error) {
		cc.inc("CreateHook")
		return h, nil
	}

	m.GetAllTopicsFunc = func(_ context.Context, _, _ string) ([]string, error) {
		cc.inc("GetAllTopics")
		return nil, nil
	}
	m.ReplaceAllTopicsFunc = func(_ context.Context, _, _ string, _ []string) error {
		cc.inc("ReplaceAllTopics")
		return nil
	}

	m.ListAllAutolinksFunc = func(_ context.Context, _, _ string) ([]*github.Autolink, error) {
		cc.inc("ListAllAutolinks")
		return nil, nil
	}
	m.CreateAutolinkFunc = func(_ context.Context, _, _ string, _ github.CreateAutolinkRequest) error {
		cc.inc("CreateAutolink")
		return nil
	}

	m.ListAllDeployKeysFunc = func(_ context.Context, _, _ string) ([]*github.Key, error) {
		cc.inc("ListAllDeployKeys")
		return nil, nil
	}
	m.CreateDeployKeyFunc = func(_ context.Context, _, _ string, _ github.CreateDeployKeyRequest) error {
		cc.inc("CreateDeployKey")
		return nil
	}

	// Base-settings mutation fallbacks (unexpected drift shows up as a counted call).
	m.EditRepositoryFunc = func(_ context.Context, _, _ string, r *github.Repository) (*github.Repository, error) {
		cc.inc("EditRepository")
		return r, nil
	}
	m.CreateRepositoryFunc = func(_ context.Context, _ string, _ github.CreateRepositoryRequest) (*github.Repository, error) {
		cc.inc("CreateRepository")
		return ghRepo, nil
	}

	return m
}

func newBenchRepoReconciler(b *testing.B, repo *githubv1alpha1.Repository, m *ghclientmock.MockGitHubClientWrapper) *GitHubRepoReconciler {
	b.Helper()
	scheme := runtime.NewScheme()
	if err := githubv1alpha1.AddToScheme(scheme); err != nil {
		b.Fatal(err)
	}
	k8s := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(repo).
		WithStatusSubresource(repo).
		Build()

	return &GitHubRepoReconciler{
		Kubernetes: reconciler.Kubernetes[*githubv1alpha1.Repository]{
			Client:   k8s,
			Resource: repo,
		},
		GitHub: reconciler.GitHub[GitHubRepoIdentifier]{
			Client: m,
			Resource: GitHubRepoIdentifier{
				Owner: repoBenchOrgName,
				Name:  repo.Spec.Name,
			},
		},
	}
}

func BenchmarkComponent_Repo(b *testing.B) {
	repo := benchRepoFixture("bench-repo")
	cc := &repoBenchCallCounter{counts: map[string]int64{}}
	m := benchRepoMock(repo, cc)
	rec := newBenchRepoReconciler(b, repo, m)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileRepository(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_RepoTopics(b *testing.B) {
	repo := benchRepoFixture("bench-repo")
	cc := &repoBenchCallCounter{counts: map[string]int64{}}
	m := benchRepoMock(repo, cc)
	rec := newBenchRepoReconciler(b, repo, m)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileTopics(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_RepoCustomProperties(b *testing.B) {
	repo := benchRepoFixture("bench-repo")
	cc := &repoBenchCallCounter{counts: map[string]int64{}}
	m := benchRepoMock(repo, cc)
	rec := newBenchRepoReconciler(b, repo, m)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileCustomProperties(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_RepoWebhooks(b *testing.B) {
	repo := benchRepoFixture("bench-repo")
	cc := &repoBenchCallCounter{counts: map[string]int64{}}
	m := benchRepoMock(repo, cc)
	rec := newBenchRepoReconciler(b, repo, m)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileWebhooks(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_RepoAutolinks(b *testing.B) {
	repo := benchRepoFixture("bench-repo")
	cc := &repoBenchCallCounter{counts: map[string]int64{}}
	m := benchRepoMock(repo, cc)
	rec := newBenchRepoReconciler(b, repo, m)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileAutolinks(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_RepoDeployKeys(b *testing.B) {
	repo := benchRepoFixture("bench-repo")
	cc := &repoBenchCallCounter{counts: map[string]int64{}}
	m := benchRepoMock(repo, cc)
	rec := newBenchRepoReconciler(b, repo, m)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileDeployKeys(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}
func benchBoolPtr(b bool) *bool    { return &b }
func benchInt64Ptr(i int64) *int64 { return &i }
