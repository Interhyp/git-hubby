package v1alpha1

import (
	"context"
	baseerrors "errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"text/template"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/ghclient"
	"github.com/google/go-github/v93/github"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// nolint:unused
// log is for logging in this package.
var repositorylog = logf.Log.WithName("repository-resource")

// SetupRepositoryWebhookWithManager registers the webhook for Repository in the manager.
func SetupRepositoryWebhookWithManager(mgr ctrl.Manager, clientManager GitHubClientManager) error {
	return ctrl.NewWebhookManagedBy(mgr, &githubv1alpha1.Repository{}).
		WithValidator(&RepositoryValidator{
			K8sClient:           mgr.GetClient(),
			GitHubClientManager: clientManager,
		}).
		Complete()
}

// GitHubClientManager is the interface the repository webhook uses to obtain a GitHub client.
type GitHubClientManager interface {
	GetClient(ctx context.Context, cacheKey string, app ghclient.AppConfig) (ghclient.GitHubClient, error)
}

// TODO(user): change verbs to "verbs=create;update;delete" if you want to enable deletion validation.
// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-github-interhyp-de-v1alpha1-repository,mutating=false,failurePolicy=fail,sideEffects=None,groups=github.interhyp.de,resources=repositories,verbs=create;update,versions=v1alpha1,name=vrepository-v1alpha1.kb.io,admissionReviewVersions=v1

// RepositoryValidator struct is responsible for validating the Repository resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type RepositoryValidator struct {
	// TODO fugly: find a way to validate without doing either k8s or github api calls
	K8sClient           client.Client
	GitHubClientManager GitHubClientManager
}

