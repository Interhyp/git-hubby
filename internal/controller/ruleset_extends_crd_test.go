package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/reconciler/common/rulesets"
)

// These tests run against the envtest API server (see suite_test.go), so CRD defaulting is applied to the stored
// RulesetPresets. Fields the API server defaults on a child must not override the values inherited from the parent.
var _ = Describe("RulesetPreset extends with CRD defaulting", func() {
	const namespace = "default"

	newPreset := func(name string, spec githubv1alpha1.RulesetSpec) *githubv1alpha1.RulesetPreset {
		return &githubv1alpha1.RulesetPreset{
			Name: name, Namespace: namespace,
			Spec: spec,
		}
	}

	It("inherits boolean rules the child does not set", func() {
		parent := newPreset("extends-defaults-parent", githubv1alpha1.RulesetSpec{
			Name:        "extends-defaults-parent",
			Target:      "branch",
			Enforcement: githubv1alpha1.RulesetEnforcement("active"),
			Rules: githubv1alpha1.RulesetRules{
				Creation:              new(true),
				Update:                new(true),
				Deletion:              new(true),
				RequiredLinearHistory: new(true),
				RequiredSignatures:    new(true),
				NonFastForward:        new(true),
				PullRequest: &githubv1alpha1.PullRequestRule{
					AllowedMergeMethods:            []string{"merge"},
					DismissStaleReviewsOnPush:      new(true),
					RequireCodeOwnerReviews:        new(true),
					RequireLastPushApproval:        new(true),
					RequiredReviewThreadResolution: new(true),
				},
				RequiredStatusChecks: &githubv1alpha1.RequiredStatusChecks{
					StrictPolicy:         new(true),
					DoNotEnforceOnCreate: new(true),
					Checks:               []githubv1alpha1.StatusCheck{{Context: "parent"}},
				},
				CopilotReview: &githubv1alpha1.CopilotCodeReviewRule{
					ReviewOnPush:            new(false),
					ReviewDraftPullRequests: new(false),
				},
			},
		})
		child := newPreset("extends-defaults-child", githubv1alpha1.RulesetSpec{
			Name:    "extends-defaults-child",
			Extends: parent.Name,
			Rules: githubv1alpha1.RulesetRules{
				PullRequest: &githubv1alpha1.PullRequestRule{
					AllowedMergeMethods:          []string{"merge"},
					RequiredApprovingReviewCount: 1,
				},
				RequiredStatusChecks: &githubv1alpha1.RequiredStatusChecks{
					Checks: []githubv1alpha1.StatusCheck{{Context: "child"}},
				},
				CopilotReview: &githubv1alpha1.CopilotCodeReviewRule{},
			},
		})
		for _, p := range []*githubv1alpha1.RulesetPreset{parent, child} {
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, p)).To(Succeed()) })
		}

		stored := &githubv1alpha1.RulesetPreset{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(child), stored)).To(Succeed())
		resolved, err := rulesets.NewChainResolver(k8sClient, namespace).Resolve(ctx, stored.Spec, child.Name)
		Expect(err).NotTo(HaveOccurred())

		r := resolved.Rules
		Expect(r.Creation).To(HaveValue(BeTrue()))
		Expect(r.Update).To(HaveValue(BeTrue()))
		Expect(r.Deletion).To(HaveValue(BeTrue()))
		Expect(r.RequiredLinearHistory).To(HaveValue(BeTrue()))
		Expect(r.RequiredSignatures).To(HaveValue(BeTrue()))
		Expect(r.NonFastForward).To(HaveValue(BeTrue()))
		Expect(r.PullRequest.DismissStaleReviewsOnPush).To(HaveValue(BeTrue()))
		Expect(r.PullRequest.RequireCodeOwnerReviews).To(HaveValue(BeTrue()))
		Expect(r.PullRequest.RequireLastPushApproval).To(HaveValue(BeTrue()))
		Expect(r.PullRequest.RequiredReviewThreadResolution).To(HaveValue(BeTrue()))
		Expect(r.PullRequest.RequiredApprovingReviewCount).To(Equal(1))
		Expect(r.RequiredStatusChecks.StrictPolicy).To(HaveValue(BeTrue()))
		Expect(r.RequiredStatusChecks.DoNotEnforceOnCreate).To(HaveValue(BeTrue()))
		Expect(r.CopilotReview.ReviewOnPush).To(HaveValue(BeFalse()))
		Expect(r.CopilotReview.ReviewDraftPullRequests).To(HaveValue(BeFalse()))
	})
})
