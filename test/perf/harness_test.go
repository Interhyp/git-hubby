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
	"os"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	applyconfiguration "github.com/Interhyp/git-hubby/api/v1alpha1/applyconfiguration"
	"github.com/Interhyp/git-hubby/internal/config"
	"github.com/Interhyp/git-hubby/internal/mapper"
	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
	testmock "github.com/Interhyp/git-hubby/test/mock"
	"github.com/Interhyp/git-hubby/test/mock/ghclientmock"
	"github.com/google/go-github/v93/github"
	"k8s.io/apimachinery/pkg/api/errors"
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

	configureIdResolverMock(m, login, scale, cc)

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

	applyRemoteLatency(m)
	return m
}

// configureIdResolverMock configures the three bulk fetches that idresolver.New
// performs on every CreateForOrg/CreateForRepo (teams, org roles, app installations).
func configureIdResolverMock(m *ghclientmock.MockGitHubClientWrapper, login string, scale orgScale, cc *callCounter) {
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
				AppSlug: &slug,
			})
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
}

// ---------------------------------------------------------------------------
// Simulated remote latency (analogous to manifest-maestro's PERF_REMOTE_LATENCY_MS)
// ---------------------------------------------------------------------------

// remoteLatency returns the simulated per-call latency for every mocked GitHub
// call, configured via PERF_REMOTE_LATENCY_MS (default 0, i.e. no latency).
// Real-world anchor: a single GitHub REST call takes roughly 50-200 ms, so
// PERF_REMOTE_LATENCY_MS=50 makes remote round-trips visible in wall-clock
// numbers instead of pure in-process cost.
func remoteLatency() time.Duration {
	if ms, err := strconv.Atoi(os.Getenv("PERF_REMOTE_LATENCY_MS")); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return 0
}

// sleepContext blocks for d, aborting early if the context is cancelled.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// applyRemoteLatency wraps every non-nil func field of the mock so each mocked
// remote call sleeps for the configured latency before returning. Calls are
// counted by the inner functions, so latency does not affect the counters.
func applyRemoteLatency(m *ghclientmock.MockGitHubClientWrapper) {
	d := remoteLatency()
	if d <= 0 {
		return
	}
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	errType := reflect.TypeOf((*error)(nil)).Elem()
	v := reflect.ValueOf(m).Elem()
	for i := range v.NumField() {
		f := v.Field(i)
		ft := f.Type()
		if f.Kind() != reflect.Func || f.IsNil() || ft.NumIn() == 0 || ft.In(0) != ctxType {
			continue
		}
		// Snapshot the original function value: f is addressable (it points at
		// the struct field), so calling f after Set would recurse into the
		// wrapper itself.
		original := reflect.ValueOf(f.Interface())
		wrapped := reflect.MakeFunc(ft, func(args []reflect.Value) []reflect.Value {
			if err := sleepContext(args[0].Interface().(context.Context), d); err != nil {
				out := make([]reflect.Value, ft.NumOut())
				for j := range out {
					out[j] = reflect.Zero(ft.Out(j))
				}
				if ft.NumOut() > 0 && ft.Out(ft.NumOut()-1) == errType {
					out[ft.NumOut()-1] = reflect.ValueOf(err)
				}
				return out
			}
			return original.Call(args)
		})
		f.Set(wrapped)
	}
}

func boolPtr(b bool) *bool    { return &b }
func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

// newRepoTierOrgFixture builds an Organization for the repository tier: free plan,
// which makes the repo reconciler skip rulesets (non-public repo on free plan) and
// actions settings (free plan), keeping the mocked GitHub surface small.
func newRepoTierOrgFixture(name string) *githubv1alpha1.Organization {
	org := newOrgFixture(name)
	org.Spec.Plan = githubv1alpha1.PlanFree
	return org
}

