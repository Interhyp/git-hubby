package controller

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/Interhyp/git-hubby/internal/config"
	"github.com/Interhyp/git-hubby/internal/ghclient"
	"github.com/Interhyp/git-hubby/internal/reconciler"
	"github.com/Interhyp/git-hubby/internal/reconciler/spreading"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_primary_ratelimit"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_secondary_ratelimit"
	"github.com/google/go-github/v93/github"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	logPkg "sigs.k8s.io/controller-runtime/pkg/log"
)

// minRateLimitRequeueDelay is the minimum delay before a rate-limited resource is reconciled again, to avoid tight
// loops if the reset time is already in the past.
const minRateLimitRequeueDelay = 30 * time.Second

// RequeuePolicy decides when the controllers reconcile a resource again. It is shared by all controllers, so that
// resources of all kinds are requeued consistently.
type RequeuePolicy struct {
	// successInterval is used after successful reconciliations (drift detection) and for errors that are fixed by
	// changing Kubernetes resources (watch events trigger the reconciliation earlier).
	successInterval time.Duration
	// gitHubStateInterval is used for errors that are fixed by a change on GitHub or by creating a referenced
	// Kubernetes resource. Capped at successInterval; ignored if <= 0.
	gitHubStateInterval time.Duration
	// successJitter is the maximum random offset added to successInterval. The offset is positive only, so that
	// successInterval stays a lower bound (required by startup spreading, see spreading.Config.SpreadInterval).
	// Without it, resources reconciled at the same time are requeued together forever.
	successJitter time.Duration
	// rateLimitGracePeriod is added to secondary rate limit waits, matching the grace period of registry cooldowns.
	rateLimitGracePeriod time.Duration
	// resumeJitter is the maximum random offset added to rate-limit requeues. The offset is positive only, so no
	// worker resumes before its limit or cooldown ends.
	resumeJitter time.Duration
	// randN returns a random duration in [0, n); replaceable in tests. Defaults to rand.N.
	randN func(n time.Duration) time.Duration
	// controllerName labels the requeue metrics, see ForController.
	controllerName string
}

// NewRequeuePolicy creates the requeue policy from the operator configuration.
func NewRequeuePolicy(cfg config.Config) *RequeuePolicy {
	return &RequeuePolicy{
		successInterval:      cfg.SuccessRequeueInterval(),
		gitHubStateInterval:  cfg.GitHubStateRequeueInterval(),
		successJitter:        cfg.SuccessRequeueJitter(),
		rateLimitGracePeriod: cfg.RateLimitConfig.ResetGracePeriod(),
		resumeJitter:         cfg.RateLimitConfig.ResumeJitter(),
	}
}

// ForController returns a copy of the policy whose requeue decisions are counted for the given controller.
func (p *RequeuePolicy) ForController(name string) *RequeuePolicy {
	c := *p
	c.controllerName = name
	return &c
}

// RequeueAfter returns a result that requeues after the given delay and counts the decision with the given reason. It
// is used by the controllers for requeues outside of the policy.
func (p *RequeuePolicy) RequeueAfter(reason RequeueReason, delay time.Duration) ctrl.Result {
	countRequeue(p.controllerName, reason)
	return ctrl.Result{RequeueAfter: delay}
}

// OnSuccess returns the result after a successful reconciliation: the resource is reconciled again after the success
// interval plus a random offset in [0, successJitter) to detect drift on GitHub. The offset keeps resources that were
// reconciled at the same time from being requeued together on every cycle.
func (p *RequeuePolicy) OnSuccess() ctrl.Result {
	return p.RequeueAfter(RequeueReasonSuccess, p.successInterval+p.randomJitter())
}

func (p *RequeuePolicy) randomJitter() time.Duration {
	return p.randomOffset(p.successJitter)
}

// randomResumeJitter returns the random offset for a rate-limit requeue, see resumeJitter.
func (p *RequeuePolicy) randomResumeJitter() time.Duration {
	return p.randomOffset(p.resumeJitter)
}

func (p *RequeuePolicy) randomOffset(window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	if p.randN != nil {
		return p.randN(window)
	}
	return rand.N(window)
}

// OnFactoryError returns the result for errors that occur before the reconciliation, i.e. while the reconciler is
// created (see reconcilerfactory.Factory):
//   - canceled context (shutdown): no requeue
//   - GitHub rate limit reached: requeue after the reset time (at least minRateLimitRequeueDelay)
//   - startup spreading: requeue after the calculated delay
//   - any other error: returned for a requeue with exponential backoff
func (p *RequeuePolicy) OnFactoryError(ctx context.Context, err error) (ctrl.Result, error) {
	// Context canceled during shutdown (SIGTERM) — not a real error, no requeue needed.
	// Note: context.DeadlineExceeded (from the controller's own 5-minute timeout) is a
	// legitimate error and should still be requeued, so we only check for context.Canceled.
	if errors.Is(ctx.Err(), context.Canceled) {
		logPkg.FromContext(ctx).Info("Reconciliation canceled due to shutdown")
		countRequeue(p.controllerName, RequeueReasonShutdown)
		return ctrl.Result{}, nil
	}

	var resetTime *time.Time
	if libRateLimitErr, ok := errors.AsType[*github_primary_ratelimit.RateLimitReachedError](err); ok {
		resetTime = libRateLimitErr.ResetTime
	}
	if ownRateLimitErr, ok := errors.AsType[*ghclient.RateLimitedError](err); resetTime == nil && ok {
		resetTime = &ownRateLimitErr.ResetTime
	}
	if wait, ok := secondaryRateLimitWait(err); resetTime == nil && ok {
		// The grace period matches the registry cooldown, so the requeue does not land before the cooldown ends.
		t := time.Now().Add(wait + p.rateLimitGracePeriod)
		resetTime = &t
	}
	if resetTime != nil {
		// The random offset spreads workers that were blocked by the same limit, so they do not resume at once.
		delay := max(time.Until(*resetTime), minRateLimitRequeueDelay) + p.randomResumeJitter()
		logPkg.FromContext(ctx).Info("GitHub API rate limit reached, requeuing after reset time", "resetTime", *resetTime, "requeueAfter", delay)
		return p.RequeueAfter(RequeueReasonRateLimit, delay), nil
	}

	if requiresSpreadError, ok := errors.AsType[*spreading.RequiresSpreadError](err); ok {
		return p.RequeueAfter(RequeueReasonStartupSpread, requiresSpreadError.RequeueAfter), nil
	}

	if err != nil {
		countRequeue(p.controllerName, RequeueReasonError)
	}
	return ctrl.Result{}, err // normal error requeue with exponential backoff
}

