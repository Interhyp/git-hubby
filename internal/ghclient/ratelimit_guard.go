package ghclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_secondary_ratelimit"
	"github.com/google/go-github/v94/github"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// RateLimitedError reports that a GitHub API category is rate-limited and reconciliation should
// resume no earlier than ResetTime. It is used both by the registry-backed stall checks below
// and by GitHubClientWrapper's GraphQL rate-limit handling (see graphql.go).
type RateLimitedError struct {
	ResetTime time.Time
}

func (e RateLimitedError) Error() string {
	return fmt.Sprintf("GitHub rate limit exceeded, reset time: %v", e.ResetTime)
}

func (e RateLimitedError) Is(err error) bool {
	var rateLimitedError *RateLimitedError
	return errors.As(err, &rateLimitedError)
}

// checkTrackedRateLimit applies the shared threshold and refresh policy.
// The caller chooses which categories and staleness rule apply to its operation.
func checkTrackedRateLimit(
	ctx context.Context,
	registry *ratelimit.OrgRateLimitRegistry,
	orgLogin string,
	installationID int64,
	isStale func() bool,
	refresh func(context.Context) (*github.RateLimits, error),
	categories ...ratelimit.Category,
) error {
	if registry == nil {
		return nil
	}
	log := logf.FromContext(ctx)
	check := func() error {
		if stalled, delay := registry.ShouldStall(orgLogin, categories...); stalled {
			log.V(1).Info("Per-org rate limit stall detected, requeuing", "org", orgLogin, "delay", delay)
			return &RateLimitedError{ResetTime: time.Now().Add(delay)}
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	if !isStale() {
		return nil
	}
	if refresh == nil {
		return errors.New("GitHub client is required to refresh the rate limit")
	}
	limits, err := refresh(ctx)
	if err != nil {
		log.V(1).Info("Could not refresh rate limit registry, continuing without refresh", "org", orgLogin, "error", err)
		// The refresh call itself goes through the secondary rate limit guard above, so a
		// failure can mean it just recorded a new cooldown. Re-check rather than unconditionally
		// returning nil, so that cooldown is not silently dropped.
		return check()
	}
	registry.UpdateFromRateLimitResponse(orgLogin, limits, installationID)
	return check()
}

// checkGraphQLRateLimit checks the GraphQL rate limit for the client using the registry.
// It returns an error if the client should stall due to rate limiting.
func (g *GitHubClientWrapper) checkGraphQLRateLimit(ctx context.Context) error {
	return checkTrackedRateLimit(ctx, g.registry, g.orgLogin, g.installationID,
		func() bool { return g.registry.IsCategoryStale(g.orgLogin, ratelimit.CategoryGraphQL) },
		g.GetRateLimit, ratelimit.CategoryGraphQL)
}

// checkRateLimit enforces rate-limit gating for the given org using the registry when available.
// It is called at the end of GetClient once a client has been acquired (cached or newly created).
func (m *CachingGitHubClientFactory) checkRateLimit(ctx context.Context, orgLogin string, installationID int64, ghClient GitHubClient) (GitHubClient, error) {
	if m.orgRegistry == nil {
		return ghClient, nil
	}
	// GraphQL is checked when it is used, so its quota does not block REST-only reconciliations.
	if err := checkTrackedRateLimit(ctx, m.orgRegistry, orgLogin, installationID,
		func() bool { return m.orgRegistry.IsStale(orgLogin) },
		ghClient.GetRateLimit, ratelimit.CategoryCore, ratelimit.CategorySearch, ratelimit.CategoryCodeSearch); err != nil {
		return nil, err
	}
	return ghClient, nil
}

// secondaryRateLimitGuard is a RoundTripper for GitHub secondary rate limits that never sleeps.
//
// github_ratelimit.NewSecondaryLimiter's default configuration sleeps synchronously inside
// RoundTrip for the whole cooldown once a secondary rate limit (e.g. abuse detection,
// Retry-After) is detected, which can last several minutes. Since controller-runtime runs
// reconciliations on a fixed-size worker pool, that sleep would park a worker goroutine for the
// whole cooldown instead of letting the controller requeue and free the worker.
//
// secondaryRateLimitGuard instead:
//  1. rejects a request up front, without touching the network, if the OrgRateLimitRegistry
//     already has an active cooldown for the request's category. This mirrors how
//     github_primary_ratelimit.PrimaryRateLimiter preemptively rejects requests once its own
//     limit is known, and prevents a reconciliation from repeatedly hammering GitHub with doomed
//     requests for the remainder of its run once one request has revealed the cooldown;
//  2. otherwise forwards the request and, if the response reveals a new secondary rate limit,
//     records the cooldown in the registry and returns a RateLimitedError instead of sleeping and retrying.
//
// Cooldowns are recorded in the same OrgRateLimitRegistry used by the REST and GraphQL clients
// (see rateLimitTrackerTransport and GitHubClientWrapper.graphQLRateLimitError), so they also
// gate GetClient's per-reconcile stall check (checkRateLimit) for subsequent reconciliations.
type secondaryRateLimitGuard struct {
	inner    http.RoundTripper
	orgLogin string
	appID    int64
	registry *ratelimit.OrgRateLimitRegistry
}

// newSecondaryRateLimitGuard wraps inner with non-blocking secondary rate limit detection.
func newSecondaryRateLimitGuard(
	inner http.RoundTripper,
	orgLogin string,
	appID int64,
	registry *ratelimit.OrgRateLimitRegistry,
) http.RoundTripper {
	return &secondaryRateLimitGuard{inner: inner, orgLogin: orgLogin, appID: appID, registry: registry}
}

// RoundTrip rejects the request immediately if a cooldown recorded by a previous response is
// still active for its category. Otherwise it forwards the request, and a secondary rate limit in the
// response records a cooldown and is returned as a RateLimitedError. The guard does not consult
// remaining-quota thresholds, so it does not change how often quota-based stalling (checkRateLimit,
// checked once per reconcile) is evaluated.
func (g *secondaryRateLimitGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if g.registry != nil {
		category := ratelimit.ClassifyByPath(req.URL.Path)
		if until, cooling := g.registry.IsCoolingDown(g.orgLogin, category); cooling {
			return nil, &RateLimitedError{ResetTime: until}
		}
	}
	resp, err := g.inner.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil || g.registry == nil || !mayBeSecondaryRateLimit(resp) {
		return resp, err
	}
	// Detect here rather than with the library's secondary limiter: that limiter retries immediately
	// when X-RateLimit-Reset is already in the past, and records nothing when neither header is present.
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read GitHub rate-limit response: %w", err)
	}
	var limit github_secondary_ratelimit.SecondaryRateLimitBody
	deadline, ok := time.Time{}, false
	if json.Unmarshal(body, &limit) == nil {
		deadline, ok = SecondaryRateLimitDeadline(resp, limit.Message, limit.DocumentURL, time.Now())
	}
	if !ok {
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp, nil
	}
	// The error replaces the response, so every secondary limit reaches callers as one error type.
	until := g.recordCooldown(req, resp, deadline)
	return nil, &RateLimitedError{ResetTime: until}
}

// mayBeSecondaryRateLimit reports whether resp has the status and headers of a secondary rate limit. Only the
// message of the response body tells whether it is one, see SecondaryRateLimitDeadline.
func mayBeSecondaryRateLimit(resp *http.Response) bool {
	return (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
		resp.Header.Get("X-RateLimit-Remaining") != "0"
}

// SecondaryRateLimitDeadline returns when the GitHub secondary rate limit signalled by resp ends, and false if resp is
// no secondary rate limit. message and documentationURL are the fields of the response body. The deadline is
// Retry-After, else a future X-RateLimit-Reset, else one minute, the wait GitHub recommends when it gives no retry
// time. It does not include the registry's grace period.
func SecondaryRateLimitDeadline(resp *http.Response, message, documentationURL string, now time.Time) (time.Time, bool) {
	if resp == nil || !mayBeSecondaryRateLimit(resp) ||
		!(github_secondary_ratelimit.SecondaryRateLimitBody{Message: message, DocumentURL: documentationURL}).IsSecondaryRateLimit() {
		return time.Time{}, false
	}
	if seconds, err := strconv.ParseInt(resp.Header.Get("Retry-After"), 10, 64); err == nil && seconds > 0 {
		return now.Add(time.Duration(seconds) * time.Second), true
	}
	if epoch, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(epoch, 0).After(now) {
		return time.Unix(epoch, 0), true
	}
	return now.Add(time.Minute), true
}

// recordCooldown stores a secondary rate limit in the registry and returns the effective deadline, which
// includes the grace period. The category comes from the X-RateLimit-Resource header when present and
// falls back to the request path (mirrors rateLimitTrackerTransport's classification).
func (g *secondaryRateLimitGuard) recordCooldown(req *http.Request, resp *http.Response, resetTime time.Time) time.Time {
	category := ratelimit.ClassifyRequest(req, resp.Header.Get("X-RateLimit-Resource"))
	return g.registry.SetCooldown(g.orgLogin, category, resetTime, g.appID)
}
