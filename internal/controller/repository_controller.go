package controller

import (
	"context"
	"errors"
	"time"

	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
	"github.com/Interhyp/git-hubby/internal/reconciler/reporec"
	"github.com/google/go-github/v93/github"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
)

// RepositoryCtl reconciles a Repository object
type RepositoryCtl struct {
	Scheme            *runtime.Scheme
	ReconcilerFactory *reconcilerfactory.Factory
	// Requeue decides when resources are reconciled again.
	Requeue *RequeuePolicy
	// RulesetPresetIndex maps RulesetPreset changes to the affected resources; see SetupRulesetPresetIndex.
	RulesetPresetIndex *RulesetPresetIndex
}

// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=repositories,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=repositories/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=repositories/finalizers,verbs=update
// +kubebuilder:rbac:groups="",namespace=github-configuration,resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=webhookpresets,verbs=get;list;watch
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=webhookignorepresets,verbs=get;list;watch
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=rulesetpresets,verbs=get;list;watch
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=autolinkspresets,verbs=get;list;watch
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=teams,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Repository object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/reconcile
func (r *RepositoryCtl) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	rec, err := r.ReconcilerFactory.CreateForRepo(ctx, req.NamespacedName)
	if err != nil {
		return r.Requeue.OnFactoryError(ctx, err)
	}
	if rec == nil {
		return ctrl.Result{}, nil // no requeue, k8s resource not found
	}

	if err = rec.Reconcile(ctx); err != nil {
		if isArchivedRepoError(err) {
			// Safety net for races: the repository was archived on GitHub while later reconciliation groups ran.
			// The next run detects the archived repository and stops the reconciliation regularly.
			log.Info("Repository was archived during reconciliation, requeuing")
			return r.Requeue.RequeueAfter(RequeueReasonArchivedRepository, archivedRepoRequeueDelay), nil
		}
		if _, ok := errors.AsType[*reporec.NewRepositoryUpdateError](err); ok {
			// Expected right after creation while GitHub initializes the repository (already logged by the
			// reconciler). Requeue without returning the error to avoid error logs of controller-runtime.
			log.Info("New repository is not ready yet, requeuing", "requeueAfter", newRepoRequeueDelay)
			return r.Requeue.RequeueAfter(RequeueReasonNewRepository, newRepoRequeueDelay), nil
		}
		return r.Requeue.OnReconcileError(ctx, err)
	}
	if resourceWasDeleted(rec.Reconciler) {
		return ctrl.Result{}, nil
	}

	return r.Requeue.OnSuccess(), nil
}

// archivedRepoRequeueDelay is the delay before a repository that was archived on GitHub during a reconciliation is
// reconciled again.
const archivedRepoRequeueDelay = 10 * time.Second

// newRepoRequeueDelay is the delay before a repository is reconciled again after its update failed shortly after its
// creation (see reporec.NewRepositoryUpdateError).
const newRepoRequeueDelay = 10 * time.Second

// isArchivedRepoError reports whether GitHub rejected a request because the repository is archived (read-only).
func isArchivedRepoError(err error) bool {
	if ghErr, ok := errors.AsType[*github.ErrorResponse](err); ok {
		return ghErr.Response != nil &&
			ghErr.Response.StatusCode == 403 &&
			ghErr.Message == "Repository was archived so is read-only."
	}
	return false
}

