package ghclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// secondaryRateLimitBody is a GitHub secondary rate limit response body, as matched by
// github_secondary_ratelimit's detection logic.
const secondaryRateLimitBody = `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again.","documentation_url":"https://docs.github.com/en/rest/overview/resources-in-the-rest-api#secondary-rate-limits"}`

func buildSecondaryRateLimitResponse(retryAfterSeconds string) *http.Response {
	resp := buildStubResponse(http.StatusForbidden, map[string]string{"Retry-After": retryAfterSeconds})
	resp.Body = io.NopCloser(strings.NewReader(secondaryRateLimitBody))
	return resp
}

// rateLimitRefreshClient supplies a rate-limit response to the client factory.
type rateLimitRefreshClient struct {
	GitHubClient
	limits *github.RateLimits
	calls  int
}

// GetRateLimit records the refresh and returns the configured response.
func (c *rateLimitRefreshClient) GetRateLimit(context.Context) (*github.RateLimits, error) {
	c.calls++
	return c.limits, nil
}

// rateLimitRefreshErrorClient simulates a refresh request that fails, e.g. because the
// secondary rate limit guard rejected it while a cooldown is active.
type rateLimitRefreshErrorClient struct {
	GitHubClient
	err error
}

// GetRateLimit always returns the configured error.
func (c *rateLimitRefreshErrorClient) GetRateLimit(context.Context) (*github.RateLimits, error) {
	return nil, c.err
}

// countingTransport records how many times RoundTrip was called, so tests can prove the guard
// short-circuited a request without reaching the inner transport.
type countingTransport struct {
	resp  *http.Response
	calls int
}

func (c *countingTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	c.calls++
	return c.resp, nil
}

// roundTripResult is the outcome of a RoundTrip call run with a deadline.
type roundTripResult struct {
	resp *http.Response
	err  error
}

// roundTripWithDeadline runs RoundTrip in a goroutine and fails the test immediately if it has
// not returned within the deadline, instead of letting a blocking regression hang the suite for
// as long as the simulated Retry-After.
func roundTripWithDeadline(rt http.RoundTripper, req *http.Request, deadline time.Duration) (*http.Response, error) {
	done := make(chan roundTripResult, 1)
	go func() {
		resp, err := rt.RoundTrip(req)
		done <- roundTripResult{resp: resp, err: err}
	}()
	select {
	case result := <-done:
		return result.resp, result.err
	case <-time.After(deadline):
		Fail("RoundTrip did not return within the deadline; it may be blocking the calling goroutine")
		return nil, nil
	}
}

