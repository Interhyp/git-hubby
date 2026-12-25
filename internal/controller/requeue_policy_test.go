package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Interhyp/git-hubby/internal/config"
	"github.com/Interhyp/git-hubby/internal/ghclient"
	"github.com/Interhyp/git-hubby/internal/reconciler"
	"github.com/Interhyp/git-hubby/internal/reconciler/common/idresolver"
	"github.com/Interhyp/git-hubby/internal/reconciler/common/rulesets"
	"github.com/Interhyp/git-hubby/internal/reconciler/reporec"
	"github.com/Interhyp/git-hubby/internal/reconciler/spreading"
	"github.com/go-logr/logr/funcr"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_primary_ratelimit"
	"github.com/google/go-github/v94/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	logPkg "sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var _ = Describe("RequeuePolicy", func() {
	var (
		ctx    context.Context
		policy *RequeuePolicy
	)

	BeforeEach(func() {
		ctx = context.Background()
		policy = &RequeuePolicy{successInterval: 3 * time.Hour, gitHubStateInterval: 15 * time.Minute}
	})

	Describe("NewRequeuePolicy", func() {
		It("takes the intervals from the config", func() {
			p := NewRequeuePolicy(config.Config{SpreadIntervalMinutes: 180, GitHubStateRequeueIntervalMinutes: 15, SuccessRequeueJitterPercent: 10})

			Expect(p.successInterval).To(Equal(180 * time.Minute))
			Expect(p.gitHubStateInterval).To(Equal(15 * time.Minute))
			Expect(p.successJitter).To(Equal(18 * time.Minute))
		})

		It("takes the grace period and resume jitter for rate limits from the config", func() {
			cfg := config.Config{RateLimitConfig: config.RateLimitConfig{ResetGracePeriodSeconds: 25, ResumeJitterSeconds: 40}}
			p := NewRequeuePolicy(cfg)
			Expect(p.rateLimitGracePeriod).To(Equal(25 * time.Second))
			Expect(p.resumeJitter).To(Equal(40 * time.Second))
		})

		It("clamps the jitter percentage to [0, 100]", func() {
			Expect(NewRequeuePolicy(config.Config{SpreadIntervalMinutes: 180, SuccessRequeueJitterPercent: -5}).successJitter).To(BeZero())
			Expect(NewRequeuePolicy(config.Config{SpreadIntervalMinutes: 180, SuccessRequeueJitterPercent: 250}).successJitter).To(Equal(180 * time.Minute))
		})
	})

	Describe("OnSuccess", func() {
		It("requeues after the success interval without jitter", func() {
			Expect(policy.OnSuccess()).To(Equal(ctrl.Result{RequeueAfter: 3 * time.Hour}))
		})

		It("adds the random offset to the success interval", func() {
			policy.successJitter = 18 * time.Minute
			policy.randN = func(n time.Duration) time.Duration {
				Expect(n).To(Equal(18 * time.Minute))
				return 7 * time.Minute
			}
			Expect(policy.OnSuccess()).To(Equal(ctrl.Result{RequeueAfter: 3*time.Hour + 7*time.Minute}))
		})

		It("only adds positive offsets below the jitter and varies them", func() {
			policy.successJitter = 18 * time.Minute
			seen := map[time.Duration]struct{}{}
			for range 200 {
				after := policy.OnSuccess().RequeueAfter
				Expect(after).To(BeNumerically(">=", 3*time.Hour))
				Expect(after).To(BeNumerically("<", 3*time.Hour+18*time.Minute))
				seen[after] = struct{}{}
			}
			Expect(len(seen)).To(BeNumerically(">", 1))
		})
	})

	Describe("OnFactoryError", func() {
		Context("with rate limit errors", func() {
			It("should handle library rate limit error", func() {
				resetTime := time.Now().Add(10 * time.Minute)
				err := &github_primary_ratelimit.RateLimitReachedError{
					ResetTime: &resetTime,
				}

				result, returnErr := policy.OnFactoryError(ctx, err)

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically("~", time.Until(resetTime), time.Second))
			})

			It("should handle custom rate limit error", func() {
				resetTime := time.Now().Add(5 * time.Minute)
				err := &ghclient.RateLimitedError{
					ResetTime: resetTime,
				}

				result, returnErr := policy.OnFactoryError(ctx, err)

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically("~", time.Until(resetTime), time.Second))
			})

			It("should prefer library rate limit error over custom error", func() {
				resetTime1 := time.Now().Add(10 * time.Minute)
				resetTime2 := time.Now().Add(5 * time.Minute)

				libErr := &github_primary_ratelimit.RateLimitReachedError{
					ResetTime: &resetTime1,
				}
				customErr := &ghclient.RateLimitedError{
					ResetTime: resetTime2,
				}
				err := errors.Join(libErr, customErr)

				result, returnErr := policy.OnFactoryError(ctx, err)

				Expect(returnErr).ToNot(HaveOccurred())
				// Should use the library error's reset time
				Expect(result.RequeueAfter).To(BeNumerically("~", time.Until(resetTime1), time.Second))
			})

			It("should apply minimum backoff when reset time is in the past", func() {
				resetTime := time.Now().Add(-1 * time.Minute)
				err := &ghclient.RateLimitedError{
					ResetTime: resetTime,
				}

				result, returnErr := policy.OnFactoryError(ctx, err)

				Expect(returnErr).ToNot(HaveOccurred())
				// Minimum backoff applied to avoid tight-loop
				Expect(result.RequeueAfter).To(Equal(minRateLimitRequeueDelay))
			})

			It("requeues secondary limits after Retry-After, or one minute without it", func() {
				retryAfter := 90 * time.Second
				result, returnErr := policy.OnFactoryError(ctx, &github.AbuseRateLimitError{RetryAfter: &retryAfter})
				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically("~", 90*time.Second, time.Second))

				result, returnErr = policy.OnFactoryError(ctx, &github.AbuseRateLimitError{})
				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically("~", time.Minute, time.Second))
			})
		})

		Context("with spreading errors", func() {
			It("should handle RequiresSpreadError", func() {
				spreadErr := &spreading.RequiresSpreadError{
					RequeueAfter: 15 * time.Minute,
				}

				result, returnErr := policy.OnFactoryError(ctx, spreadErr)

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(15 * time.Minute))
			})

			It("should handle wrapped RequiresSpreadError", func() {
				spreadErr := &spreading.RequiresSpreadError{
					RequeueAfter: 20 * time.Minute,
				}
				wrappedErr := errors.Join(errors.New("some context"), spreadErr)

				result, returnErr := policy.OnFactoryError(ctx, wrappedErr)

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(20 * time.Minute))
			})
		})

		Context("with rate limit error taking precedence over spreading", func() {
			It("should handle rate limit error first", func() {
				resetTime := time.Now().Add(10 * time.Minute)
				rateLimitErr := &github_primary_ratelimit.RateLimitReachedError{
					ResetTime: &resetTime,
				}
				spreadErr := &spreading.RequiresSpreadError{
					RequeueAfter: 5 * time.Minute,
				}
				err := errors.Join(rateLimitErr, spreadErr)

				result, returnErr := policy.OnFactoryError(ctx, err)

				Expect(returnErr).ToNot(HaveOccurred())
				// Should use rate limit reset time, not spreading delay
				Expect(result.RequeueAfter).To(BeNumerically("~", time.Until(resetTime), time.Second))
			})
		})

		Context("with generic errors", func() {
			It("should return generic error for exponential backoff", func() {
				genericErr := errors.New("some reconciliation error")

				result, returnErr := policy.OnFactoryError(ctx, genericErr)

				Expect(returnErr).To(Equal(genericErr))
				Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
			})

			It("should return wrapped generic error", func() {
				innerErr := errors.New("inner error")
				outerErr := errors.New("outer error")
				wrappedErr := errors.Join(outerErr, innerErr)

				result, returnErr := policy.OnFactoryError(ctx, wrappedErr)

				Expect(returnErr).To(Equal(wrappedErr))
				Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
			})
		})

		Context("with nil error", func() {
			It("should return empty result with no error", func() {
				result, returnErr := policy.OnFactoryError(ctx, nil)

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})
		})

		Context("with canceled context (shutdown)", func() {
			It("should return empty result without error when context is canceled", func() {
				cancelCtx, cancel := context.WithCancel(ctx)
				cancel() // simulate SIGTERM shutdown

				result, returnErr := policy.OnFactoryError(cancelCtx, errors.New("context canceled"))

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("should suppress rate limit error when context is canceled", func() {
				cancelCtx, cancel := context.WithCancel(ctx)
				cancel()

				resetTime := time.Now().Add(10 * time.Minute)
				err := &github_primary_ratelimit.RateLimitReachedError{
					ResetTime: &resetTime,
				}

				result, returnErr := policy.OnFactoryError(cancelCtx, err)

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})

			It("should suppress spreading error when context is canceled", func() {
				cancelCtx, cancel := context.WithCancel(ctx)
				cancel()

				result, returnErr := policy.OnFactoryError(cancelCtx, &spreading.RequiresSpreadError{RequeueAfter: 15 * time.Minute})

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
			})
		})

		Context("with deadline exceeded context (timeout)", func() {
			It("should NOT suppress error when context deadline exceeded", func() {
				deadlineCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-1*time.Second))
				defer cancel()

				genericErr := errors.New("context deadline exceeded")

				result, returnErr := policy.OnFactoryError(deadlineCtx, genericErr)

				Expect(returnErr).To(Equal(genericErr))
				Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
			})

			It("should still handle rate limit error when deadline exceeded", func() {
				deadlineCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-1*time.Second))
				defer cancel()

				resetTime := time.Now().Add(10 * time.Minute)
				err := &github_primary_ratelimit.RateLimitReachedError{
					ResetTime: &resetTime,
				}

				result, returnErr := policy.OnFactoryError(deadlineCtx, err)

				Expect(returnErr).ToNot(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically("~", time.Until(resetTime), time.Second))
			})
		})
	})

	Describe("OnReconcileError", func() {
		It("requeues after the success interval for errors fixable in Kubernetes resources only", func() {
			err := fmt.Errorf("rulesets: %w", errors.Join(
				&rulesets.UnresolvedError{Ruleset: "a", Reason: rulesets.ReasonParentNotFound},
				&rulesets.ConflictError{Name: "b"},
				&idresolver.UnresolvableReferenceError{Message: "invalid bypass actor"},
			))

			result, returnErr := policy.OnReconcileError(ctx, err)

			Expect(returnErr).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: 3 * time.Hour}))
		})

		DescribeTable("requeues after the GitHub state interval if any error awaits a change on GitHub",
			func(gitHubErr error) {
				err := fmt.Errorf("sync: %w", errors.Join(&rulesets.ConflictError{Name: "b"}, gitHubErr))

				result, returnErr := policy.OnReconcileError(ctx, err)

				Expect(returnErr).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{RequeueAfter: 15 * time.Minute}))
			},
			Entry("missing default branch", &reporec.DefaultBranchNotFoundError{Branch: "develop"}),
			Entry("missing team", &idresolver.UnresolvableReferenceError{Message: "team not found", NotFound: true}),
			Entry("GitHub 422", &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusUnprocessableEntity}, Message: "Validation Failed"}),
			Entry("missing referenced Kubernetes resource (watched or not)",
				fmt.Errorf("failed to get webhook preset x: %w", apierrors.NewNotFound(schema.GroupResource{Group: "github.interhyp.de", Resource: "webhookpresets"}, "x"))),
		)

		It("caps the GitHub state interval at the success interval and ignores unset values", func() {
			err := &reporec.DefaultBranchNotFoundError{Branch: "develop"}

			result, _ := (&RequeuePolicy{successInterval: 10 * time.Minute, gitHubStateInterval: 15 * time.Minute}).OnReconcileError(ctx, err)
			Expect(result.RequeueAfter).To(Equal(10 * time.Minute))

			result, _ = (&RequeuePolicy{successInterval: 3 * time.Hour}).OnReconcileError(ctx, err)
			Expect(result.RequeueAfter).To(Equal(3 * time.Hour))
		})

		It("requeues after the delay of retry later errors without error", func() {
			err := fmt.Errorf("csc: %w", errors.Join(
				&reconciler.RetryLaterError{Reason: "enablement in progress", RequeueAfter: time.Minute},
				&reconciler.RetryLaterError{Reason: "attachment in progress", RequeueAfter: 2 * time.Minute},
			))

			result, returnErr := policy.OnReconcileError(ctx, err)

			Expect(returnErr).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{RequeueAfter: 2 * time.Minute}))
		})

		It("returns retry later errors joined with other errors for a requeue with exponential backoff", func() {
			err := errors.Join(&reconciler.RetryLaterError{Reason: "enablement in progress", RequeueAfter: time.Minute}, errors.New("boom"))

			result, returnErr := policy.OnReconcileError(ctx, err)

			Expect(returnErr).To(MatchError(err))
			Expect(result).To(Equal(ctrl.Result{}))
		})

		It("returns other errors for a requeue with exponential backoff", func() {
			for _, err := range []error{
				errors.New("boom"),
				&rulesets.UnresolvedError{Ruleset: "a", Reason: rulesets.ReasonParentUnavailable},
				errors.Join(&rulesets.UnresolvedError{Ruleset: "a", Reason: rulesets.ReasonParentNotFound}, errors.New("boom")),
				errors.Join(&reporec.DefaultBranchNotFoundError{Branch: "develop"}, errors.New("boom")),
				&github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusBadGateway}},
			} {
				result, returnErr := policy.OnReconcileError(ctx, err)

				Expect(returnErr).To(BeIdenticalTo(err), "error: %v", err)
				Expect(result).To(Equal(ctrl.Result{}), "error: %v", err)
			}
		})

		It("adds the random resume jitter to rate limit requeues", func() {
			policy.resumeJitter = 30 * time.Second
			policy.randN = func(n time.Duration) time.Duration {
				Expect(n).To(Equal(30 * time.Second))
				return 7 * time.Second
			}
			result, returnErr := policy.OnFactoryError(ctx, &ghclient.RateLimitedError{ResetTime: time.Now().Add(5 * time.Minute)})
			Expect(returnErr).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("~", 5*time.Minute+7*time.Second, time.Second))
		})

		It("adds the registry grace period to secondary limit waits", func() {
			policy.rateLimitGracePeriod = 10 * time.Second
			retryAfter := 90 * time.Second
			result, returnErr := policy.OnFactoryError(ctx, &github.AbuseRateLimitError{RetryAfter: &retryAfter})
			Expect(returnErr).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("~", 100*time.Second, time.Second))
		})

		It("requeues message-only secondary limits, which arrive as ErrorResponse", func() {
			message := "You have exceeded a secondary rate limit"
			withRetry := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Retry-After": []string{"90"}}}
			withReset := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}}
			withReset.Header.Set("X-RateLimit-Remaining", "100")
			withReset.Header.Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(2*time.Minute).Unix()))
			noHeaders := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}}

			result, returnErr := policy.OnFactoryError(ctx, &github.ErrorResponse{Response: withRetry, Message: message})
			Expect(returnErr).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("~", 90*time.Second, time.Second))

			result, returnErr = policy.OnFactoryError(ctx, &github.ErrorResponse{Response: withReset, Message: message})
			Expect(returnErr).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("~", 2*time.Minute, 2*time.Second))

			result, returnErr = policy.OnFactoryError(ctx, &github.ErrorResponse{Response: noHeaders, Message: message})
			Expect(returnErr).ToNot(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("~", time.Minute, time.Second))
		})

		It("does not treat other forbidden responses as secondary limits", func() {
			err := &github.ErrorResponse{
				Response: &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}}, Message: "Resource not accessible",
			}
			result, returnErr := policy.OnFactoryError(ctx, err)
			Expect(returnErr).To(BeIdenticalTo(err))
			Expect(result).To(Equal(ctrl.Result{}))
		})

		It("does not log secondary rate limits as reconciliation failures", func() {
			var messages []string
			logger := funcr.New(func(_, args string) { messages = append(messages, args) }, funcr.Options{})
			ctx = logPkg.IntoContext(ctx, logger)

			_, err := policy.OnReconcileError(ctx, &github.AbuseRateLimitError{})
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Join(messages, " ")).NotTo(ContainSubstring("Reconciliation failed"))

			_, err = policy.OnReconcileError(ctx, errors.New("unrelated failure"))
			Expect(err).To(HaveOccurred())
			Expect(strings.Join(messages, " ")).To(ContainSubstring("Reconciliation failed"))
		})

		It("handles rate limits like factory errors", func() {
			resetTime := time.Now().Add(10 * time.Minute)

			result, returnErr := policy.OnReconcileError(ctx, &ghclient.RateLimitedError{ResetTime: resetTime})

			Expect(returnErr).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("~", time.Until(resetTime), time.Second))
		})
	})

	Describe("requeue metrics", func() {
		count := func(controllerName string, reason RequeueReason) float64 {
			return gatheredValue("git_hubby_requeues_total", map[string]string{"controller": controllerName, "reason": string(reason)})
		}

		DescribeTable("counts the decision per controller and reason",
			func(controllerName string, reason RequeueReason, decide func(p *RequeuePolicy)) {
				p := policy.ForController(controllerName)
				before := count(controllerName, reason)

				decide(p)

				Expect(count(controllerName, reason)).To(Equal(before + 1))
			},
			Entry("success", "metrics-success", RequeueReasonSuccess, func(p *RequeuePolicy) { p.OnSuccess() }),
			Entry("rate limit", "metrics-rate-limit", RequeueReasonRateLimit, func(p *RequeuePolicy) {
				_, _ = p.OnFactoryError(ctx, &ghclient.RateLimitedError{ResetTime: time.Now().Add(time.Minute)})
			}),
			Entry("startup spreading", "metrics-spread", RequeueReasonStartupSpread, func(p *RequeuePolicy) {
				_, _ = p.OnFactoryError(ctx, &spreading.RequiresSpreadError{RequeueAfter: time.Minute})
			}),
			Entry("error", "metrics-error", RequeueReasonError, func(p *RequeuePolicy) {
				_, _ = p.OnReconcileError(ctx, errors.New("boom"))
			}),
			Entry("shutdown", "metrics-shutdown", RequeueReasonShutdown, func(p *RequeuePolicy) {
				cancelCtx, cancel := context.WithCancel(ctx)
				cancel()
				_, _ = p.OnFactoryError(cancelCtx, errors.New("context canceled"))
			}),
			Entry("user action", "metrics-user-action", RequeueReasonUserAction, func(p *RequeuePolicy) {
				_, _ = p.OnReconcileError(ctx, &rulesets.ConflictError{Name: "a"})
			}),
			Entry("awaits GitHub", "metrics-awaits-github", RequeueReasonAwaitsGitHub, func(p *RequeuePolicy) {
				_, _ = p.OnReconcileError(ctx, &reporec.DefaultBranchNotFoundError{Branch: "develop"})
			}),
			Entry("retry later", "metrics-retry-later", RequeueReasonRetryLater, func(p *RequeuePolicy) {
				_, _ = p.OnReconcileError(ctx, &reconciler.RetryLaterError{Reason: "in progress", RequeueAfter: time.Minute})
			}),
			Entry("controller specific", "metrics-new-repo", RequeueReasonNewRepository, func(p *RequeuePolicy) {
				Expect(p.RequeueAfter(RequeueReasonNewRepository, 10*time.Second)).To(Equal(ctrl.Result{RequeueAfter: 10 * time.Second}))
			}),
		)

		It("does not count nil errors", func() {
			p := policy.ForController("metrics-nil")

			_, _ = p.OnFactoryError(ctx, nil)

			Expect(count("metrics-nil", RequeueReasonError)).To(BeZero())
		})

		It("does not change the shared policy", func() {
			Expect(policy.ForController("x").controllerName).To(Equal("x"))
			Expect(policy.controllerName).To(BeEmpty())
		})
	})
})

// gatheredValue returns the value of the counter with exactly the given labels from the controller-runtime registry,
// or 0 if it was not incremented yet.
func gatheredValue(name string, labels map[string]string) float64 {
	families, err := ctrlmetrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
	metrics:
		for _, metric := range family.GetMetric() {
			if len(metric.GetLabel()) != len(labels) {
				continue
			}
			for _, label := range metric.GetLabel() {
				if labels[label.GetName()] != label.GetValue() {
					continue metrics
				}
			}
			return metric.GetCounter().GetValue()
		}
	}
	return 0
}
