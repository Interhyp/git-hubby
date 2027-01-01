// Package perf contains performance benchmarks for the git-hubby reconciliation loop.
//
// Tier 1 (tier1_*_bench_test.go): pure-Go benchmarks of mapper/diff functions and the
// ghclient response cache — no Kubernetes, no network.
//
// Tier 2 (tier2_*_bench_test.go): full reconcile benchmarks that wire the production
// reconcilerfactory.Factory with a mocked GitHub client (ghclientmock) and a no-op
// spread manager, against either a fake client (fast) or envtest (real API server).
//
// Per-component reconcile timing lives in
// internal/reconciler/orgrec/perf_components_bench_test.go (needs access to the
// unexported component functions).
package perf

import (
	"context"
	"fmt"
	"sync"
	"testing"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	applyconfiguration "github.com/Interhyp/git-hubby/api/v1alpha1/applyconfiguration"
	"github.com/Interhyp/git-hubby/internal/config"
	"github.com/Interhyp/git-hubby/internal/mapper"
	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
	testmock "github.com/Interhyp/git-hubby/test/mock"
	"github.com/Interhyp/git-hubby/test/mock/ghclientmock"
	"github.com/google/go-github/v93/github"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const perfNamespace = "perf-ns"

// callCounter counts mock GitHub client calls per method so benchmarks can report
// how many API calls a reconcile costs.
type callCounter struct {
	mu     sync.Mutex
	counts map[string]int64
}

func newCallCounter() *callCounter {
	return &callCounter{counts: map[string]int64{}}
}

func (c *callCounter) inc(method string) func() {
	c.mu.Lock()
	c.counts[method]++
	c.mu.Unlock()
	return func() {}
}

func (c *callCounter) total() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var sum int64
	for _, v := range c.counts {
		sum += v
	}
	return sum
}

// snapshot returns a copy of the counts for reporting.
func (c *callCounter) snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.counts))
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}

func (c *callCounter) reset() {
	c.mu.Lock()
	c.counts = map[string]int64{}
	c.mu.Unlock()
}

// reportPerIteration reports total mock calls and per-method counts normalized per benchmark iteration.
func (c *callCounter) reportPerIteration(b *testing.B, unit string) {
	snap := c.snapshot()
	n := float64(b.N)
	if n == 0 {
		return
	}
	var total float64
	for _, v := range snap {
		total += float64(v)
	}
	b.ReportMetric(total/n, "gh-mock-calls/"+unit)
	for method, count := range snap {
		b.ReportMetric(float64(count)/n, "calls/"+method)
	}
}

// orgScale controls how many teams/roles/app-installations the mocked org has,
// to measure the cost of idresolver warm-up map building at different scales.
type orgScale struct {
	teams int
	roles int
	apps  int
}

var defaultScale = orgScale{teams: 20, roles: 5, apps: 3}

