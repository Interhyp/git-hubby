package perf

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Interhyp/git-hubby/internal/ghclient"
	"github.com/Interhyp/git-hubby/internal/mapper"
	"github.com/Interhyp/git-hubby/internal/reconciler/common/idresolver"
	"github.com/google/go-github/v93/github"
)

// ---------------------------------------------------------------------------
// Mapper / diff benchmarks (pure Go, no I/O)
// ---------------------------------------------------------------------------

func BenchmarkOrgDiffers_Equal(b *testing.B) {
	org := newOrgFixture("bench-org")
	ghOrg := mapper.OrgToGithubOrg(org)
	b.ReportAllocs()
	for b.Loop() {
		if mapper.OrgDiffers(org, *ghOrg) {
			b.Fatal("expected no difference")
		}
	}
}

func BenchmarkOrgDiffers_Differing(b *testing.B) {
	org := newOrgFixture("bench-org")
	ghOrg := mapper.OrgToGithubOrg(org)
	// Introduce a difference the diff has to discover late (worst case: all fields checked).
	desc := "drifted description"
	ghOrg.Description = &desc
	b.ReportAllocs()
	for b.Loop() {
		if !mapper.OrgDiffers(org, *ghOrg) {
			b.Fatal("expected difference")
		}
	}
}

func BenchmarkOrgToGithubOrg(b *testing.B) {
	org := newOrgFixture("bench-org")
	b.ReportAllocs()
	for b.Loop() {
		_ = mapper.OrgToGithubOrg(org)
	}
}

func BenchmarkCodeSecurityConfigurationsDiffer_Equal(b *testing.B) {
	desired := sampleCodeSecurityConfiguration()
	current := sampleCodeSecurityConfiguration()
	b.ReportAllocs()
	for b.Loop() {
		if mapper.CodeSecurityConfigurationsDiffer(desired, current) {
			b.Fatal("expected no difference")
		}
	}
}

func BenchmarkCodeSecurityConfigurationsDiffer_Differing(b *testing.B) {
	desired := sampleCodeSecurityConfiguration()
	current := sampleCodeSecurityConfiguration()
	current.CodeScanningDefaultSetup = nil // drift discovered deep in the struct
	b.ReportAllocs()
	for b.Loop() {
		if !mapper.CodeSecurityConfigurationsDiffer(desired, current) {
			b.Fatal("expected difference")
		}
	}
}

func sampleCodeSecurityConfiguration() *github.CodeSecurityConfiguration {
	enabled := "enabled"
	return &github.CodeSecurityConfiguration{
		ID:                           int64Ptr(7),
		Name:                         "secret-scanning",
		Description:                  "org secret scanning config",
		TargetType:                   strPtr("organization"),
		SecretScanning:               &enabled,
		SecretScanningPushProtection: &enabled,
		AdvancedSecurity:             &enabled,
		DependencyGraph:              &enabled,
		CodeScanningDefaultSetup:     &enabled,
	}
}

func int64Ptr(i int64) *int64 { return &i }

// ---------------------------------------------------------------------------
// ghclient response cache benchmarks
// ---------------------------------------------------------------------------

// BenchmarkResponseCache_Hit measures the cost of a cache-enabled read that is served
// from the in-memory response cache (the common case for concurrent reconciles of the
// same org within the 5 minute TTL).
func BenchmarkResponseCache_Hit(b *testing.B) {
	cc := newCallCounter()
	m := newHappyPathMock(newOrgFixture("cache-org"), orgScale{teams: 200, roles: 5, apps: 3}, cc)
	caching := ghclient.NewCachingClient(m, 5*time.Minute)
	ctx := context.Background()

	// Warm the cache.
	if _, err := caching.GetAllTeamsForOrg(ghclient.WithCache(ctx), "cache-org"); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		teams, err := caching.GetAllTeamsForOrg(ghclient.WithCache(ctx), "cache-org")
		if err != nil {
			b.Fatal(err)
		}
		if len(teams) != 200 {
			b.Fatalf("expected 200 teams, got %d", len(teams))
		}
	}
	b.ReportMetric(float64(cc.snapshot()["GetAllTeamsForOrg"]), "inner-api-calls")
}

