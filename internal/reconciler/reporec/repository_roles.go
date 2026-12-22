package reporec

import "strings"

// defaultRepositoryRole is the GitHub repository role applied when a team or collaborator
// entry does not specify one.
const defaultRepositoryRole = "read"

// repositoryRole returns the role to reconcile, defaulting to defaultRepositoryRole when empty.
func repositoryRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return defaultRepositoryRole
	}
	return role
}

// restPermissionFromRole converts a GitHub repository role name into the permission value
// expected by the GitHub REST API. GitHub's REST API uses the legacy names pull and push for
// the built-in read and write roles, and passes all other built-in and custom repository roles
// through unchanged.
func restPermissionFromRole(role string) string {
	role = strings.TrimSpace(role)
	switch strings.ToLower(role) {
	case "read":
		return "pull"
	case "write":
		return "push"
	case "triage":
		return "triage"
	case "maintain":
		return "maintain"
	case "moderate":
		return "moderate"
	case "admin":
		return "admin"
	default:
		return role
	}
}