var _ admission.Validator[*githubv1alpha1.Repository] = &RepositoryValidator{}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type Repository.
func (v *RepositoryValidator) ValidateCreate(ctx context.Context, repository *githubv1alpha1.Repository) (admission.Warnings, error) {
	if repository == nil {
		return nil, fmt.Errorf("expected a Repository object but got nil")
	}
	repositorylog.Info("Validation for Repository upon creation", "name", repository.GetName())

	return nil, v.validateRepository(ctx, repository)
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type Repository.
func (v *RepositoryValidator) ValidateUpdate(ctx context.Context, _ *githubv1alpha1.Repository, repository *githubv1alpha1.Repository) (admission.Warnings, error) {
	if repository == nil {
		return nil, fmt.Errorf("expected a Repository object for the new object but got nil")
	}
	repositorylog.Info("Validation for Repository upon update", "name", repository.GetName())

	return nil, v.validateRepository(ctx, repository)

}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type Repository.
func (v *RepositoryValidator) ValidateDelete(_ context.Context, repository *githubv1alpha1.Repository) (admission.Warnings, error) {
	if repository == nil {
		return nil, fmt.Errorf("expected a Repository object but got nil")
	}
	repositorylog.Info("Validation for Repository upon deletion", "name", repository.GetName())

	// nothing to do here as deletion validation is not activated
	return nil, nil
}
func (v *RepositoryValidator) validateRepository(ctx context.Context, repo *githubv1alpha1.Repository) error {
	// Static checks that need no client lookups are done first.
	if staticErrs := validateInlinePresets(repo); len(staticErrs) > 0 {
		return errors.NewInvalid(repo.GroupVersionKind().GroupKind(), repo.Name, staticErrs)
	}

	allErrs := make([]*field.Error, 0, 1)

	// TODO find better or cached solution to avoid fetching organization and custom property definitions for every repository validation
	var org githubv1alpha1.Organization
	if err := v.K8sClient.Get(ctx, client.ObjectKey{Name: repo.Spec.OrganizationRef.Name, Namespace: repo.Namespace}, &org); err != nil {
		return fmt.Errorf("failed to fetch organization during validation of repository %s: %w", repo.Name, err)
	}

	installationID, err := org.GetGitHubAppInstallationID()
	if err != nil {
		return fmt.Errorf("failed to resolve GitHub App installation ID for organization %s during validation of repository %s: %w", org.GetLogin(), repo.Name, err)
	}

	githubClient, err := v.GitHubClientManager.GetClient(ctx, org.GetLogin(), ghclient.AppConfig{
		InstallationID:        installationID,
		CredentialsSecretName: org.GetGitHubAppCredentialsSecretName(),
	})
	if err != nil {
		return fmt.Errorf("failed to create GitHub client for organization %s during validation of repository %s: %w", org.GetLogin(), repo.Name, err)
	}
	customPropertyDefinitions, err := githubClient.GetAllCustomPropertiesForOrganization(ctx, org.GetLogin())
	if err != nil {
		return fmt.Errorf("failed to fetch custom properties for GitHub organization %s during validation of repository %s: %w", org.GetLogin(), repo.Name, err)
	}
	// TODO end of external requests

	allErrs = append(allErrs, validateCustomPropertyValuesHaveCorrectTypes(customPropertyDefinitions, repo.Spec.CustomProperties, field.NewPath("spec").Child("customProperties"))...)
	roleErrs, err := validateRepositoryRoles(ctx, repo, githubClient, org.GetLogin())
	if err != nil {
		return err
	}
	allErrs = append(allErrs, roleErrs...)
	if len(allErrs) == 0 {
		return nil
	}
	return errors.NewInvalid(
		repo.GroupVersionKind().GroupKind(),
		repo.Name, allErrs)
}

const defaultRepositoryRole = "read"

var builtInRepositoryRoles = []string{"admin", "maintain", "moderate", "read", "triage", "write"}

type repositoryRoleReference struct {
	path *field.Path
	role string
}

// validateRepositoryRoles checks that every configured team and collaborator role is either a
// built-in GitHub repository role or an existing custom repository role in the organization.
func validateRepositoryRoles(ctx context.Context, repo *githubv1alpha1.Repository, githubClient ghclient.GitHubClient, organization string) (field.ErrorList, error) {
	specPath := field.NewPath("spec")
	var customRoleReferences []repositoryRoleReference
	for i, team := range repo.Spec.Teams {
		role := normalizeRepositoryRole(team.Role)
		if isBuiltInRepositoryRole(role) {
			continue
		}
		customRoleReferences = append(customRoleReferences, repositoryRoleReference{
			path: specPath.Child("teams").Index(i).Child("role"),
			role: role,
		})
	}
	for i, collaborator := range repo.Spec.Collaborators {
		role := normalizeRepositoryRole(collaborator.Role)
		if isBuiltInRepositoryRole(role) {
			continue
		}
		customRoleReferences = append(customRoleReferences, repositoryRoleReference{
			path: specPath.Child("collaborators").Index(i).Child("role"),
			role: role,
		})
	}
	if len(customRoleReferences) == 0 {
		return nil, nil
	}

	customRoles, err := githubClient.GetAllCustomRepositoryRoles(ctx, organization)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch custom repository roles for GitHub organization %s during validation of repository %s: %w", organization, repo.Name, err)
	}
	customRoleNamesByKey := make(map[string]string)
	for _, role := range customRoles {
		if role == nil || role.Name == nil {
			continue
		}
		name := strings.TrimSpace(*role.Name)
		if name == "" {
			continue
		}
		customRoleNamesByKey[strings.ToLower(name)] = name
	}

	supportedValuesByKey := make(map[string]string)
	for _, role := range builtInRepositoryRoles {
		supportedValuesByKey[role] = role
	}
	maps.Copy(supportedValuesByKey, customRoleNamesByKey)
	supportedValues := make([]string, 0, len(supportedValuesByKey))
	for _, name := range supportedValuesByKey {
		supportedValues = append(supportedValues, name)
	}
	slices.Sort(supportedValues)

	var errs field.ErrorList
	for _, reference := range customRoleReferences {
		if _, exists := customRoleNamesByKey[strings.ToLower(reference.role)]; exists {
			continue
		}
		errs = append(errs, field.NotSupported(reference.path, reference.role, supportedValues))
	}
	return errs, nil
}

func normalizeRepositoryRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return defaultRepositoryRole
	}
	return role
}

func isBuiltInRepositoryRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	return slices.Contains(builtInRepositoryRoles, role)
}