// BenchmarkResponseCache_Miss measures the cost of a cache miss including the inner
// (mocked) paginated fetch.
func BenchmarkResponseCache_Miss(b *testing.B) {
	cc := newCallCounter()
	m := newHappyPathMock(newOrgFixture("cache-org"), orgScale{teams: 200, roles: 5, apps: 3}, cc)
	caching := ghclient.NewCachingClient(m, 0) // TTL 0 => every call misses
	ctx := ghclient.WithCache(context.Background())

	b.ReportAllocs()
	for b.Loop() {
		if _, err := caching.GetAllTeamsForOrg(ctx, "cache-org"); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(cc.snapshot()["GetAllTeamsForOrg"]), "inner-api-calls")
}

// ---------------------------------------------------------------------------
// idresolver warm-up benchmarks
//
// CreateForOrg/CreateForRepo call idresolver.New on EVERY reconciliation, which
// performs three bulk fetches (apps, teams, roles) and builds lookup maps. These
// benchmarks quantify that cost at different org sizes.
// ---------------------------------------------------------------------------

func BenchmarkIdResolverNew(b *testing.B) {
	for _, scale := range []orgScale{
		{teams: 0, roles: 0, apps: 0},
		{teams: 20, roles: 5, apps: 3},
		{teams: 200, roles: 10, apps: 10},
		{teams: 1000, roles: 20, apps: 50},
	} {
		b.Run(scaleName(scale), func(b *testing.B) {
			cc := newCallCounter()
			m := newHappyPathMock(newOrgFixture("resolver-org"), scale, cc)
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := idresolver.New(ctx, m, "resolver-org"); err != nil {
					b.Fatal(err)
				}
			}
			snap := cc.snapshot()
			b.ReportMetric(float64(snap["GetGitHubAppsInstallations"])/float64(b.N), "app-fetches/warmup")
			b.ReportMetric(float64(snap["GetAllTeamsForOrg"])/float64(b.N), "team-fetches/warmup")
			b.ReportMetric(float64(snap["GetAllOrgRoles"])/float64(b.N), "role-fetches/warmup")
		})
	}
}

// BenchmarkIdResolverNew_Cached shows the warm-up cost when the client is a
// CachingClient (production wiring): the three bulk fetches hit the in-memory cache
// within the TTL, but the lookup maps are still rebuilt on every reconciliation.
func BenchmarkIdResolverNew_Cached(b *testing.B) {
	for _, scale := range []orgScale{
		{teams: 20, roles: 5, apps: 3},
		{teams: 200, roles: 10, apps: 10},
		{teams: 1000, roles: 20, apps: 50},
	} {
		b.Run(scaleName(scale), func(b *testing.B) {
			cc := newCallCounter()
			m := newHappyPathMock(newOrgFixture("resolver-org"), scale, cc)
			caching := ghclient.NewCachingClient(m, 5*time.Minute)
			ctx := context.Background()

			// Warm the cache once, like a previous reconcile would have.
			if _, err := idresolver.New(ctx, caching, "resolver-org"); err != nil {
				b.Fatal(err)
			}
			cc.reset()

			b.ReportAllocs()
			for b.Loop() {
				if _, err := idresolver.New(ctx, caching, "resolver-org"); err != nil {
					b.Fatal(err)
				}
			}
			snap := cc.snapshot()
			b.ReportMetric(float64(snap["GetGitHubAppsInstallations"]+snap["GetAllTeamsForOrg"]+snap["GetAllOrgRoles"])/float64(b.N), "inner-fetches/warmup")
		})
	}
}

func scaleName(s orgScale) string {
	return fmt.Sprintf("%dt-%dr-%da", s.teams, s.roles, s.apps)
}
