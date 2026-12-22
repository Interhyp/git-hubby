package mapper

import (
	"slices"
	"strings"
)

const (
	roleRead       = "read"
	roleAdmin      = "admin"
	roleMaintain   = "maintain"
	roleModerate   = "moderate"
	roleTriage     = "triage"
	roleWrite      = "write"
	permissionPull = "pull"
	permissionPush = "push"
)

// DefaultRepositoryRole is the GitHub repository role applied when a team or collaborator
// entry does not specify one.
var DefaultRepositoryRole = roleRead

// BuiltInRepositoryRoles lists the built-in GitHub repository roles.
var BuiltInRepositoryRoles = []string{roleAdmin, roleMaintain, roleModerate, roleRead, roleTriage, roleWrite}

// NormalizeRepositoryRole returns the role to reconcile, defaulting to DefaultRepositoryRole when empty.
func NormalizeRepositoryRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return DefaultRepositoryRole
	}
	return role
}

// IsBuiltInRepositoryRole reports whether role is a built-in GitHub repository role (case-insensitive).
func IsBuiltInRepositoryRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	return slices.Contains(BuiltInRepositoryRoles, role)
}

// RestPermissionFromRole maps a GitHub repository role to the REST API permission value.
func RestPermissionFromRole(role string) string {
	role = strings.TrimSpace(role)
	switch strings.ToLower(role) {
	case roleRead:
		return permissionPull
	case roleWrite:
		return permissionPush
	case roleTriage:
		return roleTriage
	case roleMaintain:
		return roleMaintain
	case roleModerate:
		return roleModerate
	case roleAdmin:
		return roleAdmin
	default:
		return role
	}
}