// newHappyPathMock builds a MockGitHubClientWrapper configured for a fully converged
// (no-op) reconciliation of the given organization: every read returns state that
// matches the desired state derived from the CR, so no mutation calls should happen.
// Mutation functions are configured as echo fallbacks and counted separately, so an
// unexpected drift shows up in the reported call counts instead of failing the run.
func newHappyPathMock(org *githubv1alpha1.Organization, scale orgScale, cc *callCounter) *ghclientmock.MockGitHubClientWrapper {
	m := ghclientmock.NewMockGitHubClientWrapper()
	login := org.GetLogin()

	// --- idresolver warm-up (3 bulk calls on every CreateForOrg) ---
	m.GetGitHubAppsInstallationsFunc = func(_ context.Context, _ string) ([]*github.Installation, error) {
		cc.inc("GetGitHubAppsInstallations")
		installations := make([]*github.Installation, 0, scale.apps)
		for i := range scale.apps {
			id := int64(1000 + i)
			slug := fmt.Sprintf("app-%d", i)
			installations = append(installations, &github.Installation{
				ID:      &id,
				Account: &github.User{Login: &login},
				AppID:   &id,
			})
			// AppSlug is derived; set via the field the resolver reads
			installations[len(installations)-1].AppSlug = &slug
		}
		return installations, nil
	}
	m.GetAllTeamsForOrgFunc = func(_ context.Context, _ string) ([]*github.Team, error) {
		cc.inc("GetAllTeamsForOrg")
		teams := make([]*github.Team, 0, scale.teams)
		for i := range scale.teams {
			id := int64(2000 + i)
			slug := fmt.Sprintf("team-%d", i)
			teams = append(teams, &github.Team{ID: &id, Slug: &slug})
		}
		return teams, nil
	}
	m.GetAllOrgRolesFunc = func(_ context.Context, _ string) ([]*github.CustomOrgRole, error) {
		cc.inc("GetAllOrgRoles")
		roles := make([]*github.CustomOrgRole, 0, scale.roles)
		for i := range scale.roles {
			id := int64(3000 + i)
			name := fmt.Sprintf("role-%d", i)
			roles = append(roles, &github.CustomOrgRole{ID: &id, Name: &name})
		}
		return roles, nil
	}

	// --- org component: reconcileOrganization ---
	m.GetOrganizationFunc = func(_ context.Context, _ string) (*github.Organization, error) {
		cc.inc("GetOrganization")
		// Echo the desired state back so OrgDiffers reports no difference.
		return mapper.OrgToGithubOrg(org), nil
	}
	m.EditOrganizationFunc = func(_ context.Context, _ string, o *github.Organization) (*github.Organization, error) {
		cc.inc("EditOrganization")
		return o, nil
	}

	// --- org component: reconcileCustomProperties ---
	m.GetAllOrganizationCustomPropertiesFunc = func(_ context.Context, _ string) ([]*github.CustomProperty, error) {
		cc.inc("GetAllCustomProperties")
		return nil, nil
	}
	m.CreateOrUpdateOrganizationCustomPropertiesFunc = func(_ context.Context, _ string, props []*github.CustomProperty) ([]*github.CustomProperty, error) {
		cc.inc("CreateOrUpdateCustomProperties")
		return props, nil
	}

	// --- org component: reconcileRulesets ---
	m.GetAllOrganizationRulesetsFunc = func(_ context.Context, _ string, _ bool) ([]*github.RepositoryRuleset, error) {
		cc.inc("GetAllOrganizationRulesets")
		return nil, nil
	}

	// --- org component: reconcileCodeSecurityConfigurations ---
	m.GetCodeSecurityConfigurationsForOrgFunc = func(_ context.Context, _ string) ([]*github.CodeSecurityConfiguration, error) {
		cc.inc("GetCodeSecurityConfigurations")
		return nil, nil
	}
	m.GetDefaultCodeSecurityConfigurationsForOrgFunc = func(_ context.Context, _ string) ([]*github.CodeSecurityConfigurationWithDefaultForNewRepos, error) {
		cc.inc("GetDefaultCodeSecurityConfigurations")
		return nil, nil
	}

	// --- org component: reconcileActionsSettings (values match the operator defaults
	// for an org with actionsSettings.enabledRepositories=selected and nothing else set) ---
	m.GetActionsPermissionsForOrgFunc = func(_ context.Context, _ string) (*github.ActionsPermissions, error) {
		cc.inc("GetActionsPermissions")
		return &github.ActionsPermissions{
			EnabledRepositories: "selected",
			AllowedActions:      strPtr("selected"),
			SHAPinningRequired:  boolPtr(false),
		}, nil
	}
	m.SetActionsPermissionsForOrgFunc = func(_ context.Context, _ string, p github.ActionsPermissions) (*github.ActionsPermissions, error) {
		cc.inc("SetActionsPermissions")
		return &p, nil
	}
	m.GetActionsEnabledRepositoriesForOrgFunc = func(_ context.Context, _ string) ([]*github.Repository, error) {
		cc.inc("GetActionsEnabledRepositories")
		return nil, nil
	}
	m.SetActionsEnabledRepositoriesForOrgFunc = func(_ context.Context, _ string, _ []int64) error {
		cc.inc("SetActionsEnabledRepositories")
		return nil
	}
	m.GetActionsRetentionForOrgFunc = func(_ context.Context, _ string) (*github.ArtifactPeriod, error) {
		cc.inc("GetActionsRetention")
		return &github.ArtifactPeriod{Days: intPtr(400)}, nil
	}
	m.SetActionsRetentionForOrgFunc = func(_ context.Context, _ string, _ int) error {
		cc.inc("SetActionsRetention")
		return nil
	}
	m.GetActionsAllowedForOrgFunc = func(_ context.Context, _ string) (*github.ActionsAllowed, error) {
		cc.inc("GetActionsAllowed")
		return &github.ActionsAllowed{
			GithubOwnedAllowed: boolPtr(false),
			VerifiedAllowed:    boolPtr(false),
			PatternsAllowed:    []string{},
		}, nil
	}
	m.SetActionsAllowedForOrgFunc = func(_ context.Context, _ string, a github.ActionsAllowed) (*github.ActionsAllowed, error) {
		cc.inc("SetActionsAllowed")
		return &a, nil
	}
	m.GetActionsDefaultWorkflowPermissionsForOrgFunc = func(_ context.Context, _ string) (*github.DefaultWorkflowPermissionOrganization, error) {
		cc.inc("GetActionsDefaultWorkflowPermissions")
		return &github.DefaultWorkflowPermissionOrganization{
			DefaultWorkflowPermissions:   strPtr("read"),
			CanApprovePullRequestReviews: boolPtr(false),
		}, nil
	}
	m.SetActionsDefaultWorkflowPermissionsForOrgFunc = func(_ context.Context, _ string, p github.DefaultWorkflowPermissionOrganization) (*github.DefaultWorkflowPermissionOrganization, error) {
		cc.inc("SetActionsDefaultWorkflowPermissions")
		return &p, nil
	}
	m.GetSelfHostedRunnersSettingsForOrgFunc = func(_ context.Context, _ string) (*github.SelfHostedRunnersSettingsOrganization, error) {
		cc.inc("GetSelfHostedRunnersSettings")
		return &github.SelfHostedRunnersSettingsOrganization{EnabledRepositories: strPtr("none")}, nil
	}
	m.SetSelfHostedRunnersSettingsForOrgFunc = func(_ context.Context, _ string, _ github.SelfHostedRunnersSettingsOrganizationOpt) error {
		cc.inc("SetSelfHostedRunnersSettings")
		return nil
	}
	m.GetRunnerGroupsForOrgFunc = func(_ context.Context, _ string) ([]*github.RunnerGroup, error) {
		cc.inc("GetRunnerGroups")
		return nil, nil
	}

	return m
}

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