// SetupWithManager sets up the controller with the Manager.
func (r *RepositoryCtl) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.Repository{}, "spec.organizationRef.name", func(rawObj client.Object) []string {
		repo := rawObj.(*githubv1alpha1.Repository)
		return []string{repo.Spec.OrganizationRef.Name}
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.Repository{}, "spec.teams.teamRef.name", func(rawObj client.Object) []string {
		repo := rawObj.(*githubv1alpha1.Repository)
		teamNames := make([]string, 0, len(repo.Spec.Teams))
		for _, team := range repo.Spec.Teams {
			teamNames = append(teamNames, team.TeamRef.Name)
		}
		return teamNames
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.Repository{}, "spec.attachedCodeSecurityConfiguration.name", func(rawObj client.Object) []string {
		repo := rawObj.(*githubv1alpha1.Repository)
		result := make([]string, 0)
		if repo.Spec.AttachedCodeSecurityConfiguration != nil {
			result = append(result, repo.Spec.AttachedCodeSecurityConfiguration.Name)
		}
		return result
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.Repository{}, "spec.webhookPresets.name", func(rawObj client.Object) []string {
		repo := rawObj.(*githubv1alpha1.Repository)
		webhooks := make([]string, 0, len(repo.Spec.WebhookPresetList))
		for _, webhook := range repo.Spec.WebhookPresetList {
			webhooks = append(webhooks, webhook.Name)
		}
		return webhooks
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.Repository{}, "spec.webhookIgnorePresets.name", func(rawObj client.Object) []string {
		repo := rawObj.(*githubv1alpha1.Repository)
		webhhokIgnores := make([]string, 0, len(repo.Spec.WebhookIgnorePresetsList))
		for _, preset := range repo.Spec.WebhookIgnorePresetsList {
			webhhokIgnores = append(webhhokIgnores, preset.Name)
		}
		return webhhokIgnores
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.Repository{}, "spec.autolinksPresets.name", func(rawObj client.Object) []string {
		repo := rawObj.(*githubv1alpha1.Repository)
		autolinksPresets := make([]string, 0, len(repo.Spec.AutolinksPresetList))
		for _, preset := range repo.Spec.AutolinksPresetList {
			autolinksPresets = append(autolinksPresets, preset.Name)
		}
		return autolinksPresets
	}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&githubv1alpha1.Repository{}).
		Watches( // changes of webhook presets should trigger reconciliation of repos using it
			&githubv1alpha1.WebhookPreset{},
			handler.EnqueueRequestsFromMapFunc(r.findRepositoriesForWebhookPreset),
		).
		Watches( // changes of webhook ignore presets should trigger reconciliation of repos using it
			&githubv1alpha1.WebhookIgnorePreset{},
			handler.EnqueueRequestsFromMapFunc(r.findRepositoriesForWebhookIgnorePreset),
		).
		Watches( // changes of ruleset presets should trigger reconciliation of repos using it
			&githubv1alpha1.RulesetPreset{},
			handler.EnqueueRequestsFromMapFunc(r.RulesetPresetIndex.RepositoryRequests),
		).
		Watches( // changes of autolinks presets should trigger reconciliation of repos using it
			&githubv1alpha1.AutolinksPreset{},
			handler.EnqueueRequestsFromMapFunc(r.findRepositoriesForAutolinksPreset),
		).
		Watches( // changes to a team's slug should retry repositories that reference the team
			&githubv1alpha1.Team{},
			handler.EnqueueRequestsFromMapFunc(r.findRepositoriesForTeam),
			builder.WithPredicates(teamSlugChangedPredicate()),
		).
		// A slug change is neither a generation nor an annotation change, so it must pass the filter explicitly.
		WithEventFilter(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.AnnotationChangedPredicate{},
			teamSlugChangedPredicate(),
		)).
		WithOptions(controller.Options{
			UsePriorityQueue:        new(true),
			MaxConcurrentReconciles: 20,
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](
				1*time.Second,    // base delay
				1000*time.Second, // max delay, ~17min
			),
		}).
		Named("repository").
		Complete(r)
}

// teamSlugChangedPredicate lets a Team update that sets or changes status.slug trigger reconciliation of the
// Repositories that reference it, since their team access cannot be applied before the slug is known. Creation
// is ignored because the slug is set by a later status update, and deletion is ignored because the team's
// grants disappear with it.
func teamSlugChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		DeleteFunc: func(event.DeleteEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldTeam, oldOK := e.ObjectOld.(*githubv1alpha1.Team)
			newTeam, newOK := e.ObjectNew.(*githubv1alpha1.Team)
			if !oldOK || !newOK {
				return false
			}
			// Ignore slug removal, but retry repositories when the slug is first set or when it changes.
			if newTeam.Status.Slug == nil {
				return false
			}
			return oldTeam.Status.Slug == nil || *oldTeam.Status.Slug != *newTeam.Status.Slug
		},
	}
}

// findRepositoriesForTeam returns reconcile requests for Repositories that reference the Team.
func (r *RepositoryCtl) findRepositoriesForTeam(ctx context.Context, obj client.Object) []reconcile.Request {
	team := obj.(*githubv1alpha1.Team)

	var repoList githubv1alpha1.RepositoryList
	if err := r.ReconcilerFactory.K8sClient.List(
		ctx,
		&repoList,
		client.InNamespace(team.Namespace),
		client.MatchingFields{"spec.teams.teamRef.name": team.Name},
	); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list repositories for team", "team", team.Name)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(repoList.Items))
	for _, repo := range repoList.Items {
		requests = append(requests, reconcile.Request{
			Name:      repo.Name,
			Namespace: repo.Namespace,
		})
	}
	return requests
}

func (r *RepositoryCtl) findRepositoriesForWebhookPreset(ctx context.Context, obj client.Object) []reconcile.Request {
	webhookPreset := obj.(*githubv1alpha1.WebhookPreset)

	var repoList githubv1alpha1.RepositoryList
	if err := r.ReconcilerFactory.K8sClient.List(ctx, &repoList, client.MatchingFields{"spec.webhookPresets.name": webhookPreset.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list repositories for webhook preset", "webhookPreset", webhookPreset.Name)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(repoList.Items))
	for _, repo := range repoList.Items {
		requests = append(requests, reconcile.Request{
			Name:      repo.Name,
			Namespace: repo.Namespace,
		})
	}

	return requests
}

func (r *RepositoryCtl) findRepositoriesForWebhookIgnorePreset(ctx context.Context, obj client.Object) []reconcile.Request {
	webhookIgnorePreset := obj.(*githubv1alpha1.WebhookIgnorePreset)

	var repoList githubv1alpha1.RepositoryList
	if err := r.ReconcilerFactory.K8sClient.List(ctx, &repoList, client.MatchingFields{"spec.webhookIgnorePresets.name": webhookIgnorePreset.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list repositories for webhook ignore preset", "webhookIgnorePreset", webhookIgnorePreset.Name)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(repoList.Items))
	for _, repo := range repoList.Items {
		requests = append(requests, reconcile.Request{
			Name:      repo.Name,
			Namespace: repo.Namespace,
		})
	}

	return requests
}

func (r *RepositoryCtl) findRepositoriesForAutolinksPreset(ctx context.Context, obj client.Object) []reconcile.Request {
	autolinksPreset := obj.(*githubv1alpha1.AutolinksPreset)

	var repoList githubv1alpha1.RepositoryList
	if err := r.ReconcilerFactory.K8sClient.List(ctx, &repoList, client.MatchingFields{"spec.autolinksPresets.name": autolinksPreset.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list repositories for autolinks preset", "autolinksPreset", autolinksPreset.Name)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(repoList.Items))
	for _, repo := range repoList.Items {
		requests = append(requests, reconcile.Request{
			Name:      repo.Name,
			Namespace: repo.Namespace,
		})
	}

	return requests
}
