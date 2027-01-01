package controller

import (
	"context"
	"errors"
	"time"

	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
	"github.com/Interhyp/git-hubby/internal/reconciler/reporec"
	"github.com/google/go-github/v93/github"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/controller"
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
// +kubebuilder:rbac:groups=github.interhyp.de,namespace=github-configuration,resources=repositorypresets,verbs=get;list;watch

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
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.Repository{}, "spec.repositoryPresetRef.name", func(rawObj client.Object) []string {
		repo := rawObj.(*githubv1alpha1.Repository)
		if repo.Spec.RepositoryPresetRef == nil {
			return nil
		}
		return []string{repo.Spec.RepositoryPresetRef.Name}
	}); err != nil {
		return err
	}
	for _, memberIndex := range []struct {
		field   string
		members func(*githubv1alpha1.RepositoryPreset) []corev1.LocalObjectReference
	}{
		{"spec.rulesetPresets.name", func(p *githubv1alpha1.RepositoryPreset) []corev1.LocalObjectReference {
			return p.Spec.RulesetPresetList
		}},
		{"spec.webhookPresets.name", func(p *githubv1alpha1.RepositoryPreset) []corev1.LocalObjectReference {
			return p.Spec.WebhookPresetList
		}},
		{"spec.webhookIgnorePresets.name", func(p *githubv1alpha1.RepositoryPreset) []corev1.LocalObjectReference {
			return p.Spec.WebhookIgnorePresetsList
		}},
		{"spec.autolinksPresets.name", func(p *githubv1alpha1.RepositoryPreset) []corev1.LocalObjectReference {
			return p.Spec.AutolinksPresetList
		}},
	} {
		members := memberIndex.members
		if err := mgr.GetFieldIndexer().IndexField(context.Background(), &githubv1alpha1.RepositoryPreset{}, memberIndex.field, func(rawObj client.Object) []string {
			names := make([]string, 0, len(members(rawObj.(*githubv1alpha1.RepositoryPreset))))
			for _, ref := range members(rawObj.(*githubv1alpha1.RepositoryPreset)) {
				names = append(names, ref.Name)
			}
			return names
		}); err != nil {
			return err
		}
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
			handler.EnqueueRequestsFromMapFunc(r.repositoryRequestsForRulesetPreset),
		).
		Watches( // changes of autolinks presets should trigger reconciliation of repos using it
			&githubv1alpha1.AutolinksPreset{},
			handler.EnqueueRequestsFromMapFunc(r.findRepositoriesForAutolinksPreset),
		).
		Watches( // changes of repository presets should trigger reconciliation of repos using it
			&githubv1alpha1.RepositoryPreset{},
			handler.EnqueueRequestsFromMapFunc(r.findRepositoriesForRepositoryPreset),
		).
		WithEventFilter(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})).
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

	return append(requests, r.findRepositoriesViaBundles(ctx, "spec.webhookPresets.name", webhookPreset.Name, webhookPreset.Namespace)...)
}

// repositoryRequestsForRulesetPreset returns the reconcile requests of the RulesetPresetIndex (repos referencing the
// preset directly, via an inline ruleset extending it or via a transitively extending preset) plus the repos that
// use the preset through a RepositoryPreset.
func (r *RepositoryCtl) repositoryRequestsForRulesetPreset(ctx context.Context, obj client.Object) []reconcile.Request {
	rulesetPreset := obj.(*githubv1alpha1.RulesetPreset)
	requests := r.RulesetPresetIndex.RepositoryRequests(ctx, obj)
	return append(requests, r.findRepositoriesViaBundles(ctx, "spec.rulesetPresets.name", rulesetPreset.Name, rulesetPreset.Namespace)...)
}

// findRepositoriesForRepositoryPreset returns reconcile requests for all Repositories referencing the given
// RepositoryPreset via spec.repositoryPresetRef.
func (r *RepositoryCtl) findRepositoriesForRepositoryPreset(ctx context.Context, obj client.Object) []reconcile.Request {
	repositoryPreset := obj.(*githubv1alpha1.RepositoryPreset)

	var repoList githubv1alpha1.RepositoryList
	if err := r.ReconcilerFactory.K8sClient.List(ctx, &repoList, client.MatchingFields{"spec.repositoryPresetRef.name": repositoryPreset.Name}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list repositories for RepositoryPreset", "repositoryPreset", repositoryPreset.Name)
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

// findRepositoriesViaBundles returns reconcile requests for all Repositories that reference, via
// spec.repositoryPresetRef, a RepositoryPreset in the given namespace whose referenced member presets include the
// preset with the given name (identified by memberField, e.g. "spec.webhookPresets.name").
func (r *RepositoryCtl) findRepositoriesViaBundles(ctx context.Context, memberField, presetName, namespace string) []reconcile.Request {
	var bundleList githubv1alpha1.RepositoryPresetList
	if err := r.ReconcilerFactory.K8sClient.List(ctx, &bundleList, client.InNamespace(namespace), client.MatchingFields{memberField: presetName}); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list RepositoryPresets referencing preset", "preset", presetName)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(bundleList.Items))
	for _, bundle := range bundleList.Items {
		var repoList githubv1alpha1.RepositoryList
		if err := r.ReconcilerFactory.K8sClient.List(ctx, &repoList, client.MatchingFields{"spec.repositoryPresetRef.name": bundle.Name}); err != nil {
			logf.FromContext(ctx).Error(err, "failed to list repositories for RepositoryPreset", "repositoryPreset", bundle.Name)
			continue
		}
		for _, repo := range repoList.Items {
			requests = append(requests, reconcile.Request{
				Name:      repo.Name,
				Namespace: repo.Namespace,
			})
		}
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

	return append(requests, r.findRepositoriesViaBundles(ctx, "spec.webhookIgnorePresets.name", webhookIgnorePreset.Name, webhookIgnorePreset.Namespace)...)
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

	return append(requests, r.findRepositoriesViaBundles(ctx, "spec.autolinksPresets.name", autolinksPreset.Name, autolinksPreset.Namespace)...)
}
