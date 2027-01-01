package orgrec

import (
	"context"
	"sync"
	"testing"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	applyconfiguration "github.com/Interhyp/git-hubby/api/v1alpha1/applyconfiguration"
	"github.com/Interhyp/git-hubby/internal/mapper"
	"github.com/Interhyp/git-hubby/internal/reconciler"
	"github.com/Interhyp/git-hubby/internal/reconciler/common/idresolver"
	"github.com/Interhyp/git-hubby/test/mock/ghclientmock"
	"github.com/google/go-github/v93/github"
	"io"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// This file contains per-component performance benchmarks for the organization
// reconciler. It lives in package orgrec because the component functions
// (reconcileOrganization, reconcileRulesets, ...) are unexported.
//
// Run with: go test ./internal/reconciler/orgrec/ -run '^$' -bench Component -benchmem

type benchCallCounter struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (c *benchCallCounter) inc(method string) {
	c.mu.Lock()
	c.counts[method]++
	c.mu.Unlock()
}

func (c *benchCallCounter) reset() {
	c.mu.Lock()
	c.counts = map[string]int64{}
	c.mu.Unlock()
}

func (c *benchCallCounter) snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.counts))
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}

func (c *benchCallCounter) reportPerIteration(b *testing.B) {
	snap := c.snapshot()
	for method, count := range snap {
		b.ReportMetric(float64(count)/float64(b.N), "calls/"+method)
	}
}