// OnReconcileError returns the result for errors of the reconciliation. Errors that only require user action (see
// reconciler.RequiresUserAction), e.g. conflicting definitions, unresolvable ruleset chains, missing references or a
// missing default branch, are requeued without error (no exponential backoff); the affected conditions have already
// been set to False with reason UserActionRequired by the executor. The requeue interval depends on where the user
// has to act:
//   - Kubernetes resources only (spec, presets): watches reconcile the resource once they change, so the success
//     interval is used.
//   - GitHub (see reconciler.AwaitsGitHubChange, e.g. a missing team or GitHub App): no watch event signals the
//     change, so the shorter GitHub state interval is used.
//   - Missing referenced Kubernetes resources (NotFound): watched kinds (presets, code security configurations)
//     reconcile the resource once they are created, but not all referenced kinds are watched (e.g. secrets). The
//     GitHub state interval is used as well, so that resources created later (e.g. in a later Argo CD sync wave)
//     are picked up without tracking which kinds are watched.
//
// Errors consisting only of reconciler.RetryLaterErrors (transient states on GitHub that resolve on their own) are
// requeued after their delay without error.
//
// All other errors are logged and handled like errors of the factory, see OnFactoryError.
func (p *RequeuePolicy) OnReconcileError(ctx context.Context, err error) (ctrl.Result, error) {
	log := logPkg.FromContext(ctx)
	if requeueAfter, ok := reconciler.RetryLater(err); ok {
		log.Info("Reconciliation blocked by a transient state on GitHub, retrying later", "reason", err.Error(), "requeueAfter", requeueAfter)
		return p.RequeueAfter(RequeueReasonRetryLater, requeueAfter), nil
	}
	if reconciler.RequiresUserAction(err) {
		reason, requeueAfter := p.userActionRequeue(err)
		log.Info("Reconciliation requires user action, waiting for a change", "reason", err.Error(), "requeueAfter", requeueAfter)
		return p.RequeueAfter(reason, requeueAfter), nil
	}
	result, returnErr := p.OnFactoryError(ctx, err)
	if returnErr != nil {
		log.Error(returnErr, "Reconciliation failed")
	}
	return result, returnErr
}

// secondaryRateLimitWait returns how long to wait after a GitHub secondary rate limit error, and false for other errors.
// go-github returns *github.AbuseRateLimitError only for some documentation URLs, so a message-only secondary limit
// arrives as *github.ErrorResponse. It is matched like the ghclient guard does, and waits as the guard's cooldown does.
func secondaryRateLimitWait(err error) (time.Duration, bool) {
	if abuseErr, ok := errors.AsType[*github.AbuseRateLimitError](err); ok {
		if abuseErr.RetryAfter != nil && *abuseErr.RetryAfter > 0 {
			return *abuseErr.RetryAfter, true
		}
		return time.Minute, true
	}
	response, ok := errors.AsType[*github.ErrorResponse](err)
	if !ok || response.Response == nil ||
		(response.Response.StatusCode != http.StatusForbidden && response.Response.StatusCode != http.StatusTooManyRequests) ||
		response.Response.Header.Get("X-RateLimit-Remaining") == "0" ||
		!(github_secondary_ratelimit.SecondaryRateLimitBody{Message: response.Message, DocumentURL: response.DocumentationURL}).IsSecondaryRateLimit() {
		return 0, false
	}
	headers := response.Response.Header
	if seconds, err := strconv.ParseInt(headers.Get("Retry-After"), 10, 64); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second, true
	}
	if epoch, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(epoch, 0).After(time.Now()) {
		return time.Until(time.Unix(epoch, 0)), true
	}
	return time.Minute, true
}

// userActionRequeue returns the requeue reason and interval for errors requiring user action, see OnReconcileError.
func (p *RequeuePolicy) userActionRequeue(err error) (RequeueReason, time.Duration) {
	if reconciler.AwaitsGitHubChange(err) || apierrors.IsNotFound(err) {
		if p.gitHubStateInterval > 0 {
			return RequeueReasonAwaitsGitHub, min(p.successInterval, p.gitHubStateInterval)
		}
		return RequeueReasonAwaitsGitHub, p.successInterval
	}
	return RequeueReasonUserAction, p.successInterval
}
