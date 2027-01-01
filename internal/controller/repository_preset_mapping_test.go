package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
)

// Tests for the watch mapping from preset changes to the affected Repositories when Repositories reference presets
// through a RepositoryPreset (see findRepositoriesForRepositoryPreset and findRepositoriesViaBundles).
var _ = Describe("RepositoryPreset watch mapping", func() {
	const namespace = "mapping-ns"

	var (
		ctx context.Context
		c   client.Client
		ctl *RepositoryCtl
	)

	refs := func(names ...string) []corev1.LocalObjectReference {
		result := make([]corev1.LocalObjectReference, 0, len(names))
		for _, name := range names {
			result = append(result, corev1.LocalObjectReference{Name: name})
		}
		return result
	}

	bundle := func(name string, rulesets, webhooks, ignores, autolinks []string) *githubv1alpha1.RepositoryPreset {
		return &githubv1alpha1.RepositoryPreset{
			Name: name, Namespace: namespace,
			Spec: githubv1alpha1.RepositoryPresetSpec{
				RulesetPresetList:        refs(rulesets...),
				WebhookPresetList:        refs(webhooks...),
				WebhookIgnorePresetsList: refs(ignores...),
				AutolinksPresetList:      refs(autolinks...),
			},
		}
	}

	repo := func(name string, presetRef *string, rulesets, webhooks, ignores, autolinks []string) *githubv1alpha1.Repository {
		spec := githubv1alpha1.RepositorySpec{
			RulesetPresetList:        refs(rulesets...),
			WebhookPresetList:        refs(webhooks...),
			WebhookIgnorePresetsList: refs(ignores...),
			AutolinksPresetList:      refs(autolinks...),
		}
		if presetRef != nil {
			spec.RepositoryPresetRef = &githubv1alpha1.RepositoryPresetRef{Name: *presetRef}
		}
		return &githubv1alpha1.Repository{
			Name: name, Namespace: namespace,
			Spec: spec,
		}
	}

	presetRef := func(name string) *string { return &name }

	objectMeta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: namespace}
	}

	// Index functions mirroring the ones registered by the Repository controller.
	indexRepositoryPresetRef := func(obj client.Object) []string {
		repo := obj.(*githubv1alpha1.Repository)
		if repo.Spec.RepositoryPresetRef == nil {
			return nil
		}
		return []string{repo.Spec.RepositoryPresetRef.Name}
	}
	indexRepoWebhookPresets := func(obj client.Object) []string {
		return refNames(obj.(*githubv1alpha1.Repository).Spec.WebhookPresetList)
	}
	indexRepoWebhookIgnorePresets := func(obj client.Object) []string {
		return refNames(obj.(*githubv1alpha1.Repository).Spec.WebhookIgnorePresetsList)
	}
	indexRepoAutolinksPresets := func(obj client.Object) []string {
		return refNames(obj.(*githubv1alpha1.Repository).Spec.AutolinksPresetList)
	}
	indexBundleRulesetPresets := func(obj client.Object) []string {
		return refNames(obj.(*githubv1alpha1.RepositoryPreset).Spec.RulesetPresetList)
	}
	indexBundleWebhookPresets := func(obj client.Object) []string {
		return refNames(obj.(*githubv1alpha1.RepositoryPreset).Spec.WebhookPresetList)
	}
	indexBundleWebhookIgnorePresets := func(obj client.Object) []string {
		return refNames(obj.(*githubv1alpha1.RepositoryPreset).Spec.WebhookIgnorePresetsList)
	}
	indexBundleAutolinksPresets := func(obj client.Object) []string {
		return refNames(obj.(*githubv1alpha1.RepositoryPreset).Spec.AutolinksPresetList)
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	JustBeforeEach(func() {
		c = fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithIndex(&githubv1alpha1.Repository{}, "spec.repositoryPresetRef.name", indexRepositoryPresetRef).
			WithIndex(&githubv1alpha1.Repository{}, "spec.webhookPresets.name", indexRepoWebhookPresets).
			WithIndex(&githubv1alpha1.Repository{}, "spec.webhookIgnorePresets.name", indexRepoWebhookIgnorePresets).
			WithIndex(&githubv1alpha1.Repository{}, "spec.autolinksPresets.name", indexRepoAutolinksPresets).
			WithIndex(&githubv1alpha1.Repository{}, rulesetPresetsNameIndex, indexRepositoryRulesetPresets).
			WithIndex(&githubv1alpha1.Organization{}, rulesetPresetsNameIndex, indexOrganizationRulesetPresets).
			WithIndex(&githubv1alpha1.RulesetPreset{}, rulesetPresetExtendsIndex, indexRulesetPresetExtends).
			WithIndex(&githubv1alpha1.RepositoryPreset{}, "spec.rulesetPresets.name", indexBundleRulesetPresets).
			WithIndex(&githubv1alpha1.RepositoryPreset{}, "spec.webhookPresets.name", indexBundleWebhookPresets).
			WithIndex(&githubv1alpha1.RepositoryPreset{}, "spec.webhookIgnorePresets.name", indexBundleWebhookIgnorePresets).
			WithIndex(&githubv1alpha1.RepositoryPreset{}, "spec.autolinksPresets.name", indexBundleAutolinksPresets).
			Build()
		ctl = &RepositoryCtl{
			ReconcilerFactory: &reconcilerfactory.Factory{K8sClient: c},
			RulesetPresetIndex: &RulesetPresetIndex{
				reader: c,
			},
		}
	})

	request := func(name string) reconcile.Request {
		return reconcile.Request{Name: name, Namespace: namespace}
	}

	Describe("findRepositoriesForRepositoryPreset", func() {
		It("enqueues the repositories referencing the RepositoryPreset", func() {
			repoA := repo("repo-a", presetRef("shared-bundle"), nil, nil, nil, nil)
			repoB := repo("repo-b", presetRef("shared-bundle"), nil, nil, nil, nil)
			repoC := repo("repo-c", nil, nil, nil, nil, nil)

			Expect(c.Create(ctx, bundle("shared-bundle", []string{"base-ruleset"}, []string{"base-webhook"}, nil, nil))).To(Succeed())
			Expect(c.Create(ctx, repoA)).To(Succeed())
			Expect(c.Create(ctx, repoB)).To(Succeed())
			Expect(c.Create(ctx, repoC)).To(Succeed())

			requests := ctl.findRepositoriesForRepositoryPreset(ctx,
				&githubv1alpha1.RepositoryPreset{ObjectMeta: objectMeta("shared-bundle")})
			Expect(requests).To(ConsistOf(request("repo-a"), request("repo-b")))
		})

		It("returns nothing when no repository references the RepositoryPreset", func() {
			repoC := repo("repo-c", nil, nil, nil, nil, nil)
			Expect(c.Create(ctx, repoC)).To(Succeed())

			requests := ctl.findRepositoriesForRepositoryPreset(ctx,
				&githubv1alpha1.RepositoryPreset{ObjectMeta: objectMeta("unused-bundle")})
			Expect(requests).To(BeEmpty())
		})
	})

	Describe("findRepositoriesForWebhookPreset", func() {
		It("enqueues repositories referencing the webhook preset directly and via a RepositoryPreset", func() {
			repoDirect := repo("repo-direct", nil, nil, []string{"shared-webhook"}, nil, nil)
			repoBundled := repo("repo-bundled", presetRef("shared-bundle"), nil, nil, nil, nil)
			repoUnrelated := repo("repo-unrelated", presetRef("other-bundle"), nil, nil, nil, nil)

			Expect(c.Create(ctx, bundle("shared-bundle", nil, []string{"shared-webhook"}, nil, nil))).To(Succeed())
			Expect(c.Create(ctx, bundle("other-bundle", nil, []string{"other-webhook"}, nil, nil))).To(Succeed())
			Expect(c.Create(ctx, repoDirect)).To(Succeed())
			Expect(c.Create(ctx, repoBundled)).To(Succeed())
			Expect(c.Create(ctx, repoUnrelated)).To(Succeed())

			requests := ctl.findRepositoriesForWebhookPreset(ctx,
				&githubv1alpha1.WebhookPreset{ObjectMeta: objectMeta("shared-webhook")})
			Expect(requests).To(ConsistOf(request("repo-direct"), request("repo-bundled")))
		})
	})

	Describe("findRepositoriesForWebhookIgnorePreset", func() {
		It("enqueues repositories referencing the webhook ignore preset via a RepositoryPreset", func() {
			repoBundled := repo("repo-bundled", presetRef("shared-bundle"), nil, nil, nil, nil)
			Expect(c.Create(ctx, bundle("shared-bundle", nil, nil, []string{"shared-ignore"}, nil))).To(Succeed())
			Expect(c.Create(ctx, repoBundled)).To(Succeed())

			requests := ctl.findRepositoriesForWebhookIgnorePreset(ctx,
				&githubv1alpha1.WebhookIgnorePreset{ObjectMeta: objectMeta("shared-ignore")})
			Expect(requests).To(ConsistOf(request("repo-bundled")))
		})
	})

	Describe("findRepositoriesForAutolinksPreset", func() {
		It("enqueues repositories referencing the autolinks preset via a RepositoryPreset", func() {
			repoBundled := repo("repo-bundled", presetRef("shared-bundle"), nil, nil, nil, nil)
			Expect(c.Create(ctx, bundle("shared-bundle", nil, nil, nil, []string{"shared-autolinks"}))).To(Succeed())
			Expect(c.Create(ctx, repoBundled)).To(Succeed())

			requests := ctl.findRepositoriesForAutolinksPreset(ctx,
				&githubv1alpha1.AutolinksPreset{ObjectMeta: objectMeta("shared-autolinks")})
			Expect(requests).To(ConsistOf(request("repo-bundled")))
		})
	})

	Describe("repositoryRequestsForRulesetPreset", func() {
		It("enqueues repositories referencing the ruleset preset directly and via a RepositoryPreset", func() {
			repoDirect := repo("repo-direct", nil, []string{"shared-ruleset"}, nil, nil, nil)
			repoBundled := repo("repo-bundled", presetRef("shared-bundle"), nil, nil, nil, nil)

			Expect(c.Create(ctx, &githubv1alpha1.RulesetPreset{
				ObjectMeta: objectMeta("shared-ruleset"),
				Spec:       githubv1alpha1.RulesetSpec{Name: "shared-ruleset"},
			})).To(Succeed())
			Expect(c.Create(ctx, bundle("shared-bundle", []string{"shared-ruleset"}, nil, nil, nil))).To(Succeed())
			Expect(c.Create(ctx, repoDirect)).To(Succeed())
			Expect(c.Create(ctx, repoBundled)).To(Succeed())

			requests := ctl.repositoryRequestsForRulesetPreset(ctx,
				&githubv1alpha1.RulesetPreset{ObjectMeta: objectMeta("shared-ruleset")})
			Expect(requests).To(ConsistOf(request("repo-direct"), request("repo-bundled")))
		})
	})
})

func refNames(list []corev1.LocalObjectReference) []string {
	if len(list) == 0 {
		return nil
	}
	names := make([]string, 0, len(list))
	for _, ref := range list {
		names = append(names, ref.Name)
	}
	return names
}