// newRepoFixture builds a realistic minimal private Repository CR that stays
// converged: all boolean fields the diff mapper compares are set explicitly, so
// mapper.RepoToGithubRepo(fixture) round-trips without RepoDiffers reporting a
// difference.
func newRepoFixture(name, orgName string) *githubv1alpha1.Repository {
	return &githubv1alpha1.Repository{
		ObjectMeta: objectMeta(name),
		Spec: githubv1alpha1.RepositorySpec{
			Name:                name,
			OrganizationRef:     githubv1alpha1.OrganizationRef{Name: orgName},
			Visibility:          githubv1alpha1.VisibilityPrivate,
			DefaultBranch:       "main",
			Archived:            boolPtr(false),
			HasIssues:           boolPtr(true),
			HasProjects:         boolPtr(false),
			HasWiki:             boolPtr(false),
			HasDownloads:        boolPtr(false),
			IsTemplate:          boolPtr(false),
			DeleteBranchOnMerge: boolPtr(true),
		},
	}
}

// newRepoHappyPathMock configures the mock for a fully converged reconciliation of
// the given repository under the given (free-plan) organization: GetRepository/
// GetRepositoryByID echo the desired state back via mapper.RepoToGithubRepo, every
// other read returns the operator default, and mutation funcs are counted echo
// fallbacks so unexpected drift shows up in the reported call counts.
func newRepoHappyPathMock(org *githubv1alpha1.Organization, repo *githubv1alpha1.Repository, scale orgScale, cc *callCounter) *ghclientmock.MockGitHubClientWrapper {
	m := ghclientmock.NewMockGitHubClientWrapper()
	owner := org.GetLogin()

	configureIdResolverMock(m, owner, scale, cc)

	// Echo the desired state back so RepoDiffers reports no difference. The ID is
	// required because updateRecFieldsFromGitHub rejects repos without one; once the
	// status carries the ID, the reconciler switches to GetRepositoryByID.
	ghRepo := mapper.RepoToGithubRepo(repo)
	ghRepo.ID = int64Ptr(777)

	m.GetRepositoryFunc = func(_ context.Context, _, _ string) (*github.Repository, error) {
		cc.inc("GetRepository")
		return ghRepo, nil
	}
	m.GetRepositoryByIDFunc = func(_ context.Context, _ int64) (*github.Repository, error) {
		cc.inc("GetRepositoryByID")
		return ghRepo, nil
	}

	// --- repo component: reconcileCustomProperties ---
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

	// --- repo component: reconcileWebhooks ---
	m.ListHooksFunc = func(_ context.Context, _, _ string, _ *github.ListOptions) ([]*github.Hook, error) {
		cc.inc("ListHooks")
		return nil, nil
	}
	m.CreateHookFunc = func(_ context.Context, _, _ string, h *github.Hook) (*github.Hook, error) {
		cc.inc("CreateHook")
		return h, nil
	}
	m.DeleteHookFunc = func(_ context.Context, _, _ string, _ int64) error {
		cc.inc("DeleteHook")
		return nil
	}

	// --- repo component: reconcileRuleSets (skipped: non-public repo on free plan) ---
	m.GetAllRepositoryRulesetsFunc = func(_ context.Context, _, _ string, _ bool) ([]*github.RepositoryRuleset, error) {
		cc.inc("GetAllRepositoryRulesets")
		return nil, nil
	}
	m.CreateRepositoryRulesetFunc = func(_ context.Context, _, _ string, r *github.RepositoryRuleset) (*github.RepositoryRuleset, error) {
		cc.inc("CreateRepositoryRuleset")
		return r, nil
	}
	m.UpdateRepositoryRulesetFunc = func(_ context.Context, _, _ string, _ int64, r *github.RepositoryRuleset) (*github.RepositoryRuleset, error) {
		cc.inc("UpdateRepositoryRuleset")
		return r, nil
	}
	m.DeleteRepositoryRulesetFunc = func(_ context.Context, _, _ string, _ int64) error {
		cc.inc("DeleteRepositoryRuleset")
		return nil
	}

	// --- repo component: reconcileActionsSettings (skipped: free plan) ---
	m.GetAccessLevelForExternalWorkflowsForRepoFunc = func(_ context.Context, _, _ string) (*github.RepositoryActionsAccessLevel, error) {
		cc.inc("GetAccessLevelForExternalWorkflows")
		return &github.RepositoryActionsAccessLevel{AccessLevel: "none"}, nil
	}
	m.SetAccessLevelForExternalWorkflowsForRepoFunc = func(_ context.Context, _, _ string, _ github.RepositoryActionsAccessLevel) error {
		cc.inc("SetAccessLevelForExternalWorkflows")
		return nil
	}

	// --- repo component: reconcileTopics ---
	m.GetAllTopicsFunc = func(_ context.Context, _, _ string) ([]string, error) {
		cc.inc("GetAllTopics")
		return nil, nil
	}
	m.ReplaceAllTopicsFunc = func(_ context.Context, _, _ string, _ []string) error {
		cc.inc("ReplaceAllTopics")
		return nil
	}

	// --- repo component: reconcileAutolinks ---
	m.ListAllAutolinksFunc = func(_ context.Context, _, _ string) ([]*github.Autolink, error) {
		cc.inc("ListAllAutolinks")
		return nil, nil
	}
	m.CreateAutolinkFunc = func(_ context.Context, _, _ string, _ github.CreateAutolinkRequest) error {
		cc.inc("CreateAutolink")
		return nil
	}
	m.DeleteAutolinkFunc = func(_ context.Context, _, _ string, _ int64) error {
		cc.inc("DeleteAutolink")
		return nil
	}

	// --- repo component: reconcileDeployKeys ---
	m.ListAllDeployKeysFunc = func(_ context.Context, _, _ string) ([]*github.Key, error) {
		cc.inc("ListAllDeployKeys")
		return nil, nil
	}
	m.CreateDeployKeyFunc = func(_ context.Context, _, _ string, _ github.CreateDeployKeyRequest) error {
		cc.inc("CreateDeployKey")
		return nil
	}
	m.DeleteDeployKeyFunc = func(_ context.Context, _, _ string, _ int64) error {
		cc.inc("DeleteDeployKey")
		return nil
	}

	// --- base-settings mutation fallbacks (unexpected drift) ---
	m.EditRepositoryFunc = func(_ context.Context, _, _ string, r *github.Repository) (*github.Repository, error) {
		cc.inc("EditRepository")
		return r, nil
	}
	m.CreateRepositoryFunc = func(_ context.Context, _ string, _ github.CreateRepositoryRequest) (*github.Repository, error) {
		cc.inc("CreateRepository")
		return ghRepo, nil
	}
	m.GetBranchFunc = func(_ context.Context, _, _, _ string) (*github.Branch, error) {
		cc.inc("GetBranch")
		return &github.Branch{}, nil
	}

	applyRemoteLatency(m)
	return m
}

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
		WithStatusSubresource(&githubv1alpha1.Organization{}, &githubv1alpha1.Repository{}).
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

// reconcileRepoOnce runs one full factory+executor reconciliation for a repository.
func reconcileRepoOnce(ctx context.Context, t testing.TB, f *reconcilerfactory.Factory, key types.NamespacedName) {
	t.Helper()
	executor, err := f.CreateForRepo(ctx, key)
	if err != nil {
		t.Fatalf("CreateForRepo failed: %v", err)
	}
	if err := executor.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
}

// waitForCachedObject polls the (cached) client until the object is visible through
// it. Envtest benchmarks need this right after creating fixtures: the manager cache
// may have started an informer that already synced an empty store (e.g. field
// indexing pre-starts the informer), so the first cached Get after a direct Create
// can still race the watch event and return NotFound.
func waitForCachedObject(ctx context.Context, t testing.TB, k8s client.Client, key types.NamespacedName, obj client.Object) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := k8s.Get(ctx, key, obj)
		if err == nil {
			return
		}
		if !errors.IsNotFound(err) {
			t.Fatalf("cached get %s: %v", key, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s to appear in the client cache", key)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: perfNamespace}
}