// newOrgFixture builds a realistic minimal Organization CR: enterprise plan (default),
// GitHub App config set, actions enabled for selected repositories, everything else empty.
func newOrgFixture(name string) *githubv1alpha1.Organization {
	enabled := "selected"
	return &githubv1alpha1.Organization{
		ObjectMeta: objectMeta(name),
		Spec: githubv1alpha1.OrganizationSpec{
			Login: name,
			Name:  "Perf Org " + name,
			GitHubAppConfig: &githubv1alpha1.GitHubAppConfig{
				InstallationId:        42,
				CredentialsSecretName: "perf-gh-app-credentials",
			},
			ActionsSettings: githubv1alpha1.ActionsSettings{
				EnabledRepositories: &enabled,
			},
			// Required by the CRD; empty keeps the CSC component a no-op beyond its default GET.
			CodeSecurityConfigurations: []githubv1alpha1.AttachableCodeSecurityConfigurationRef{},
		},
	}
}

// newFactory wires the production factory exactly like cmd/main.go does, but with the
// mock GitHub client manager and a no-op spread manager.
func newFactory(k8sClient client.Client, m *ghclientmock.MockGitHubClientWrapper) *reconcilerfactory.Factory {
	return &reconcilerfactory.Factory{
		ClientManager:    ghclientmock.NewGitHubMockClientFactory(m),
		K8sClient:        k8sClient,
		SpreadingManager: &testmock.NoOpSpreadManager{},
		Config:           config.Config{},
	}
}

// newFakeClient builds a fake client with the same capabilities the executor needs:
// SSA support (type converters), status subresource, and the repository org index.
func newFakeClient(scheme *runtime.Scheme, objs ...client.Object) client.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithTypeConverters(applyconfiguration.NewTypeConverter(scheme), managedfields.NewDeducedTypeConverter()).
		WithObjects(objs...).
		WithStatusSubresource(&githubv1alpha1.Organization{}).
		WithIndex(&githubv1alpha1.Repository{}, "spec.organizationRef.name", func(o client.Object) []string {
			repo, ok := o.(*githubv1alpha1.Repository)
			if !ok {
				return nil
			}
			return []string{repo.Spec.OrganizationRef.Name}
		}).
		Build()
}

// reconcileOnce runs one full factory+executor reconciliation for the org and reports
// errors via the testing helper. Used as the unit of work in tier 2 benchmarks.
func reconcileOnce(ctx context.Context, t testing.TB, f *reconcilerfactory.Factory, key types.NamespacedName) {
	t.Helper()
	executor, err := f.CreateForOrg(ctx, key)
	if err != nil {
		t.Fatalf("CreateForOrg failed: %v", err)
	}
	if err := executor.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
}

func objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: perfNamespace}
}
