package ghclient

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// fakeClient implements GitHubClient (via embedding a nil) with only the methods
// we need for testing. It counts calls to verify caching behavior.
type fakeClient struct {
	GitHubClient // embed nil — panics on any unimplemented method (tests only call what we override)

	teamCallCount           atomic.Int64
	appsCallCount           atomic.Int64
	customOrgRoleCallCount  atomic.Int64
	customRepoRoleCallCount atomic.Int64

	teams           []*github.Team
	apps            []*github.Installation
	customOrgRoles  []*github.CustomOrgRole
	customRepoRoles []*github.CustomRepoRoles
}

func (f *fakeClient) GetAllTeamsForOrg(_ context.Context, _ string) ([]*github.Team, error) {
	f.teamCallCount.Add(1)
	return f.teams, nil
}

func (f *fakeClient) GetGitHubAppsInstallations(_ context.Context, _ string) ([]*github.Installation, error) {
	f.appsCallCount.Add(1)
	return f.apps, nil
}

func (f *fakeClient) GetAllOrgRoles(_ context.Context, _ string) ([]*github.CustomOrgRole, error) {
	f.customOrgRoleCallCount.Add(1)
	return f.customOrgRoles, nil
}

func (f *fakeClient) GetAllCustomRepositoryRoles(_ context.Context, _ string) ([]*github.CustomRepoRoles, error) {
	f.customRepoRoleCallCount.Add(1)
	return f.customRepoRoles, nil
}