var _ = Describe("newSecondaryRateLimitGuard", func() {
	var (
		registry *ratelimit.OrgRateLimitRegistry
		orgLogin string
		appID    int64
	)

	BeforeEach(func() {
		registry = ratelimit.NewOrgRateLimitRegistry(ratelimit.DefaultOrgRegistryConfig())
		orgLogin = "my-org"
		appID = int64(42)
	})

	makeRequest := func(path string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, "https://api.github.com"+path, nil)
		Expect(err).NotTo(HaveOccurred())
		return req
	}

	It("does not block the caller while a secondary rate limit is active", func() {
		stub := &stubTransport{resp: buildSecondaryRateLimitResponse("120")}
		guard := newSecondaryRateLimitGuard(stub, orgLogin, appID, registry)

		resp, err := roundTripWithDeadline(guard, makeRequest("/orgs/my-org"), 5*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
	})

	It("records a core cooldown in the registry so later requests are rejected non-blockingly", func() {
		stub := &stubTransport{resp: buildSecondaryRateLimitResponse("60")}
		guard := newSecondaryRateLimitGuard(stub, orgLogin, appID, registry)

		_, err := roundTripWithDeadline(guard, makeRequest("/orgs/my-org"), 5*time.Second)
		Expect(err).NotTo(HaveOccurred())

		until, cooling := registry.IsCoolingDown(orgLogin, ratelimit.CategoryCore)
		Expect(cooling).To(BeTrue())
		Expect(until).To(BeTemporally("~", time.Now().Add(60*time.Second), 2*time.Second))
	})

	It("records a graphql cooldown for /graphql requests, not a core cooldown", func() {
		stub := &stubTransport{resp: buildSecondaryRateLimitResponse("60")}
		guard := newSecondaryRateLimitGuard(stub, orgLogin, appID, registry)

		_, err := roundTripWithDeadline(guard, makeRequest("/graphql"), 5*time.Second)
		Expect(err).NotTo(HaveOccurred())

		_, cooling := registry.IsCoolingDown(orgLogin, ratelimit.CategoryGraphQL)
		Expect(cooling).To(BeTrue())
		_, cooling = registry.IsCoolingDown(orgLogin, ratelimit.CategoryCore)
		Expect(cooling).To(BeFalse())
	})

	It("rejects further requests for the cooling-down category without reaching the network", func() {
		counting := &countingTransport{resp: buildStubResponse(http.StatusOK, nil)}
		guard := newSecondaryRateLimitGuard(counting, orgLogin, appID, registry)
		registry.SetCooldown(orgLogin, ratelimit.CategoryCore, time.Now().Add(time.Minute), appID)

		resp, err := roundTripWithDeadline(guard, makeRequest("/orgs/my-org"), 5*time.Second)
		Expect(resp).To(BeNil())
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(counting.calls).To(Equal(0), "the inner transport must not be called while the cooldown is active")
	})

	It("still forwards requests for an unrelated category while one category is cooling down", func() {
		counting := &countingTransport{resp: buildStubResponse(http.StatusOK, nil)}
		guard := newSecondaryRateLimitGuard(counting, orgLogin, appID, registry)
		registry.SetCooldown(orgLogin, ratelimit.CategoryGraphQL, time.Now().Add(time.Minute), appID)

		resp, err := roundTripWithDeadline(guard, makeRequest("/orgs/my-org"), 5*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(counting.calls).To(Equal(1))
	})

	It("does not panic and still avoids blocking when no registry is configured", func() {
		stub := &stubTransport{resp: buildSecondaryRateLimitResponse("60")}
		guard := newSecondaryRateLimitGuard(stub, orgLogin, appID, nil)

		resp, err := roundTripWithDeadline(guard, makeRequest("/orgs/my-org"), 5*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
	})

	It("passes through normal responses untouched", func() {
		stub := &stubTransport{resp: buildStubResponse(http.StatusOK, nil)}
		guard := newSecondaryRateLimitGuard(stub, orgLogin, appID, registry)

		resp, err := roundTripWithDeadline(guard, makeRequest("/orgs/my-org"), 5*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(registry.GetState(orgLogin)).To(BeNil())
	})
})

var _ = Describe("CachingGitHubClientFactory.checkRateLimit", func() {
	It("refreshes stale REST quota and stalls when the refreshed budget is low", func() {
		registry := ratelimit.NewOrgRateLimitRegistry(ratelimit.DefaultOrgRegistryConfig())
		reset := time.Now().Add(time.Hour)
		client := &rateLimitRefreshClient{limits: &github.RateLimits{
			Core: &github.Rate{Remaining: 99, Limit: 5000, Reset: github.Timestamp{Time: reset}},
		}}
		factory := &CachingGitHubClientFactory{orgRegistry: registry}

		_, err := factory.checkRateLimit(context.Background(), "my-org", 42, client)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(rateErr.ResetTime).To(BeTemporally("~", reset.Add(ratelimit.DefaultResetGracePeriod), time.Second))
		Expect(client.calls).To(Equal(1))
		Expect(registry.GetState("my-org").AppID).To(Equal(int64(42)))
	})

	It("surfaces a cooldown discovered while refreshing, instead of silently succeeding", func() {
		registry := ratelimit.NewOrgRateLimitRegistry(ratelimit.DefaultOrgRegistryConfig())
		reset := time.Now().Add(time.Minute)
		// A cooldown recorded by the secondary rate limit guard made the refresh request itself
		// fail; the registry nonetheless now has it.
		registry.SetCooldown("my-org", ratelimit.CategoryCore, reset, 42)
		client := &rateLimitRefreshErrorClient{err: &RateLimitedError{ResetTime: reset}}
		factory := &CachingGitHubClientFactory{orgRegistry: registry}

		_, err := factory.checkRateLimit(context.Background(), "my-org", 42, client)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(rateErr.ResetTime).To(BeTemporally("~", reset, time.Second))
	})
})
