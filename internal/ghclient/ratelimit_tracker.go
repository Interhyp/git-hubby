package ghclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/google/go-github/v93/github"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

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
		return nil
	}
	registry.UpdateFromRateLimitResponse(orgLogin, limits, installationID)
	return check()
}

// rateLimitTrackerTransport tracks response headers for both APIs and enforces
// GraphQL quota and cooldowns before GraphQL requests.
type rateLimitTrackerTransport struct {
	inner      http.RoundTripper
	orgLogin   string
	appID      int64
	registry   *ratelimit.OrgRateLimitRegistry
	restClient *github.Client

	mu        sync.Mutex
	resetTime time.Time
}

// newRateLimitTrackerTransport wraps the given transport with rate limit header tracking.
func newRateLimitTrackerTransport(
	inner http.RoundTripper,
	orgLogin string,
	appID int64,
	registry *ratelimit.OrgRateLimitRegistry,
) *rateLimitTrackerTransport {
	return &rateLimitTrackerTransport{
		inner:    inner,
		orgLogin: orgLogin,
		appID:    appID,
		registry: registry,
	}
}

// RoundTrip checks GraphQL limits before GraphQL requests and records rate-limit
// headers for both APIs. The free REST /rate_limit refresh bypasses the GraphQL check.
func (t *rateLimitTrackerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	isGraphQL := req.Method == http.MethodPost && ratelimit.ClassifyByPath(req.URL.Path) == ratelimit.CategoryGraphQL
	var capture *graphQLResponseCapture
	if isGraphQL {
		capture, _ = req.Context().Value(graphQLCaptureKey{}).(*graphQLResponseCapture)
		checkCtx := req.Context()
		if capture != nil && capture.ctx != nil {
			// A REST refresh must retain the caller's context rather than GraphQL-only overrides.
			checkCtx = capture.ctx
		}
		if err := t.checkGraphQLRateLimit(checkCtx); err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, err
		}
	}

	resp, err := t.inner.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}

	if t.registry != nil {
		remaining := parseRateLimitIntHeader(resp.Header.Get("X-RateLimit-Remaining"))
		limit := parseRateLimitIntHeader(resp.Header.Get("X-RateLimit-Limit"))
		resetEpoch := parseRateLimitInt64Header(resp.Header.Get("X-RateLimit-Reset"))

		// Only record if all three headers are present and sensible
		if remaining >= 0 && limit > 0 && resetEpoch > 0 {
			resetTime := time.Unix(resetEpoch, 0)
			resourceHeader := resp.Header.Get("X-RateLimit-Resource")
			category := ratelimit.ClassifyRequest(req, resourceHeader)
			t.registry.Update(t.orgLogin, category, remaining, limit, resetTime, t.appID)
		}
	}
	if isGraphQL {
		t.captureGraphQLResponse(resp, capture)
	}
	return resp, nil
}

// captureGraphQLResponse retains the response for githubv4 error handling and
// records GraphQL rate-limit errors when its body is consumed.
func (t *rateLimitTrackerTransport) captureGraphQLResponse(resp *http.Response, capture *graphQLResponseCapture) {
	if capture == nil {
		capture = &graphQLResponseCapture{}
	}
	capture.response = resp
	// A redirect can reuse the request context; keep only the latest response body.
	capture.body.Reset()
	capture.rateLimitErr = nil
	if resp.Body != nil {
		resp.Body = &graphQLCaptureBody{
			Reader: io.TeeReader(resp.Body, &capture.body), Closer: resp.Body,
			capture: capture, transport: t,
		}
	} else {
		capture.rateLimitErr = t.rateLimitFromResponse(resp, nil, capture.secondaryResetTime)
	}
}

// graphQLCaptureBody records the response as githubv4 reads it and tracks rate
// limits once the body has been consumed.
type graphQLCaptureBody struct {
	io.Reader
	io.Closer
	capture   *graphQLResponseCapture
	transport *rateLimitTrackerTransport
	once      sync.Once
}

// Close records any GraphQL rate-limit response and closes the original body.
func (b *graphQLCaptureBody) Close() error {
	err := b.Closer.Close()
	// A response can be closed more than once; record its cooldown only once.
	b.once.Do(func() {
		b.capture.rateLimitErr = b.transport.rateLimitFromResponse(
			b.capture.response, b.capture.body.Bytes(), b.capture.secondaryResetTime,
		)
	})
	return err
}