var _ = Describe("CachingClient", func() {
	var (
		inner  *fakeClient
		cached *CachingClient
	)

	BeforeEach(func() {
		inner = &fakeClient{
			teams: []*github.Team{
				{ID: new(int64(1)), Slug: new("team-a")},
				{ID: new(int64(2)), Slug: new("team-b")},
			},
			apps: []*github.Installation{
				{ID: new(int64(10)), AppSlug: new("github-actions")},
			},
			customOrgRoles: []*github.CustomOrgRole{
				{ID: new(int64(99)), Name: new("maintain")},
			},
			customRepoRoles: []*github.CustomRepoRoles{
				{ID: new(int64(100)), Name: new("labeler")},
			},
		}
		cached = NewCachingClient(inner, 5*time.Minute)
	})

	Describe("WithCache context", func() {
		It("isCacheEnabled returns false for plain context", func() {
			Expect(isCacheEnabled(context.Background())).To(BeFalse())
		})

		It("isCacheEnabled returns true for WithCache context", func() {
			ctx := WithCache(context.Background())
			Expect(isCacheEnabled(ctx)).To(BeTrue())
		})
	})

	Describe("GetAllTeamsForOrg", func() {
		Context("without cache context", func() {
			It("always calls the inner client", func() {
				ctx := context.Background()

				result1, err := cached.GetAllTeamsForOrg(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(result1).To(HaveLen(2))

				result2, err := cached.GetAllTeamsForOrg(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(result2).To(HaveLen(2))

				Expect(inner.teamCallCount.Load()).To(Equal(int64(2)))
			})
		})

		Context("with cache context", func() {
			It("caches the result on first call and returns cached on second", func() {
				ctx := WithCache(context.Background())

				result1, err := cached.GetAllTeamsForOrg(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(result1).To(HaveLen(2))

				result2, err := cached.GetAllTeamsForOrg(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(result2).To(HaveLen(2))

				Expect(inner.teamCallCount.Load()).To(Equal(int64(1)))
			})

			It("returns fresh data after TTL expires", func() {
				shortTTL := NewCachingClient(inner, 1*time.Millisecond)
				ctx := WithCache(context.Background())

				_, err := shortTTL.GetAllTeamsForOrg(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())

				time.Sleep(5 * time.Millisecond)

				_, err = shortTTL.GetAllTeamsForOrg(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())

				Expect(inner.teamCallCount.Load()).To(Equal(int64(2)))
			})
		})

		Context("mixed cache and non-cache calls", func() {
			It("non-cache call does not invalidate existing cache", func() {
				cacheCtx := WithCache(context.Background())
				plainCtx := context.Background()

				// Populate cache
				_, err := cached.GetAllTeamsForOrg(cacheCtx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(inner.teamCallCount.Load()).To(Equal(int64(1)))

				// Non-cache call goes to API directly
				_, err = cached.GetAllTeamsForOrg(plainCtx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(inner.teamCallCount.Load()).To(Equal(int64(2)))

				// Cache still valid for cache-enabled calls
				_, err = cached.GetAllTeamsForOrg(cacheCtx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(inner.teamCallCount.Load()).To(Equal(int64(2)))
			})
		})
	})

	Describe("GetGitHubAppsInstallations", func() {
		Context("with cache context", func() {
			It("caches the result", func() {
				ctx := WithCache(context.Background())

				result, err := cached.GetGitHubAppsInstallations(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(HaveLen(1))
				Expect(result[0].GetAppSlug()).To(Equal("github-actions"))

				_, err = cached.GetGitHubAppsInstallations(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())

				Expect(inner.appsCallCount.Load()).To(Equal(int64(1)))
			})
		})

		Context("without cache context", func() {
			It("does not cache", func() {
				ctx := context.Background()

				_, _ = cached.GetGitHubAppsInstallations(ctx, "my-org")
				_, _ = cached.GetGitHubAppsInstallations(ctx, "my-org")

				Expect(inner.appsCallCount.Load()).To(Equal(int64(2)))
			})
		})
	})

	Describe("GetAllOrgRoles", func() {
		Context("with cache context", func() {
			It("caches the result", func() {
				ctx := WithCache(context.Background())

				result, err := cached.GetAllOrgRoles(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(HaveLen(1))
				Expect(result[0].GetName()).To(Equal("maintain"))

				_, err = cached.GetAllOrgRoles(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())

				Expect(inner.customOrgRoleCallCount.Load()).To(Equal(int64(1)))
			})
		})

		Context("without cache context", func() {
			It("does not cache", func() {
				ctx := context.Background()

				_, _ = cached.GetAllOrgRoles(ctx, "my-org")
				_, _ = cached.GetAllOrgRoles(ctx, "my-org")

				Expect(inner.customOrgRoleCallCount.Load()).To(Equal(int64(2)))
			})
		})
	})

	Describe("GetAllCustomRepositoryRoles", func() {
		Context("with cache context", func() {
			It("caches the result", func() {
				ctx := WithCache(context.Background())

				result, err := cached.GetAllCustomRepositoryRoles(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(HaveLen(1))
				Expect(result[0].GetName()).To(Equal("labeler"))

				_, err = cached.GetAllCustomRepositoryRoles(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())

				Expect(inner.customRepoRoleCallCount.Load()).To(Equal(int64(1)))
			})

			It("invalidates the cached result with InvalidateAll", func() {
				ctx := WithCache(context.Background())

				_, err := cached.GetAllCustomRepositoryRoles(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())
				cached.InvalidateAll()
				_, err = cached.GetAllCustomRepositoryRoles(ctx, "my-org")
				Expect(err).NotTo(HaveOccurred())

				Expect(inner.customRepoRoleCallCount.Load()).To(Equal(int64(2)))
			})
		})

		Context("without cache context", func() {
			It("does not cache", func() {
				ctx := context.Background()

				_, _ = cached.GetAllCustomRepositoryRoles(ctx, "my-org")
				_, _ = cached.GetAllCustomRepositoryRoles(ctx, "my-org")

				Expect(inner.customRepoRoleCallCount.Load()).To(Equal(int64(2)))
			})
		})
	})

	Describe("metrics", func() {
		lookups := func(result string) float64 {
			return gatheredValue("git_hubby_github_response_cache_lookups_total", map[string]string{"cache": "teams", "result": result})
		}

		invalidationCount := func() float64 {
			return gatheredValue("git_hubby_github_response_cache_invalidations_total", map[string]string{"cache": "teams"})
		}

		It("counts hits, misses and invalidations per cache", func() {
			hits, misses := lookups("hit"), lookups("miss")
			invalidations := invalidationCount()
			ctx := WithCache(context.Background())

			_, _ = cached.GetAllTeamsForOrg(ctx, "my-org")
			_, _ = cached.GetAllTeamsForOrg(ctx, "my-org")
			cached.InvalidateAll()
			_, _ = cached.GetAllTeamsForOrg(ctx, "my-org")

			Expect(lookups("hit")).To(Equal(hits + 1))
			Expect(lookups("miss")).To(Equal(misses + 2))
			Expect(invalidationCount()).To(Equal(invalidations + 1))
		})

		It("does not count calls bypassing the cache", func() {
			hits, misses := lookups("hit"), lookups("miss")

			_, _ = cached.GetAllTeamsForOrg(context.Background(), "my-org")

			Expect(lookups("hit")).To(Equal(hits))
			Expect(lookups("miss")).To(Equal(misses))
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