// benchMock configures a MockGitHubClientWrapper for a fully converged org
// (no mutations expected), mirroring the harness in test/perf.
func benchMock(org *githubv1alpha1.Organization, cc *benchCallCounter) *ghclientmock.MockGitHubClientWrapper {
	m := ghclientmock.NewMockGitHubClientWrapper()

	m.GetGitHubAppsInstallationsFunc = func(_ context.Context, _ string) ([]*github.Installation, error) {
		cc.inc("GetGitHubAppsInstallations")
		return nil, nil
	}
	m.GetAllTeamsForOrgFunc = func(_ context.Context, _ string) ([]*github.Team, error) {
		cc.inc("GetAllTeamsForOrg")
		return nil, nil
	}
	m.GetAllOrgRolesFunc = func(_ context.Context, _ string) ([]*github.CustomOrgRole, error) {
		cc.inc("GetAllOrgRoles")
		return nil, nil
	}

	m.GetOrganizationFunc = func(_ context.Context, _ string) (*github.Organization, error) {
		cc.inc("GetOrganization")
		return mapper.OrgToGithubOrg(org), nil
	}
	m.EditOrganizationFunc = func(_ context.Context, _ string, o *github.Organization) (*github.Organization, error) {
		cc.inc("EditOrganization")
		return o, nil
	}

	m.GetAllOrganizationCustomPropertiesFunc = func(_ context.Context, _ string) ([]*github.CustomProperty, error) {
		cc.inc("GetAllCustomProperties")
		return nil, nil
	}
	m.CreateOrUpdateOrganizationCustomPropertiesFunc = func(_ context.Context, _ string, props []*github.CustomProperty) ([]*github.CustomProperty, error) {
		cc.inc("CreateOrUpdateCustomProperties")
		return props, nil
	}

	m.GetAllOrganizationRulesetsFunc = func(_ context.Context, _ string, _ bool) ([]*github.RepositoryRuleset, error) {
		cc.inc("GetAllOrganizationRulesets")
		return nil, nil
	}

	m.GetCodeSecurityConfigurationsForOrgFunc = func(_ context.Context, _ string) ([]*github.CodeSecurityConfiguration, error) {
		cc.inc("GetCodeSecurityConfigurations")
		return nil, nil
	}
	m.GetDefaultCodeSecurityConfigurationsForOrgFunc = func(_ context.Context, _ string) ([]*github.CodeSecurityConfigurationWithDefaultForNewRepos, error) {
		cc.inc("GetDefaultCodeSecurityConfigurations")
		return nil, nil
	}

	m.GetActionsPermissionsForOrgFunc = func(_ context.Context, _ string) (*github.ActionsPermissions, error) {
		cc.inc("GetActionsPermissions")
		return &github.ActionsPermissions{
			EnabledRepositories: "selected",
			AllowedActions:      strPtrB("selected"),
			SHAPinningRequired:  boolPtrB(false),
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
		return &github.ArtifactPeriod{Days: intPtrB(400)}, nil
	}
	m.SetActionsRetentionForOrgFunc = func(_ context.Context, _ string, _ int) error {
		cc.inc("SetActionsRetention")
		return nil
	}
	m.GetActionsAllowedForOrgFunc = func(_ context.Context, _ string) (*github.ActionsAllowed, error) {
		cc.inc("GetActionsAllowed")
		return &github.ActionsAllowed{
			GithubOwnedAllowed: boolPtrB(false),
			VerifiedAllowed:    boolPtrB(false),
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
			DefaultWorkflowPermissions:   strPtrB("read"),
			CanApprovePullRequestReviews: boolPtrB(false),
		}, nil
	}
	m.SetActionsDefaultWorkflowPermissionsForOrgFunc = func(_ context.Context, _ string, p github.DefaultWorkflowPermissionOrganization) (*github.DefaultWorkflowPermissionOrganization, error) {
		cc.inc("SetActionsDefaultWorkflowPermissions")
		return &p, nil
	}
	m.GetSelfHostedRunnersSettingsForOrgFunc = func(_ context.Context, _ string) (*github.SelfHostedRunnersSettingsOrganization, error) {
		cc.inc("GetSelfHostedRunnersSettings")
		return &github.SelfHostedRunnersSettingsOrganization{EnabledRepositories: strPtrB("none")}, nil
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

func boolPtrB(b bool) *bool    { return &b }
func strPtrB(s string) *string { return &s }
func intPtrB(i int) *int       { return &i }

func benchOrg(name string) *githubv1alpha1.Organization {
	enabled := "selected"
	return &githubv1alpha1.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "perf-ns"},
		Spec: githubv1alpha1.OrganizationSpec{
			Login: name,
			Name:  "Perf Org " + name,
			GitHubAppConfig: &githubv1alpha1.GitHubAppConfig{
				InstallationId: 42,
			},
			ActionsSettings: githubv1alpha1.ActionsSettings{
				EnabledRepositories: &enabled,
			},
		},
	}
}

func newBenchReconciler(b *testing.B, org *githubv1alpha1.Organization, m *ghclientmock.MockGitHubClientWrapper, cc *benchCallCounter) *GitHubOrgReconciler {
	b.Helper()
	scheme := runtime.NewScheme()
	if err := githubv1alpha1.AddToScheme(scheme); err != nil {
		b.Fatal(err)
	}
	k8s := fake.NewClientBuilder().
		WithScheme(scheme).
		WithTypeConverters(applyconfiguration.NewTypeConverter(scheme), managedfields.NewDeducedTypeConverter()).
		WithObjects(org).
		WithStatusSubresource(org).
		WithIndex(&githubv1alpha1.Repository{}, "spec.organizationRef.name", func(o client.Object) []string {
			repo, ok := o.(*githubv1alpha1.Repository)
			if !ok {
				return nil
			}
			return []string{repo.Spec.OrganizationRef.Name}
		}).
		Build()

	resolver, err := idresolver.New(context.Background(), m, org.GetLogin())
	if err != nil {
		b.Fatalf("idresolver: %v", err)
	}
	cc.reset()
	return &GitHubOrgReconciler{
		Kubernetes: reconciler.Kubernetes[*githubv1alpha1.Organization]{
			Client:   k8s,
			Resource: org,
		},
		GitHub: reconciler.GitHub[string]{
			Client:   m,
			Resource: org.GetLogin(),
		},
		IdResolver: resolver,
	}
}

func init() {
	ctrllog.SetLogger(zap.New(zap.WriteTo(io.Discard), zap.UseDevMode(true)))
}

func BenchmarkComponent_Org(b *testing.B) {
	org := benchOrg("comp-org")
	cc := &benchCallCounter{counts: map[string]int64{}}
	m := benchMock(org, cc)
	rec := newBenchReconciler(b, org, m, cc)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileOrganization(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_CustomProperties(b *testing.B) {
	org := benchOrg("comp-org")
	cc := &benchCallCounter{counts: map[string]int64{}}
	m := benchMock(org, cc)
	rec := newBenchReconciler(b, org, m, cc)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileCustomProperties(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_Rulesets(b *testing.B) {
	org := benchOrg("comp-org")
	cc := &benchCallCounter{counts: map[string]int64{}}
	m := benchMock(org, cc)
	rec := newBenchReconciler(b, org, m, cc)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileRulesets(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_CodeSecurityConfigurations(b *testing.B) {
	org := benchOrg("comp-org")
	cc := &benchCallCounter{counts: map[string]int64{}}
	m := benchMock(org, cc)
	rec := newBenchReconciler(b, org, m, cc)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileCodeSecurityConfigurations(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}

func BenchmarkComponent_ActionsSettings(b *testing.B) {
	org := benchOrg("comp-org")
	cc := &benchCallCounter{counts: map[string]int64{}}
	m := benchMock(org, cc)
	rec := newBenchReconciler(b, org, m, cc)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := rec.reconcileActionsSettings(ctx); err != nil {
			b.Fatal(err)
		}
	}
	cc.reportPerIteration(b)
}