// checkGraphQLRateLimit enforces the request-level cooldown and GraphQL threshold.
func (t *rateLimitTrackerTransport) checkGraphQLRateLimit(ctx context.Context) error {
	t.mu.Lock()
	resetTime := t.resetTime
	t.mu.Unlock()
	if time.Now().Before(resetTime) {
		return &RateLimitedError{ResetTime: resetTime}
	}
	if t.registry == nil {
		return nil
	}
	var refresh func(context.Context) (*github.RateLimits, error)
	if t.restClient != nil {
		refresh = func(ctx context.Context) (*github.RateLimits, error) {
			return getRateLimit(ctx, t.restClient)
		}
	}
	return checkTrackedRateLimit(ctx, t.registry, t.orgLogin, t.appID,
		func() bool { return t.registry.IsCategoryStale(t.orgLogin, ratelimit.CategoryGraphQL) },
		refresh, ratelimit.CategoryGraphQL)
}

// rateLimitFromResponse recognizes GraphQL rate-limit errors in HTTP 200, 403, and 429 responses.
func (t *rateLimitTrackerTransport) rateLimitFromResponse(resp *http.Response, body []byte, secondaryResetTime *time.Time) error {
	var envelope struct {
		Errors  GraphQLErrors `json:"errors"`
		Message string        `json:"message"`
	}
	err := json.Unmarshal(body, &envelope)
	switch resp.StatusCode {
	case http.StatusOK:
		if err != nil || len(envelope.Errors) == 0 {
			return nil
		}
	case http.StatusForbidden, http.StatusTooManyRequests:
		if envelope.Message != "" {
			envelope.Errors = append(envelope.Errors, GraphQLError{Message: envelope.Message})
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			envelope.Errors = append(envelope.Errors, GraphQLError{Type: "RATE_LIMITED"})
		}
	default:
		return nil
	}
	return t.graphQLRateLimitError(resp.Header, envelope.Errors, secondaryResetTime)
}

// graphQLRateLimitError records the latest primary or secondary cooldown.
func (t *rateLimitTrackerTransport) graphQLRateLimitError(
	headers http.Header,
	graphQLErrors GraphQLErrors,
	secondaryResetTime *time.Time,
) error {
	limited := headers.Get("X-RateLimit-Remaining") == "0"
	secondaryLimited := false
	for _, entry := range graphQLErrors {
		message := strings.ToLower(entry.Message)
		if strings.Contains(message, "secondary rate limit") {
			secondaryLimited = true
		}
		if entry.Type == "RATE_LIMITED" || strings.Contains(message, "rate limit exceeded") || secondaryLimited {
			limited = true
		}
	}
	if !limited {
		return nil
	}

	// Match the REST limiter: prefer Retry-After, then the reset header, with one minute as fallback.
	now := time.Now()
	reset := now.Add(time.Minute)
	if secondaryResetTime != nil && secondaryResetTime.After(now) {
		reset = *secondaryResetTime
	} else if retryAfterSeconds, err := strconv.ParseInt(headers.Get("Retry-After"), 10, 64); err == nil && retryAfterSeconds > 0 {
		reset = now.Add(time.Duration(retryAfterSeconds) * time.Second)
	} else if secondaryLimited || headers.Get("X-RateLimit-Remaining") == "0" {
		if epoch, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			if resetAt := time.Unix(epoch, 0); resetAt.After(now) {
				reset = resetAt
				if headers.Get("X-RateLimit-Remaining") == "0" && t.registry != nil {
					if stalled, delay := t.registry.ShouldStall(t.orgLogin, ratelimit.CategoryGraphQL); stalled {
						reset = now.Add(delay)
					}
				}
			}
		}
	}
	t.mu.Lock()
	if reset.After(t.resetTime) {
		t.resetTime = reset
	}
	reset = t.resetTime
	t.mu.Unlock()
	return &RateLimitedError{ResetTime: reset}
}

func parseRateLimitIntHeader(s string) int {
	if s == "" {
		return -1
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return -1
	}
	return v
}

func parseRateLimitInt64Header(s string) int64 {
	if s == "" {
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}