// validateInlinePresets validates team and collaborator references, inline webhooks and webhook ignores.
// It needs no client lookups. Collisions with referenced presets are only detected by the reconciler.
func validateInlinePresets(repo *githubv1alpha1.Repository) field.ErrorList {
	var errs field.ErrorList
	specPath := field.NewPath("spec")

	seenTeamRefs := make(map[string]struct{}, len(repo.Spec.Teams))
	for i, team := range repo.Spec.Teams {
		if _, exists := seenTeamRefs[team.TeamRef.Name]; exists {
			errs = append(errs, field.Duplicate(specPath.Child("teams").Index(i).Child("teamRef", "name"), team.TeamRef.Name))
			continue
		}
		seenTeamRefs[team.TeamRef.Name] = struct{}{}
	}

	// GitHub logins are case-insensitive, so "Alice" and "alice" would otherwise be reconciled
	// as two entries for the same collaborator, each overwriting the other's role on every run.
	seenCollaborators := make(map[string]struct{}, len(repo.Spec.Collaborators))
	for i, collaborator := range repo.Spec.Collaborators {
		key := strings.ToLower(collaborator.Username)
		if _, exists := seenCollaborators[key]; exists {
			errs = append(errs, field.Duplicate(specPath.Child("collaborators").Index(i).Child("username"), collaborator.Username))
			continue
		}
		seenCollaborators[key] = struct{}{}
	}

	for i, ignore := range repo.Spec.WebhookIgnores {
		fldPath := specPath.Child("webhookIgnores").Index(i).Child("ignoreURLRegex")
		if ignore.IgnoreURLRegex == nil || *ignore.IgnoreURLRegex == "" {
			errs = append(errs, field.Required(fldPath, "ignoreURLRegex must be set for inline webhook ignores"))
			continue
		}
		if _, err := regexp.Compile(*ignore.IgnoreURLRegex); err != nil {
			errs = append(errs, field.Invalid(fldPath, *ignore.IgnoreURLRegex, fmt.Sprintf("invalid regular expression: %v", err)))
		}
	}

	for i, webhook := range repo.Spec.Webhooks {
		webhookPath := specPath.Child("webhooks").Index(i)
		if webhook.Secret != nil && webhook.Secret.Namespace != nil && *webhook.Secret.Namespace != "" &&
			*webhook.Secret.Namespace != repo.Namespace {
			errs = append(errs, field.Forbidden(webhookPath.Child("secret", "namespace"),
				fmt.Sprintf("inline webhooks may only reference secrets in the repository namespace %q", repo.Namespace)))
		}
		if strings.Contains(webhook.PayloadURL, "{{") {
			if _, err := template.New("payloadURL").Parse(webhook.PayloadURL); err != nil {
				errs = append(errs, field.Invalid(webhookPath.Child("payloadUrl"), webhook.PayloadURL, fmt.Sprintf("invalid template: %v", err)))
			}
		}
	}
	return errs
}

func validateCustomPropertyValuesHaveCorrectTypes(customPropertyDefinitions []*github.CustomProperty, rawValues []githubv1alpha1.CustomPropertyValue, fldPath *field.Path) field.ErrorList {
	errs := make([]*field.Error, 0, len(rawValues))
	rawValuesMap := make(map[string]githubv1alpha1.CustomPropertyValue)
	for _, rawValue := range rawValues {
		rawValuesMap[rawValue.PropertyName] = rawValue
	}
	for _, propDefinition := range customPropertyDefinitions {
		if propDefinition == nil {
			errs = append(errs, field.InternalError(fldPath, baseerrors.New("received nil custom property definition from GitHub")))
			continue // skip nil definitions
		}
		propertyName := propDefinition.GetPropertyName()
		if rawValue, ok := rawValuesMap[propertyName]; ok {
			vErrs := validateValueAgainstCustomPropertyDefinition(rawValue, *propDefinition, fldPath.Child(propertyName))
			if vErrs != nil {
				errs = append(errs, vErrs...)
			}
		}
	}
	return errs
}

// validateValueAgainstCustomPropertyDefinition checks whether the given value is valid against the given definition of an organization level custom property.
// The validationType parameter indicates whether an actual value set for a repository or the default value of an
// OrgCustomProperty is validated.
// The *field.Path parameter child is the field path to the value being validated, which is used to create meaningful field errors.
// This method assumes that the allowed_values field of the OrgCustomProperty is valid (i.e. not empty for selection based value_types).
func validateValueAgainstCustomPropertyDefinition(value githubv1alpha1.CustomPropertyValue, propDefinition github.CustomProperty, validatedField *field.Path) field.ErrorList {
	return validateValueAgainstValueTypeAndAllowedValues(actualValueValidation, &value, propDefinition.ValueType, propDefinition.AllowedValues, validatedField)
}
