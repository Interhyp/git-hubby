package reporec

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/mapper"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logPkg "sigs.k8s.io/controller-runtime/pkg/log"
)

func (r *GitHubRepoReconciler) reconcileTeams(ctx context.Context) error {
	log := logPkg.FromContext(ctx)

	if r.Kubernetes.Resource.Spec.Teams == nil {
		log.V(1).Info("Teams not specified in repository spec, skipping team reconciliation")
		return nil
	}

	log.V(1).Info("Reconciling repository teams on GitHub")

	existingTeams, err := r.GitHub.Client.GetAllRepositoryTeams(ctx, r.GitHub.Resource.Owner, r.GitHub.Resource.Name)
	if err != nil {
		log.Error(err, "failed to list repository teams from GitHub")
		return err
	}

	type existingTeamState struct {
		permission string
		nested     bool
	}
	existingTeamsBySlug := make(map[string]existingTeamState)
	teamsToDelete := make(map[string]string)
	for _, team := range existingTeams {
		if team == nil || team.Slug == nil {
			continue
		}
		slug := team.GetSlug()
		existingTeamsBySlug[slug] = existingTeamState{
			permission: team.GetPermission(),
			nested:     team.GetParent() != nil,
		}
		teamsToDelete[slug] = slug
	}

	var errs []error
	var unresolvedTeams []string
	var nestedCustomTeams []string
	for _, desiredTeam := range r.Kubernetes.Resource.Spec.Teams {
		var team v1alpha1.Team
		if err := r.Kubernetes.Client.Get(ctx, client.ObjectKey{
			Name:      desiredTeam.TeamRef.Name,
			Namespace: r.Kubernetes.Resource.Namespace,
		}, &team); err != nil {
			log.Error(err, "unable to fetch Team referenced in repository spec", "teamRef", desiredTeam.TeamRef.Name)
			errs = append(errs, fmt.Errorf("failed to get team %s: %w", desiredTeam.TeamRef.Name, err))
			continue
		}

		if !teamReferencesOrganization(team, r.Kubernetes.Resource.Spec.OrganizationRef) {
			log.Info("WARNING: Team referenced in repository spec does not reference the repository's organization", "teamRef", desiredTeam.TeamRef.Name, "organization", r.Kubernetes.Resource.Spec.OrganizationRef.Name)
			errs = append(errs, fmt.Errorf("team %s does not reference organization %s", desiredTeam.TeamRef.Name, r.Kubernetes.Resource.Spec.OrganizationRef.Name))
			continue
		}

		if team.Status.Slug == nil || *team.Status.Slug == "" {
			log.Info("WARNING: Team referenced in repository spec has not been synced to GitHub yet", "teamRef", desiredTeam.TeamRef.Name)
			errs = append(errs, fmt.Errorf("team %s has not been synced to GitHub yet", desiredTeam.TeamRef.Name))
			continue
		}
		slug := *team.Status.Slug

		desiredRole := mapper.NormalizeRepositoryRole(desiredTeam.Role)
		desiredPermission := mapper.RestPermissionFromRole(desiredRole)
		if existingTeam, exists := existingTeamsBySlug[slug]; exists {
			var currentPermission string
			if mapper.IsBuiltInRepositoryRole(desiredRole) {
				if existingTeam.permission == "" {
					log.Info("WARNING: Repository permission of team missing from list response, leaving it unchanged", "teamSlug", slug)
					unresolvedTeams = append(unresolvedTeams, slug)
					delete(teamsToDelete, slug)
					continue
				}
				currentPermission = mapper.RestPermissionFromRole(existingTeam.permission)
			} else {
				// IsTeamRepoBySlug also considers access inherited through a parent team. For nested
				// teams the direct grant cannot be isolated reliably, so leave the team unchanged.
				if existingTeam.nested {
					log.Info("WARNING: Repository role of nested team could not be determined for custom role, leaving it unchanged", "teamSlug", slug, "role", desiredRole)
					nestedCustomTeams = append(nestedCustomTeams, slug)
					delete(teamsToDelete, slug)
					continue
				}
				currentRole, err := r.GitHub.Client.GetRepositoryTeamRoleName(ctx, r.GitHub.Resource.Owner, slug, r.GitHub.Resource.Owner, r.GitHub.Resource.Name)
				if err != nil {
					log.Error(err, "failed to read repository role of team", "teamSlug", slug)
				}
				// Without a known role the grant cannot be compared, so it is neither updated nor removed.
				if err != nil || currentRole == "" {
					log.Info("WARNING: Repository role of team could not be determined, leaving it unchanged", "teamSlug", slug)
					unresolvedTeams = append(unresolvedTeams, slug)
					delete(teamsToDelete, slug)
					continue
				}
				currentPermission = mapper.RestPermissionFromRole(currentRole)
			}
			if strings.EqualFold(currentPermission, desiredPermission) {
				delete(teamsToDelete, slug)
				continue
			}
			log.V(1).Info("Updating repository team permission", "teamSlug", slug, "currentPermission", currentPermission, "permission", desiredPermission)
		} else {
			log.V(1).Info("Adding repository team permission", "teamSlug", slug, "permission", desiredPermission)
		}

		if err := r.GitHub.Client.AddRepositoryTeam(ctx, r.GitHub.Resource.Owner, slug, r.GitHub.Resource.Owner, r.GitHub.Resource.Name, desiredPermission); err != nil {
			log.Error(err, "failed to add or update team permission on repository", "teamSlug", slug, "permission", desiredPermission)
			return err
		}
		delete(teamsToDelete, slug)
	}

	var unresolvedErrs []error
	if len(unresolvedTeams) > 0 {
		unresolvedErrs = append(unresolvedErrs, fmt.Errorf("could not determine the repository role of teams %s; they were left unchanged", strings.Join(unresolvedTeams, ", ")))
	}
	if len(nestedCustomTeams) > 0 {
		unresolvedErrs = append(unresolvedErrs, fmt.Errorf("cannot determine the direct repository role of nested teams %s for custom roles; they were left unchanged", strings.Join(nestedCustomTeams, ", ")))
	}

	// Preserve existing access until every referenced Team is resolved; an unresolved Team could match any existing slug.
	if len(errs) > 0 {
		return errors.Join(append(errs, unresolvedErrs...)...)
	}

	for _, slug := range teamsToDelete {
		log.V(1).Info("Removing repository team", "teamSlug", slug)
		if err := r.GitHub.Client.RemoveRepositoryTeam(ctx, r.GitHub.Resource.Owner, slug, r.GitHub.Resource.Owner, r.GitHub.Resource.Name); err != nil {
			log.Error(err, "failed to remove team from repository", "teamSlug", slug)
			return err
		}
	}

	if len(unresolvedErrs) > 0 {
		return errors.Join(unresolvedErrs...)
	}
	log.V(1).Info("Successfully reconciled repository teams on GitHub")
	return nil
}

// teamReferencesOrganization reports whether the given Team references the same Organization CRD as orgRef.
func teamReferencesOrganization(team v1alpha1.Team, orgRef v1alpha1.OrganizationRef) bool {
	for _, ref := range team.Spec.OrganizationRefs {
		if ref.Name == orgRef.Name {
			return true
		}
	}
	return false
}
