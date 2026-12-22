package ghclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/gofri/go-github-pagination/githubpagination"
	"github.com/google/go-github/v93/github"
	"github.com/shurcooL/githubv4"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// GitHubClientWrapper is the production implementation of GitHubClient using the real GitHub API.
// It handles closing of the response body and supplying http error codes in the case of http errors.
type GitHubClientWrapper struct {
	client         *github.Client
	graphQLClient  *githubv4.Client
	registry       *ratelimit.OrgRateLimitRegistry
	orgLogin       string
	installationID int64
}

// Organization operations

func (g *GitHubClientWrapper) GetOrganization(ctx context.Context, org string) (*github.Organization, error) {
	result, response, err := g.client.Organizations.Get(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) EditOrganization(ctx context.Context, org string, organization *github.Organization) (*github.Organization, error) {
	result, response, err := g.client.Organizations.Edit(ctx, org, organization)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateOrUpdateOrganizationCustomProperties(ctx context.Context, org string, properties []*github.CustomProperty) ([]*github.CustomProperty, error) {
	result, response, err := g.client.Organizations.CreateOrUpdateCustomProperties(ctx, org, properties)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetAllCustomPropertiesForOrganization(ctx context.Context, org string) ([]*github.CustomProperty, error) {
	result, response, err := g.client.Organizations.GetAllCustomProperties(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) ListMembers(ctx context.Context, org string) ([]*github.User, error) {
	members, response, err := g.client.Organizations.ListMembers(ctx, org, nil)
	defer _closeBody(response)
	return members, _handleErrorResponse(response, err)
}

// Repository operations

func (g *GitHubClientWrapper) GetOrgRepositories(ctx context.Context, org string) ([]*github.Repository, error) {
	result, response, err := g.client.Repositories.ListByOrg(ctx, org, nil)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetRepository(ctx context.Context, owner, repo string) (*github.Repository, error) {
	result, response, err := g.client.Repositories.Get(ctx, owner, repo)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetRepositoryByID(ctx context.Context, id int64) (*github.Repository, error) {
	result, response, err := g.client.Repositories.GetByID(ctx, id)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateRepository(ctx context.Context, org string, repo github.CreateRepositoryRequest) (*github.Repository, error) {
	result, response, err := g.client.Repositories.Create(ctx, org, repo)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) EditRepository(ctx context.Context, owner, repo string, repository *github.Repository) (*github.Repository, error) {
	result, response, err := g.client.Repositories.Edit(ctx, owner, repo, repository)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

// GetBranch returns the given branch of a repository. Renamed branches are not followed (maxRedirects = 0),
// so a 404/301 error is returned for branches that do not exist under the requested name.
func (g *GitHubClientWrapper) GetBranch(ctx context.Context, owner, repo, branch string) (*github.Branch, error) {
	result, response, err := g.client.Repositories.GetBranch(ctx, owner, repo, branch, 0)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteRepository(ctx context.Context, owner, repo string) error {
	response, err := g.client.Repositories.Delete(ctx, owner, repo)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetAllCustomPropertyValues(ctx context.Context, org string, repo string) ([]*github.CustomPropertyValue, error) {
	result, response, err := g.client.Repositories.GetAllCustomPropertyValues(ctx, org, repo)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateOrUpdateRepositoryCustomProperties(ctx context.Context, org string, name string, values []*github.CustomPropertyValue) error {
	response, err := g.client.Repositories.CreateOrUpdateCustomProperties(ctx, org, name, values)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Topics operations

func (g *GitHubClientWrapper) GetAllTopics(ctx context.Context, owner, repo string) ([]string, error) {
	result, response, err := g.client.Repositories.ListAllTopics(ctx, owner, repo, nil)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) ReplaceAllTopics(ctx context.Context, owner, repo string, topics []string) error {
	_, response, err := g.client.Repositories.ReplaceAllTopics(ctx, owner, repo, topics)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Autolink operations

func (g *GitHubClientWrapper) ListAllAutolinks(ctx context.Context, owner, repo string) ([]*github.Autolink, error) {
	result, response, err := g.client.Repositories.ListAutolinks(ctx, owner, repo)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteAutolink(ctx context.Context, owner, repo string, id int64) error {
	response, err := g.client.Repositories.DeleteAutolink(ctx, owner, repo, id)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateAutolink(ctx context.Context, owner, repo string, autolink github.CreateAutolinkRequest) error {
	_, response, err := g.client.Repositories.CreateAutolink(ctx, owner, repo, autolink)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// DeployKeys operations

func (g *GitHubClientWrapper) ListAllDeployKeys(ctx context.Context, owner, repo string) ([]*github.Key, error) {
	result, response, err := g.client.Repositories.ListKeys(ctx, owner, repo, nil)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteDeployKey(ctx context.Context, owner, repo string, id int64) error {
	response, err := g.client.Repositories.DeleteKey(ctx, owner, repo, id)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateDeployKey(ctx context.Context, owner, repo string, request github.CreateDeployKeyRequest) error {
	_, response, err := g.client.Repositories.CreateKey(ctx, owner, repo, request)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Webhook operations

func (g *GitHubClientWrapper) ListHooks(ctx context.Context, owner, repo string, opts *github.ListOptions) ([]*github.Hook, error) {
	result, response, err := g.client.Repositories.ListHooks(ctx, owner, repo, opts)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateHook(ctx context.Context, owner, repo string, hook *github.Hook) (*github.Hook, error) {
	result, response, err := g.client.Repositories.CreateHook(ctx, owner, repo, hook)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteHook(ctx context.Context, owner, repo string, id int64) error {
	response, err := g.client.Repositories.DeleteHook(ctx, owner, repo, id)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Repository Ruleset operations

func (g *GitHubClientWrapper) GetRepositoryRuleset(ctx context.Context, owner, repo string, rulesetID int64, includesParents bool) (*github.RepositoryRuleset, error) {
	ruleset, response, err := g.client.Repositories.GetRuleset(ctx, owner, repo, rulesetID, includesParents)
	defer _closeBody(response)
	return ruleset, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetAllRepositoryRulesets(ctx context.Context, owner, repo string, includesParents bool) ([]*github.RepositoryRuleset, error) {
	opts := &github.RepositoryListRulesetsOptions{IncludesParents: &includesParents}
	rulesets, response, err := g.client.Repositories.GetAllRulesets(ctx, owner, repo, opts)
	defer _closeBody(response)
	return rulesets, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateRepositoryRuleset(ctx context.Context, owner, repo string, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error) {
	result, response, err := g.client.Repositories.CreateRuleset(ctx, owner, repo, *ruleset)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) UpdateRepositoryRuleset(ctx context.Context, owner, repo string, rulesetID int64, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error) {
	result, response, err := g.client.Repositories.UpdateRuleset(ctx, owner, repo, rulesetID, *ruleset)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteRepositoryRuleset(ctx context.Context, owner, repo string, rulesetID int64) error {
	response, err := g.client.Repositories.DeleteRuleset(ctx, owner, repo, rulesetID)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Organization Ruleset operations

func (g *GitHubClientWrapper) GetOrganizationRuleset(ctx context.Context, org string, rulesetID int64) (*github.RepositoryRuleset, error) {
	ruleset, response, err := g.client.Organizations.GetRepositoryRuleset(ctx, org, rulesetID)
	defer _closeBody(response)
	return ruleset, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetAllOrganizationRulesets(ctx context.Context, org string, includeParents bool) ([]*github.RepositoryRuleset, error) {
	rulesets, response, err := g.client.Organizations.ListAllRepositoryRulesets(ctx, org, nil)
	defer _closeBody(response)
	if !includeParents {
		var filteredRulesets []*github.RepositoryRuleset
		for _, ruleset := range rulesets {
			if ruleset.SourceType != nil && *ruleset.SourceType == github.RulesetSourceTypeOrganization {
				filteredRulesets = append(filteredRulesets, ruleset)
			}
		}
		rulesets = filteredRulesets
	}
	return rulesets, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateOrganizationRuleset(ctx context.Context, org string, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error) {
	result, response, err := g.client.Organizations.CreateRepositoryRuleset(ctx, org, *ruleset)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) UpdateOrganizationRuleset(ctx context.Context, org string, rulesetID int64, ruleset *github.RepositoryRuleset) (*github.RepositoryRuleset, error) {
	result, response, err := g.client.Organizations.UpdateRepositoryRuleset(ctx, org, rulesetID, *ruleset)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteOrganizationRuleset(ctx context.Context, org string, rulesetID int64) error {
	response, err := g.client.Organizations.DeleteRepositoryRuleset(ctx, org, rulesetID)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Code Security operations

func (g *GitHubClientWrapper) GetCodeSecurityConfigurationsForOrg(ctx context.Context, org string) ([]*github.CodeSecurityConfiguration, error) {
	result, response, err := g.client.Organizations.ListCodeSecurityConfigurations(ctx, org, nil)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) UpdateCodeSecurityConfigurationForOrg(ctx context.Context, org string, configId int64, config github.CodeSecurityConfiguration) (*github.CodeSecurityConfiguration, error) {
	result, response, err := g.client.Organizations.UpdateCodeSecurityConfiguration(ctx, org, configId, config)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateCodeSecurityConfigurationForOrg(ctx context.Context, org string, config github.CodeSecurityConfiguration) (*github.CodeSecurityConfiguration, error) {
	result, response, err := g.client.Organizations.CreateCodeSecurityConfiguration(ctx, org, config)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteCodeSecurityConfigurationForOrg(ctx context.Context, org string, configId int64) error {
	response, err := g.client.Organizations.DeleteCodeSecurityConfiguration(ctx, org, configId)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) SetCodeSecurityConfigurationAsDefaultForOrg(ctx context.Context, org string, configId int64, newReposParam string) error {
	_, response, err := g.client.Organizations.SetDefaultCodeSecurityConfiguration(ctx, org, configId, newReposParam)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetDefaultCodeSecurityConfigurationsForOrg(ctx context.Context, org string) ([]*github.CodeSecurityConfigurationWithDefaultForNewRepos, error) {
	result, response, err := g.client.Organizations.ListDefaultCodeSecurityConfigurations(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) AttachCodeSecurityConfigurations(ctx context.Context, org string, cscID int64, scope string, repoIDs []int64) error {
	response, err := g.client.Organizations.AttachCodeSecurityConfigurationToRepositories(ctx, org, cscID, scope, repoIDs)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetRepositoriesAttachedToCodeSecurityConfiguration(ctx context.Context, org string, cscID int64) ([]*github.RepositoryAttachment, error) {
	result, response, err := g.client.Organizations.ListCodeSecurityConfigurationRepositories(ctx, org, cscID, nil)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

// Organization Role Assignments operations
func (g *GitHubClientWrapper) GetAllTeamsAssignedToOrgRole(ctx context.Context, org string, roleName string) ([]string, error) {
	result := make([]string, 0)
	roleID, err := g.getRoleIDForRoleName(ctx, org, roleName)
	if err != nil {
		return result, err
	}
	teams, response, err := g.client.Organizations.ListTeamsAssignedToOrgRole(ctx, org, roleID, nil)
	defer _closeBody(response)
	if err != nil {
		return result, _handleErrorResponse(response, err)
	}
	for _, team := range teams {
		result = append(result, team.GetSlug())
	}
	return result, nil
}

func (g *GitHubClientWrapper) GetAllOrgRoles(ctx context.Context, org string) ([]*github.CustomOrgRole, error) {
	roles, response, err := g.client.Organizations.ListRoles(ctx, org)
	defer _closeBody(response)
	if err != nil {
		return nil, _handleErrorResponse(response, err)
	}
	return roles.CustomRepoRoles, nil
}

func (g *GitHubClientWrapper) AddOrgRoleAssignmentForTeam(ctx context.Context, org string, team string, roleID int64) error {
	response, err := g.client.Organizations.AssignOrgRoleToTeam(ctx, org, team, roleID)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) RemoveOrgRoleAssignmentForTeam(ctx context.Context, org string, team string, roleID int64) error {
	response, err := g.client.Organizations.RemoveOrgRoleFromTeam(ctx, org, team, roleID)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) getRoleIDForRoleName(ctx context.Context, org string, role string) (int64, error) {
	var roleID int64
	roles, response, err := g.client.Organizations.ListRoles(ctx, org)
	defer _closeBody(response)
	if err != nil {
		return roleID, err
	}
	for _, currentRole := range roles.CustomRepoRoles {
		if *currentRole.Name == role {
			roleID = *currentRole.ID
			break
		}
	}
	if roleID == 0 {
		return roleID, fmt.Errorf("role %s not found for organization %s", role, org)
	}
	return roleID, nil
}

// Team operations

func (g *GitHubClientWrapper) GetAllTeamsForOrg(ctx context.Context, org string) ([]*github.Team, error) {
	result, response, err := g.client.Teams.ListTeams(ctx, org, nil)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetTeamBySlug(ctx context.Context, org string, slug string) (*github.Team, error) {
	result, response, err := g.client.Teams.GetTeamBySlug(ctx, org, slug)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) EditTeamBySlug(ctx context.Context, org string, slug string, request *github.UpdateTeamRequest) (*github.Team, error) {
	result, response, err := g.client.Teams.UpdateTeamBySlug(ctx, org, slug, *request)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateTeam(ctx context.Context, org string, request *github.CreateTeamRequest) (*github.Team, error) {
	result, response, err := g.client.Teams.CreateTeam(ctx, org, *request)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteTeamBySlug(ctx context.Context, org string, slug string) error {
	response, err := g.client.Teams.DeleteTeamBySlug(ctx, org, slug)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Team members operations

func (g *GitHubClientWrapper) GetAllTeamMembers(ctx context.Context, org string, slug string) ([]*github.User, error) {
	users, response, err := g.client.Teams.ListTeamMembersBySlug(ctx, org, slug, nil)
	defer _closeBody(response)
	return users, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) AddTeamMember(ctx context.Context, org string, slug string, username string) error {
	_, response, err := g.client.Teams.AddTeamMembershipBySlug(ctx, org, slug, username, github.AddTeamMembershipRequest{})
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) RemoveTeamMember(ctx context.Context, org string, slug string, username string) error {
	response, err := g.client.Teams.RemoveTeamMembershipBySlug(ctx, org, slug, username)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Repository team permissions operations

// GetAllRepositoryTeams returns the teams with a direct grant on the repository. Teams that only inherit
// access from their organization or enterprise are excluded because they cannot be managed on the repository.
// A response without access_source is treated as direct.
func (g *GitHubClientWrapper) GetAllRepositoryTeams(ctx context.Context, owner, repo string) ([]*github.Team, error) {
	teams, response, err := g.client.Repositories.ListTeams(ctx, owner, repo, nil)
	defer _closeBody(response)
	if err != nil {
		return nil, _handleErrorResponse(response, err)
	}
	direct := make([]*github.Team, 0, len(teams))
	for _, team := range teams {
		if source := team.GetAccessSource(); source != "" && source != "direct" {
			continue
		}
		direct = append(direct, team)
	}
	return direct, nil
}

func (g *GitHubClientWrapper) AddRepositoryTeam(ctx context.Context, org, slug, owner, repo, permission string) error {
	response, err := g.client.Teams.AddTeamRepoBySlug(ctx, org, slug, owner, repo, github.AddTeamRepoRequest{Permission: new(permission)})
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) RemoveRepositoryTeam(ctx context.Context, org, slug, owner, repo string) error {
	response, err := g.client.Teams.RemoveTeamRepoBySlug(ctx, org, slug, owner, repo)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// GetRepositoryTeamRoleName reads the role name from the team's repository permission endpoint. The
// repository team list reports only the legacy permission, which cannot identify custom roles.
func (g *GitHubClientWrapper) GetRepositoryTeamRoleName(ctx context.Context, org, slug, owner, repo string) (string, error) {
	result, response, err := g.client.Teams.IsTeamRepoBySlug(ctx, org, slug, owner, repo)
	defer _closeBody(response)
	if err != nil {
		return "", _handleErrorResponse(response, err)
	}
	return result.GetRoleName(), nil
}

// Repository collaborators operations

// collaboratorPermissionSource is one grant source from a collaborator's permissionSources list.
// Organization sources (organization ownership or base permissions) have a null roleName and
// are identified by permission instead.
type collaboratorPermissionSource struct {
	Permission githubv4.String
	RoleName   *githubv4.String
	Source     struct {
		TypeName githubv4.String `graphql:"__typename"`
	}
}

// collaboratorEdge is a direct collaborator edge returned by the GraphQL API.
//
// GitHub quirk: permissionSources can include a redundant Repository source that mirrors an
// Organization role. For example, an organization owner with a direct write grant receives
// Organization ADMIN (roleName null), Repository WRITE ("write"), and Repository ADMIN
// ("admin"). The Repository ADMIN entry is not a second direct grant; directRepositoryRole
// filters Repository sources that match an Organization role before selecting the direct one.
type collaboratorEdge struct {
	Node struct {
		Login githubv4.String
	}
	PermissionSources []collaboratorPermissionSource
}

// GetAllRepositoryCollaborators returns every direct collaborator. RoleName is the role of the
// direct repository grant and is nil when that role cannot be determined.
func (g *GitHubClientWrapper) GetAllRepositoryCollaborators(ctx context.Context, owner, repo string) ([]*github.User, error) {
	edges, err := g.listDirectCollaboratorEdges(ctx, owner, repo)
	if err != nil {
		return nil, fmt.Errorf("list direct collaborators for %s/%s: %w", owner, repo, err)
	}
	log := logf.FromContext(ctx)
	users := make([]*github.User, 0, len(edges))
	for _, edge := range edges {
		login := string(edge.Node.Login)
		user := &github.User{Login: new(login)}
		role, err := directRepositoryRole(edge)
		if err != nil {
			log.Info("WARNING: Repository role of collaborator could not be determined", "collaborator", login, "reason", err.Error())
		} else {
			user.RoleName = new(role)
		}
		users = append(users, user)
	}
	return users, nil
}

// listDirectCollaboratorEdges pages through all direct collaborators. A failed page or a malformed
// collaborator identity fails the whole listing, because a partial listing could hide collaborators.
func (g *GitHubClientWrapper) listDirectCollaboratorEdges(ctx context.Context, owner, repo string) ([]collaboratorEdge, error) {
	fetchPage := func(ctx context.Context, cursor *githubv4.String) (GraphQLPage[collaboratorEdge], error) {
		var query struct {
			Repository *struct {
				Collaborators *struct {
					Edges    []collaboratorEdge
					PageInfo *struct {
						HasNextPage bool
						EndCursor   githubv4.String
					}
				} `graphql:"collaborators(first: 100, after: $cursor, affiliation: DIRECT)"`
			} `graphql:"repository(owner: $owner, name: $repo)"`
		}
		if err := g.QueryGraphQL(ctx, &query, map[string]any{
			"owner":  githubv4.String(owner),
			"repo":   githubv4.String(repo),
			"cursor": cursor,
		}); err != nil {
			return GraphQLPage[collaboratorEdge]{}, err
		}
		if query.Repository == nil || query.Repository.Collaborators == nil {
			return GraphQLPage[collaboratorEdge]{}, fmt.Errorf("repository %s/%s or its collaborators are unavailable", owner, repo)
		}
		page := query.Repository.Collaborators
		if page.Edges == nil || page.PageInfo == nil {
			return GraphQLPage[collaboratorEdge]{}, fmt.Errorf("repository %s/%s returned an incomplete collaborator page", owner, repo)
		}
		return GraphQLPage[collaboratorEdge]{Items: page.Edges, HasMore: page.PageInfo.HasNextPage, Cursor: page.PageInfo.EndCursor}, nil
	}

	var edges []collaboratorEdge
	seen := make(map[string]struct{})
	for edge, err := range IterateGraphQL(ctx, nil, fetchPage) {
		if err != nil {
			return nil, err
		}
		login := string(edge.Node.Login)
		if login == "" {
			return nil, errors.New("collaborator has no login")
		}
		key := strings.ToLower(login)
		if _, ok := seen[key]; ok {
			return nil, fmt.Errorf("duplicate collaborator %q", login)
		}
		seen[key] = struct{}{}
		edges = append(edges, edge)
	}
	return edges, nil
}

// roleName returns the role name granted by the source, preserving its original casing.
func (s collaboratorPermissionSource) roleName() (string, error) {
	if s.RoleName == nil {
		return "", errors.New("permission source has no role name")
	}
	roleName := strings.TrimSpace(string(*s.RoleName))
	if roleName == "" {
		return "", errors.New("permission source has no role name")
	}
	return roleName, nil
}

// roleIdentity returns a case-insensitive identity for the role granted by a permission source.
// Organization sources have a null roleName and fall back to their base permission.
func (s collaboratorPermissionSource) roleIdentity() (string, error) {
	if roleName, err := s.roleName(); err == nil {
		return strings.ToLower(roleName), nil
	}
	permission := strings.ToLower(strings.TrimSpace(string(s.Permission)))
	if permission == "" {
		return "", errors.New("permission source has no role name or permission")
	}
	return permission, nil
}

// directRepositoryRole returns the API role name of the collaborator's direct repository grant,
// ignoring inherited team and organization grants.
//
// GitHub quirk: for organization owners and administrators, permissionSources contains a
// redundant Repository source that mirrors the Organization ADMIN grant. An owner with a
// direct write grant therefore returns Organization ADMIN (roleName null), Repository WRITE
// ("write"), and Repository ADMIN ("admin"). The Repository ADMIN entry is not another direct
// assignment; Repository sources whose role identity matches an Organization role are filtered
// out before selecting the direct grant.
//
// The edge must come from collaborators(affiliation: DIRECT). If the only Repository source
// mirrors an Organization role, the direct grant must have that same role (for example an
// organization owner explicitly granted direct admin).
func directRepositoryRole(edge collaboratorEdge) (string, error) {
	orgRoles := make(map[string]struct{})
	for _, source := range edge.PermissionSources {
		if source.Source.TypeName != "Organization" {
			continue
		}
		role, err := source.roleIdentity()
		if err != nil {
			return "", err
		}
		if role != "none" {
			orgRoles[role] = struct{}{}
		}
	}

	directRoles := make(map[string]string)
	orgMirrors := make(map[string]struct{})
	for _, source := range edge.PermissionSources {
		if source.Source.TypeName != "Repository" {
			continue
		}
		identity, err := source.roleIdentity()
		if err != nil {
			return "", err
		}
		if _, mirrored := orgRoles[identity]; mirrored {
			orgMirrors[identity] = struct{}{}
			continue
		}
		// A direct grant must carry a roleName: permission loses maintain, triage, and custom
		// role information, so falling back to it could misclassify the direct role.
		roleName, err := source.roleName()
		if err != nil {
			return "", err
		}
		directRoles[identity] = roleName
	}

	if len(directRoles) == 1 {
		for _, roleName := range directRoles {
			return apiRoleName(roleName), nil
		}
	}
	if len(directRoles) > 1 {
		return "", errors.New("ambiguous repository role")
	}
	if len(orgMirrors) == 1 {
		for role := range orgMirrors {
			return apiRoleName(role), nil
		}
	}
	if len(orgMirrors) > 1 {
		return "", errors.New("ambiguous repository role")
	}
	return "", errors.New("no repository permission source")
}

// apiRoleName maps a GitHub repository role name to the name the REST API accepts. The legacy
// base roles are read and write in GraphQL, but pull and push in the REST API. Other built-in
// roles are normalized to lowercase; custom repository role names are returned unchanged.
func apiRoleName(roleName string) string {
	trimmed := strings.TrimSpace(roleName)
	switch role := strings.ToLower(trimmed); role {
	case "read":
		return "pull"
	case "write":
		return "push"
	case "triage", "maintain", "moderate", "admin":
		return role
	default:
		return trimmed
	}
}

func (g *GitHubClientWrapper) AddRepositoryCollaborator(ctx context.Context, owner, repo, username, permission string) error {
	_, response, err := g.client.Repositories.AddCollaborator(ctx, owner, repo, username, github.AddCollaboratorRequest{Permission: new(permission)})
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) RemoveRepositoryCollaborator(ctx context.Context, owner, repo, username string) error {
	response, err := g.client.Repositories.RemoveCollaborator(ctx, owner, repo, username)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// Team IDP group operations
func (g *GitHubClientWrapper) GetExternalGroupsForTeamBySlug(ctx context.Context, org string, slug string) ([]*github.ExternalGroup, error) {
	result, response, err := g.client.Teams.ListExternalGroupsForTeamBySlug(ctx, org, slug)
	defer _closeBody(response)
	if err != nil {
		return nil, _handleErrorResponse(response, err)
	}
	return result.Groups, nil
}

func (g *GitHubClientWrapper) GetExternalGroupNamesToIDForOrg(ctx context.Context, org string) (map[string]int64, error) {
	result, response, err := g.client.Teams.ListExternalGroups(ctx, org, nil)
	defer _closeBody(response)
	groupNamesToId := make(map[string]int64)
	if err != nil {
		return groupNamesToId, _handleErrorResponse(response, err)
	}
	for _, group := range result.Groups {
		if group.GroupName != nil && group.GroupID != nil {
			groupNamesToId[*group.GroupName] = *group.GroupID
		}
	}
	return groupNamesToId, nil
}

func (g *GitHubClientWrapper) AddExternalGroupToTeamBySlug(ctx context.Context, org string, slug string, group github.UpdateConnectedExternalGroupRequest) error {
	_, response, err := g.client.Teams.UpdateConnectedExternalGroup(ctx, org, slug, group)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

// GitHub App operations
func (g *GitHubClientWrapper) GetGitHubAppsInstallations(ctx context.Context, org string) ([]*github.Installation, error) {
	// github pagination creates EOF errors when listing enabled repos, so disabling pagination and handling it manually in the wrapper
	ctx = githubpagination.WithOverrideConfig(ctx, githubpagination.WithPaginationDisabled())
	installations := make([]*github.Installation, 0)
	result, response, err := g.client.Organizations.ListInstallations(ctx, org, &github.ListOptions{PerPage: 100})
	_closeBody(response)
	if err != nil {
		return nil, _handleErrorResponse(response, err)
	}
	if result != nil {
		installations = result.Installations
		nextPage := response.NextPage
		for nextPage != 0 && nextPage <= response.LastPage {
			result, response, err = g.client.Organizations.ListInstallations(ctx, org, &github.ListOptions{Page: nextPage, PerPage: 100})
			_closeBody(response)
			if err != nil {
				return nil, _handleErrorResponse(response, err)
			}
			nextPage = response.NextPage
			if result != nil {
				installations = append(installations, result.Installations...)
			}
		}
	}
	return installations, _handleErrorResponse(response, err)
}

// Role operations

func (g *GitHubClientWrapper) GetRoleByName(ctx context.Context, org string, roleName string) (*github.CustomOrgRole, error) {
	// GitHub allows for up to 20 custom roles per org + 8 built-in roles. so fetching all and filtering is acceptable here.
	roles, response, err := g.client.Organizations.ListRoles(ctx, org)
	defer _closeBody(response)
	if err != nil {
		return nil, _handleErrorResponse(response, err)
	}
	for _, role := range roles.CustomRepoRoles {
		if role.GetName() == roleName {
			return role, _handleErrorResponse(response, err)
		}
	}
	return nil, fmt.Errorf("failed to find role named %s in organization %s", roleName, org)
}

func (g *GitHubClientWrapper) GetAllCustomRepositoryRoles(ctx context.Context, org string) ([]*github.CustomRepoRoles, error) {
	roles, response, err := g.client.Organizations.ListCustomRepoRoles(ctx, org)
	defer _closeBody(response)
	if err != nil {
		return nil, _handleErrorResponse(response, err)
	}
	if roles == nil {
		return nil, nil
	}
	return roles.CustomRepoRoles, nil
}

// Actions permissions
func (g *GitHubClientWrapper) GetActionsPermissionsForOrg(ctx context.Context, org string) (*github.ActionsPermissions, error) {
	result, response, err := g.client.Actions.GetActionsPermissions(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}
func (g *GitHubClientWrapper) SetActionsPermissionsForOrg(ctx context.Context, org string, permissions github.ActionsPermissions) (*github.ActionsPermissions, error) {
	result, response, err := g.client.Actions.UpdateActionsPermissions(ctx, org, permissions)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetActionsRetentionForOrg(ctx context.Context, org string) (*github.ArtifactPeriod, error) {
	result, response, err := g.client.Actions.GetArtifactAndLogRetentionPeriodInOrganization(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}
func (g *GitHubClientWrapper) SetActionsRetentionForOrg(ctx context.Context, org string, retentionInDays int) error {
	response, err := g.client.Actions.UpdateArtifactAndLogRetentionPeriodInOrganization(ctx, org, github.ArtifactPeriodOpt{Days: retentionInDays})
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetActionsAllowedForOrg(ctx context.Context, org string) (*github.ActionsAllowed, error) {
	result, response, err := g.client.Actions.GetActionsAllowed(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}
func (g *GitHubClientWrapper) SetActionsAllowedForOrg(ctx context.Context, org string, allowedActions github.ActionsAllowed) (*github.ActionsAllowed, error) {
	result, response, err := g.client.Actions.UpdateActionsAllowed(ctx, org, allowedActions)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetActionsDefaultWorkflowPermissionsForOrg(ctx context.Context, org string) (*github.DefaultWorkflowPermissionOrganization, error) {
	result, response, err := g.client.Actions.GetDefaultWorkflowPermissionsInOrganization(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}
func (g *GitHubClientWrapper) SetActionsDefaultWorkflowPermissionsForOrg(ctx context.Context, org string, permissions github.DefaultWorkflowPermissionOrganization) (*github.DefaultWorkflowPermissionOrganization, error) {
	result, response, err := g.client.Actions.UpdateDefaultWorkflowPermissionsInOrganization(ctx, org, permissions)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetSelfHostedRunnersSettingsForOrg(ctx context.Context, org string) (*github.SelfHostedRunnersSettingsOrganization, error) {
	result, response, err := g.client.Actions.GetSelfHostedRunnersSettingsInOrganization(ctx, org)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}
func (g *GitHubClientWrapper) SetSelfHostedRunnersSettingsForOrg(ctx context.Context, org string, settings github.SelfHostedRunnersSettingsOrganizationOpt) error {
	response, err := g.client.Actions.UpdateSelfHostedRunnersSettingsInOrganization(ctx, org, settings)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetActionsEnabledRepositoriesForOrg(ctx context.Context, org string) ([]*github.Repository, error) {
	// github pagination creates EOF errors when listing enabled repos, so disabling pagination and handling it manually in the wrapper
	ctx = githubpagination.WithOverrideConfig(ctx, githubpagination.WithPaginationDisabled())
	repos := make([]*github.Repository, 0)
	result, response, err := g.client.Actions.ListEnabledReposInOrg(ctx, org, &github.ListOptions{PerPage: 100})
	_closeBody(response)
	if err != nil {
		return nil, _handleErrorResponse(response, err)
	}
	if result != nil {
		repos = result.Repositories
		nextPage := response.NextPage
		for nextPage != 0 && nextPage <= response.LastPage {
			result, response, err = g.client.Actions.ListEnabledReposInOrg(ctx, org, &github.ListOptions{Page: nextPage, PerPage: 100})
			_closeBody(response)
			if err != nil {
				return nil, _handleErrorResponse(response, err)
			}
			nextPage = response.NextPage
			repos = append(repos, result.Repositories...)
		}
	}
	return repos, nil
}

func (g *GitHubClientWrapper) SetActionsEnabledRepositoriesForOrg(ctx context.Context, org string, repoIds []int64) error {
	response, err := g.client.Actions.SetEnabledReposInOrg(ctx, org, repoIds)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) SetActionsEnabledForRepo(ctx context.Context, owner string, repoID int64, enabled bool) error {
	var response *github.Response
	var err error
	if enabled {
		response, err = g.client.Actions.AddEnabledReposInOrg(ctx, owner, repoID)
	} else {
		response, err = g.client.Actions.RemoveEnabledReposInOrg(ctx, owner, repoID)
	}
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetAccessLevelForExternalWorkflowsForRepo(ctx context.Context, owner string, repo string) (*github.RepositoryActionsAccessLevel, error) {
	result, response, err := g.client.Repositories.GetActionsAccessLevel(ctx, owner, repo)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}
func (g *GitHubClientWrapper) SetAccessLevelForExternalWorkflowsForRepo(ctx context.Context, owner string, repo string, accessLevel github.RepositoryActionsAccessLevel) error {
	response, err := g.client.Repositories.EditActionsAccessLevel(ctx, owner, repo, accessLevel)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) GetRunnerGroupsForOrg(ctx context.Context, org string) ([]*github.RunnerGroup, error) {
	result, response, err := g.client.Actions.ListOrganizationRunnerGroups(ctx, org, nil)
	defer _closeBody(response)
	rgs := make([]*github.RunnerGroup, 0)
	if result != nil {
		rgs = result.RunnerGroups
	}
	return rgs, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) CreateRunnerGroupForOrg(ctx context.Context, org string, createRequest github.CreateRunnerGroupRequest) (*github.RunnerGroup, error) {
	result, response, err := g.client.Actions.CreateOrganizationRunnerGroup(ctx, org, createRequest)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) UpdateRunnerGroupForOrg(ctx context.Context, org string, groupID int64, updateRequest github.UpdateRunnerGroupRequest) (*github.RunnerGroup, error) {
	result, response, err := g.client.Actions.UpdateOrganizationRunnerGroup(ctx, org, groupID, updateRequest)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) DeleteRunnerGroupForOrg(ctx context.Context, org string, groupID int64) error {
	runnersList, _, err := g.client.Actions.ListRunnerGroupRunners(ctx, org, groupID, nil)
	if err != nil {
		return _handleErrorResponse(nil, err)
	}
	for _, runner := range runnersList.Runners {
		_, err := g.client.Actions.RemoveRunnerGroupRunners(ctx, org, groupID, runner.GetID())
		if err != nil {
			return _handleErrorResponse(nil, err)
		}
	}
	response, err := g.client.Actions.DeleteOrganizationRunnerGroup(ctx, org, groupID)
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}

func (g *GitHubClientWrapper) SetSelectedRepositoriesForRunnerGroup(ctx context.Context, resource string, groupID int64, selectedRepositoryIDs []int64) error {
	response, err := g.client.Actions.SetRepositoryAccessRunnerGroup(ctx, resource, groupID, github.SetRepoAccessRunnerGroupRequest{SelectedRepositoryIDs: selectedRepositoryIDs})
	defer _closeBody(response)
	return _handleErrorResponse(response, err)
}
func (g *GitHubClientWrapper) GetSelectedRepositoriesForRunnerGroup(ctx context.Context, resource string, groupID int64) ([]*github.Repository, error) {
	result, response, err := g.client.Actions.ListRepositoryAccessRunnerGroup(ctx, resource, groupID, nil)
	defer _closeBody(response)
	repos := make([]*github.Repository, 0)
	if result != nil {
		repos = result.Repositories
	}
	return repos, _handleErrorResponse(response, err)
}

// Rate Limit operations

func (g *GitHubClientWrapper) GetRateLimit(ctx context.Context) (*github.RateLimits, error) {
	result, response, err := g.client.RateLimit.Get(ctx)
	defer _closeBody(response)
	return result, _handleErrorResponse(response, err)
}

// helpers/utils

func _closeBody(response *github.Response) {
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
}

func _handleErrorResponse(response *github.Response, err error) error {
	if response == nil {
		return err
	}
	var ghErr error
	httpResponse := _getHTTPResponse(response, err)
	if httpResponse != nil {
		ghErr = github.CheckResponse(httpResponse)
		if err != nil && ghErr != nil {
			err = errors.Join(ghErr, err)
		}
	}
	defer func() {
		if httpResponse != nil && httpResponse.Body != nil {
			_ = httpResponse.Body.Close()
		}
	}()
	return err
}

func _getHTTPResponse(response *github.Response, err error) *http.Response {
	var result *http.Response
	if response != nil {
		result = response.Response
	}
	var httpErr *ghinstallation.HTTPError
	if response == nil && errors.As(err, &httpErr) && httpErr != nil {
		result = httpErr.Response
	}
	return result
}
