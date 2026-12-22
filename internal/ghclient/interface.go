package ghclient

import (
	"context"

	"github.com/google/go-github/v93/github"
	"github.com/shurcooL/githubv4"
)

// GitHubClient defines the interface for GitHub operations used by reconcilers.
//
// RATE LIMIT CATEGORIES: REST methods use the "core" category; GraphQL methods use
// "graphql". If you add a method that calls another GitHub API category (search, code_search),
// you MUST also:
//  1. Ensure the category is listed in ratelimit.MonitoredCategories
//  2. Ensure a RATE_LIMIT_STALL_THRESHOLD_<CATEGORY> env var exists in config.RateLimitConfig
//  3. Wire it in ratelimit.ConfiguredThresholds()
//  4. Set a sensible non-zero default in config.RateLimitConfig's envDefault tag
//  5. Document the new env var in the Helm chart values.yaml
//
// Failing to do so leaves the category unprotected against rate limit exhaustion.
// A CI test (TestRateLimit/ConfiguredThresholds_coverage) will catch missing wiring for
// MonitoredCategories, but it cannot detect new API categories introduced without updating
// MonitoredCategories. The rateLimitTrackerTransport will log a runtime warning if it
// observes traffic for an uncovered category.
type GitHubClient interface {
	// QueryGraphQL executes one query into a pointer to a githubv4 query struct.
	QueryGraphQL(ctx context.Context, query any, variables map[string]any) error
	// MutateGraphQL executes one mutation into a pointer to a githubv4 mutation struct.
	MutateGraphQL(ctx context.Context, mutation any, input githubv4.Input, variables map[string]any) error

	// Organization operations
	GetOrganization(ctx context.Context, org string) (*github.Organization, error)
	EditOrganization(ctx context.Context, org string, organization *github.Organization) (*github.Organization, error)
	CreateOrUpdateOrganizationCustomProperties(ctx context.Context, org string, properties []*github.CustomProperty) ([]*github.CustomProperty, error)
	GetAllCustomPropertiesForOrganization(ctx context.Context, org string) ([]*github.CustomProperty, error)
	ListMembers(ctx context.Context, org string) ([]*github.User, error)

	// Repository operations
	GetOrgRepositories(ctx context.Context, org string) ([]*github.Repository, error)
	GetRepository(ctx context.Context, owner, repo string) (*github.Repository, error)
	GetRepositoryByID(ctx context.Context, id int64) (*github.Repository, error)
	CreateRepository(ctx context.Context, org string, repo github.CreateRepositoryRequest) (*github.Repository, error)
	EditRepository(ctx context.Context, owner, repo string, repository *github.Repository) (*github.Repository, error)
	DeleteRepository(ctx context.Context, owner, repo string) error
	GetBranch(ctx context.Context, owner, repo, branch string) (*github.Branch, error)
	GetAllCustomPropertyValues(ctx context.Context, org string, repo string) ([]*github.CustomPropertyValue, error)
	CreateOrUpdateRepositoryCustomProperties(ctx context.Context, owner string, name string, values []*github.CustomPropertyValue) error

	// Topics operations
	GetAllTopics(ctx context.Context, owner, repo string) ([]string, error)
	ReplaceAllTopics(ctx context.Context, owner, repo string, topics []string) error

	// Autolink operations
	ListAllAutolinks(ctx context.Context, owner, repo string) ([]*github.Autolink, error)
	DeleteAutolink(ctx context.Context, owner, repo string, id int64) error
	CreateAutolink(ctx context.Context, owner, repo string, autolink github.CreateAutolinkRequest) error

	// DeployKey operations
	ListAllDeployKeys(ctx context.Context, owner, repo string) ([]*github.Key, error)
	DeleteDeployKey(ctx context.Context, owner, repo string, id int64) error
	CreateDeployKey(ctx context.Context, owner, repo string, keyRequest github.CreateDeployKeyRequest) error

	// Webhook operations
	ListHooks(ctx context.Context, owner, repo string, opts *github.ListOptions) ([]*github.Hook, error)
	CreateHook(ctx context.Context, owner, repo string, hook *github.Hook) (*github.Hook, error)
	DeleteHook(ctx context.Context, owner, repo string, id int64) error

	// Repository Ruleset operations
	GetRepositoryRuleset(ctx context.Context, owner, repo string, rulesetID int64, includesParents bool) (*github.RepositoryRuleset, error)
	GetAllRepositoryRulesets(ctx context.Context, owner, repo string, includesParents bool) ([]*github.RepositoryRuleset, error)
	CreateRepositoryRuleset(ctx context.Context, owner, repo string, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error)
	UpdateRepositoryRuleset(ctx context.Context, owner, repo string, rulesetID int64, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error)
	DeleteRepositoryRuleset(ctx context.Context, owner, repo string, rulesetID int64) error

	// Organization Ruleset operations
	GetOrganizationRuleset(ctx context.Context, org string, rulesetID int64) (*github.RepositoryRuleset, error)
	GetAllOrganizationRulesets(ctx context.Context, org string, includesParents bool) ([]*github.RepositoryRuleset, error)
	CreateOrganizationRuleset(ctx context.Context, org string, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error)
	UpdateOrganizationRuleset(ctx context.Context, org string, rulesetID int64, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error)
	DeleteOrganizationRuleset(ctx context.Context, org string, rulesetID int64) error

	// Organization Code Security operations
	GetCodeSecurityConfigurationsForOrg(ctx context.Context, org string) ([]*github.CodeSecurityConfiguration, error)
	UpdateCodeSecurityConfigurationForOrg(ctx context.Context, org string, configId int64, config github.CodeSecurityConfiguration) (*github.CodeSecurityConfiguration, error)
	CreateCodeSecurityConfigurationForOrg(ctx context.Context, org string, config github.CodeSecurityConfiguration) (*github.CodeSecurityConfiguration, error)
	DeleteCodeSecurityConfigurationForOrg(ctx context.Context, org string, configId int64) error
	SetCodeSecurityConfigurationAsDefaultForOrg(ctx context.Context, org string, configId int64, newReposParam string) error
	GetDefaultCodeSecurityConfigurationsForOrg(ctx context.Context, org string) ([]*github.CodeSecurityConfigurationWithDefaultForNewRepos, error)
	AttachCodeSecurityConfigurations(ctx context.Context, org string, cscID int64, scope string, repoIDs []int64) error
	GetRepositoriesAttachedToCodeSecurityConfiguration(ctx context.Context, org string, cscID int64) ([]*github.RepositoryAttachment, error)

	// Organization Role Assignments operations
	GetAllTeamsAssignedToOrgRole(ctx context.Context, org string, role string) ([]string, error)
	AddOrgRoleAssignmentForTeam(ctx context.Context, org string, slug string, roleID int64) error
	RemoveOrgRoleAssignmentForTeam(ctx context.Context, org string, slug string, roleID int64) error
	GetAllOrgRoles(ctx context.Context, org string) ([]*github.CustomOrgRole, error)

	// Teams operations
	GetAllTeamsForOrg(ctx context.Context, org string) ([]*github.Team, error)
	GetTeamBySlug(ctx context.Context, org string, slug string) (*github.Team, error)
	EditTeamBySlug(ctx context.Context, org string, slug string, teamRequest *github.UpdateTeamRequest) (*github.Team, error)
	CreateTeam(ctx context.Context, org string, teamRequest *github.CreateTeamRequest) (*github.Team, error)
	DeleteTeamBySlug(ctx context.Context, org string, slug string) error

	// Team members operations
	GetAllTeamMembers(ctx context.Context, org string, slug string) ([]*github.User, error)
	AddTeamMember(ctx context.Context, org string, slug string, username string) error
	RemoveTeamMember(ctx context.Context, org string, slug string, username string) error

	// Repository teams operations
	// GetAllRepositoryTeams returns only teams with a direct grant; inherited access is excluded.
	GetAllRepositoryTeams(ctx context.Context, owner, repo string) ([]*github.Team, error)
	AddRepositoryTeam(ctx context.Context, org, slug, owner, repo, permission string) error
	RemoveRepositoryTeam(ctx context.Context, org, slug, owner, repo string) error
	// GetRepositoryTeamRoleName returns the role name of the team's grant on the repository.
	// It is empty when GitHub does not report one, in which case the grant cannot be compared.
	// GitHub also considers access inherited through a parent team, so callers must not use it
	// to determine direct grants for nested teams.
	GetRepositoryTeamRoleName(ctx context.Context, org, slug, owner, repo string) (string, error)

	// Repository collaborators operations
	// GetAllRepositoryCollaborators returns direct grants, with RoleName set to the
	// repository-assigned role rather than the user's effective role. RoleName is nil
	// when that role cannot be determined; such collaborators must not be changed.
	GetAllRepositoryCollaborators(ctx context.Context, owner, repo string) ([]*github.User, error)
	AddRepositoryCollaborator(ctx context.Context, owner, repo, username, permission string) error
	RemoveRepositoryCollaborator(ctx context.Context, owner, repo, username string) error

	// Team external group operations
	GetExternalGroupNamesToIDForOrg(ctx context.Context, org string) (map[string]int64, error)
	GetExternalGroupsForTeamBySlug(ctx context.Context, org string, slug string) ([]*github.ExternalGroup, error)
	AddExternalGroupToTeamBySlug(ctx context.Context, org string, slug string, group github.UpdateConnectedExternalGroupRequest) error

	// App operations
	GetGitHubAppsInstallations(ctx context.Context, org string) ([]*github.Installation, error)

	// Roles operations
	GetRoleByName(ctx context.Context, org string, roleName string) (*github.CustomOrgRole, error)
	GetAllCustomRepositoryRoles(ctx context.Context, org string) ([]*github.CustomRepoRoles, error)

	// Actions permissions
	GetActionsPermissionsForOrg(ctx context.Context, org string) (*github.ActionsPermissions, error)
	SetActionsPermissionsForOrg(ctx context.Context, org string, permissions github.ActionsPermissions) (*github.ActionsPermissions, error)
	GetActionsRetentionForOrg(ctx context.Context, org string) (*github.ArtifactPeriod, error)
	SetActionsRetentionForOrg(ctx context.Context, org string, retentionInDays int) error
	GetActionsAllowedForOrg(ctx context.Context, org string) (*github.ActionsAllowed, error)
	SetActionsAllowedForOrg(ctx context.Context, org string, allowedActions github.ActionsAllowed) (*github.ActionsAllowed, error)
	GetActionsDefaultWorkflowPermissionsForOrg(ctx context.Context, org string) (*github.DefaultWorkflowPermissionOrganization, error)
	SetActionsDefaultWorkflowPermissionsForOrg(ctx context.Context, org string, permissions github.DefaultWorkflowPermissionOrganization) (*github.DefaultWorkflowPermissionOrganization, error)
	GetSelfHostedRunnersSettingsForOrg(ctx context.Context, org string) (*github.SelfHostedRunnersSettingsOrganization, error)
	SetSelfHostedRunnersSettingsForOrg(ctx context.Context, org string, settings github.SelfHostedRunnersSettingsOrganizationOpt) error
	GetActionsEnabledRepositoriesForOrg(ctx context.Context, org string) ([]*github.Repository, error)
	SetActionsEnabledRepositoriesForOrg(ctx context.Context, org string, repoIds []int64) error
	SetActionsEnabledForRepo(ctx context.Context, owner string, repoID int64, enabled bool) error
	GetAccessLevelForExternalWorkflowsForRepo(ctx context.Context, owner string, repo string) (*github.RepositoryActionsAccessLevel, error)
	SetAccessLevelForExternalWorkflowsForRepo(ctx context.Context, owner string, repo string, accessLevel github.RepositoryActionsAccessLevel) error
	GetRunnerGroupsForOrg(ctx context.Context, org string) ([]*github.RunnerGroup, error)
	CreateRunnerGroupForOrg(ctx context.Context, org string, createRequest github.CreateRunnerGroupRequest) (*github.RunnerGroup, error)
	DeleteRunnerGroupForOrg(ctx context.Context, org string, groupID int64) error
	UpdateRunnerGroupForOrg(ctx context.Context, resource string, groupID int64, request github.UpdateRunnerGroupRequest) (*github.RunnerGroup, error)
	SetSelectedRepositoriesForRunnerGroup(ctx context.Context, resource string, groupID int64, selectedRepositoryIDs []int64) error
	GetSelectedRepositoriesForRunnerGroup(ctx context.Context, resource string, groupID int64) ([]*github.Repository, error)

	// Rate Limit
	GetRateLimit(ctx context.Context) (*github.RateLimits, error)
}
