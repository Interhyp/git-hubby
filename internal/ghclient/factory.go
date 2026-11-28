package ghclient

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/PuerkitoBio/rehttp"
	"github.com/gofri/go-github-pagination/githubpagination"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_primary_ratelimit"
	"github.com/google/go-github/v93/github"
	"github.com/shurcooL/githubv4"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	v1 "k8s.io/api/core/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// ClientConfig holds configuration for GitHub client creation
type ClientConfig struct {
	// Client timeout for HTTP requests
	Timeout time.Duration
	// Whether to enable retry middleware
	EnableRetry bool
	// Whether to enable metrics collection. Metrics are only recorded if MeterProvider is set as well.
	EnableMetrics bool
	// MeterProvider receives the HTTP client metrics of the GitHub clients (see buildCoreTransport).
	MeterProvider metric.MeterProvider
	// Whether to enable request logging
	EnableLogging bool
	// Maximum number of retries for failed requests
	MaxRetries int
	// Base delay for exponential backoff
	RetryBaseDelay time.Duration
	// Maximum delay between retries
	RetryMaxDelay time.Duration
	// ResponseCacheTTL controls how long expensive list operations (teams, apps, roles)
	// are cached in the CachingClient wrapper. Caching is opt-in per call via WithCache(ctx).
	// Zero disables the caching wrapper entirely.
	ResponseCacheTTL time.Duration
	// ResilientAuth enables the resilient GitHub App authentication: the installation token
	// is cached, transient transport errors are retried and a 401 discards the cached token.
	// Disabled by default, in which case every request fetches its own installation token.
	ResilientAuth bool
}

// AppConfig identifies a GitHub App installation for client creation and caching.
// CredentialsSecretName may be left empty, in which case the factory falls back to its
// configured legacySecretName.
type AppConfig struct {
	InstallationID        int64
	CredentialsSecretName string
}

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

// DefaultClientConfig returns a configuration with sensible defaults
func DefaultClientConfig() *ClientConfig {
	return &ClientConfig{
		Timeout:          2 * time.Minute,
		EnableRetry:      true,
		EnableMetrics:    true,
		EnableLogging:    false, // Disabled by default to avoid log spam
		MaxRetries:       3,
		RetryBaseDelay:   1 * time.Second,
		RetryMaxDelay:    10 * time.Second,
		ResponseCacheTTL: 5 * time.Minute,
	}
}

// ClientInfo holds metadata about a cached client
type ClientInfo struct {
	Client         GitHubClient
	InstallationID int64
	CacheKey       string
	SecretName     string
	OrgLogin       string
}

// CachingGitHubClientFactory creates and caches GitHub clients with proper lifecycle and thread safety.
// Credentials are cached per secret name and clients are cached per organization (cacheKey).
// Primary rate limit state is shared per GitHub App Installation ID so all clients of the same installation share a quota bucket.
type CachingGitHubClientFactory struct {
	mu               sync.RWMutex
	clients          map[string]*ClientInfo
	config           *ClientConfig
	secretProvider   SecretProviderFunc
	credentials      map[string]*AppCredentials
	rateLimitStates  map[int64]*github_primary_ratelimit.RateLimitState
	legacySecretName string
	// orgRegistry, if non-nil, receives rate limit header updates from every API response.
	orgRegistry *ratelimit.OrgRateLimitRegistry
}

// AppCredentials holds parsed GitHub App credentials
type AppCredentials struct {
	AppID      int64
	PrivateKey *rsa.PrivateKey
}

// SecretProviderFunc fetches a Kubernetes Secret by name. The factory calls this function
// lazily on first client creation for a given credential secret.
type SecretProviderFunc = func(ctx context.Context, secretName string) (*v1.Secret, error)

// NewGitHubCachingClientFactory creates a new client cache with the given configuration. The necessary GitHub App
// credentials are fetched lazily via the given SecretProviderFunc upon first client creation for each secret.
// legacySecretName is the fallback credentials secret name used for Organizations that still rely on the
// deprecated GitHubAppInstallationId field rather than the new GitHubAppConfig.
// orgRegistry is optional: when non-nil, every API response's rate limit headers are recorded in the registry.
func NewGitHubCachingClientFactory(config *ClientConfig, providerFunc SecretProviderFunc, legacySecretName string, orgRegistry *ratelimit.OrgRateLimitRegistry) (*CachingGitHubClientFactory, error) {
	if config == nil {
		config = DefaultClientConfig()
	}

	manager := &CachingGitHubClientFactory{
		clients:          make(map[string]*ClientInfo),
		credentials:      make(map[string]*AppCredentials),
		rateLimitStates:  make(map[int64]*github_primary_ratelimit.RateLimitState),
		config:           config,
		secretProvider:   providerFunc,
		legacySecretName: legacySecretName,
		orgRegistry:      orgRegistry,
	}
	return manager, nil
}

// GetClient retrieves or creates a GitHub client for the given cacheKey and AppConfig,
// then enforces rate-limit gating before returning it.
//
// If an OrgRateLimitRegistry is configured (the normal path):
//  1. Check for a stall before acquiring the client.
//  2. If registry data is stale, refresh via GET /rate_limit (this endpoint is free).
//  3. Re-check for a stall after the refresh.
//
// If the credentials secret changed, the old cached client is evicted and a new one is created.
func (m *CachingGitHubClientFactory) GetClient(ctx context.Context, cacheKey string, app AppConfig) (GitHubClient, error) {
	secretName := app.CredentialsSecretName
	if secretName == "" {
		secretName = m.legacySecretName
	}
	log := logf.FromContext(ctx, "function", "GetClient")

	if c := m.getCachedClient(cacheKey, secretName); c != nil {
		return m.checkRateLimit(ctx, cacheKey, app.InstallationID, c)
	}

	// Create new client with write lock
	m.mu.Lock()
	defer m.mu.Unlock()

	// Double-check after acquiring write lock
	if info, exists := m.clients[cacheKey]; exists {
		if info.SecretName == secretName {
			return m.checkRateLimit(ctx, cacheKey, app.InstallationID, info.Client)
		}
		// Credentials secret changed – evict the stale client
		delete(m.clients, cacheKey)
		log.Info("Evicted stale GitHub client due to credential change", "cacheKey", cacheKey)
	}

	log.Info("Creating new GitHub client")

	ghClient, graphQLClient, err := m.createClients(ctx, app.InstallationID, secretName, cacheKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub client for key %s: %w", cacheKey, err)
	}

	// Keep the paired REST and GraphQL clients together in the cache.
	var clientToCache GitHubClient = &GitHubClientWrapper{
		client:         ghClient,
		graphQLClient:  graphQLClient,
		registry:       m.orgRegistry,
		orgLogin:       cacheKey,
		installationID: app.InstallationID,
	}
	if m.config.ResponseCacheTTL > 0 {
		clientToCache = NewCachingClient(clientToCache, m.config.ResponseCacheTTL)
	}

	m.clients[cacheKey] = &ClientInfo{
		Client:         clientToCache,
		InstallationID: app.InstallationID,
		CacheKey:       cacheKey,
		SecretName:     secretName,
		OrgLogin:       cacheKey,
	}

	log.Info("Successfully created and cached GitHub client", "installationID", app.InstallationID)
	return m.checkRateLimit(ctx, cacheKey, app.InstallationID, clientToCache)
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
		return nil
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

// getCachedClient returns an existing client without creating a new one, only if the cached
// client was created with the same credential secret.
func (m *CachingGitHubClientFactory) getCachedClient(cacheKey string, secretName string) GitHubClient {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if info, exists := m.clients[cacheKey]; exists && info.SecretName == secretName {
		return info.Client
	}

	return nil
}

// SetOrgRateLimitRegistry attaches a registry to an already-constructed factory.
// This allows the registry to be created after the factory (e.g., depending on a feature flag)
// and injected before the first client is created.
// It is not safe to call concurrently with GetClient.
func (m *CachingGitHubClientFactory) SetOrgRateLimitRegistry(registry *ratelimit.OrgRateLimitRegistry) {
	m.orgRegistry = registry
}

// createClients creates a new GitHub client with proper middleware setup.
// orgLogin is used to label the rate limit tracker transport so the registry
// can attribute response headers to the correct organization. The REST and
// GraphQL clients share the credentials and middleware.
func (m *CachingGitHubClientFactory) createClients(ctx context.Context, installationID int64, secretName string, orgLogin string) (*github.Client, *githubv4.Client, error) {
	log := logf.FromContext(ctx)
	log.Info("Creating GitHub clients with middleware stack")

	creds, ok := m.credentials[secretName]
	if !ok {
		// Fetch and parse the secret on first use
		secret, err := m.secretProvider(ctx, secretName)
		if err != nil {
			log.Error(err, "failed to get GitHub app credentials secret", "secretName", secretName)
			return nil, nil, err
		}
		if secret == nil {
			return nil, nil, errors.New("GitHub app credentials secret cannot be nil")
		}
		parsedCreds, err := parseCredentials(*secret)
		if err != nil {
			log.Error(err, "failed to prepare GitHub app credentials")
			return nil, nil, err
		}
		m.credentials[secretName] = parsedCreds
		creds = parsedCreds
	}

	// Build both API clients from the same credentials and organization identity.
	ghClient, graphQLClient, err := m.buildClientsWithMiddleware(installationID, creds, orgLogin)
	if err != nil {
		log.Error(err, "failed to create GitHub clients")
		return nil, nil, err
	}
	return ghClient, graphQLClient, nil
}

// buildClientsWithMiddleware creates REST and GraphQL clients on top of one shared core transport.
// Only the REST client adds retries and pagination.
func (m *CachingGitHubClientFactory) buildClientsWithMiddleware(appInstallationID int64, creds *AppCredentials, orgLogin string) (*github.Client, *githubv4.Client, error) {
	// Reuse one transport so both clients share authentication, metrics, and limiter state.
	core := m.buildCoreTransport(creds, appInstallationID, orgLogin)
	restClient, err := github.NewClient(
		github.WithHTTPClient(&http.Client{
			Transport: m.withRESTMiddleware(core),
			Timeout:   m.config.Timeout,
		}),
		github.WithDisableRateLimitCheck(),
	)
	if err != nil {
		return nil, nil, err
	}
	graphQLClient := githubv4.NewClient(&http.Client{
		Transport: graphQLCaptureTransport{inner: core},
		Timeout:   m.config.Timeout,
	})
	return restClient, graphQLClient, nil
}

// buildCoreTransport constructs the middleware shared by the REST and GraphQL clients:
// rate limiters, authentication, rate limit tracking and HTTP metrics.
// Primary rate limit state is shared per GitHub App Installation ID so all clients of the same installation share a quota bucket.
// If the factory has an OrgRateLimitRegistry, a tracker transport is inserted to record response headers.
func (m *CachingGitHubClientFactory) buildCoreTransport(creds *AppCredentials, appInstallationID int64, orgLogin string) http.RoundTripper {
	// Start with the base transport
	rt := http.DefaultTransport

	// Rate limiting (bottom layer) – share primary limit state between clients of the same App Installation.
	if state, exists := m.rateLimitStates[appInstallationID]; !exists {
		primary := github_ratelimit.NewPrimaryLimiter(rt)
		m.rateLimitStates[appInstallationID] = primary.GetState()
		rt = github_ratelimit.NewSecondaryLimiter(primary)
	} else {
		rt = github_ratelimit.New(rt, github_primary_ratelimit.WithSharedState(state))
	}

	// Authentication
	rt = AuthorizeGitHubAccess(rt, creds.AppID, appInstallationID, creds.PrivateKey, AuthOptions{Resilient: m.config.ResilientAuth})

	// Per-org rate limit header tracking (inserted above auth so it sees authenticated responses)
	if m.orgRegistry != nil {
		rt = newRateLimitTrackerTransport(rt, orgLogin, creds.AppID, m.orgRegistry)
	}

	// OpenTelemetry instrumentation below retry and pagination, so that every request attempt and page is measured
	// individually. The duration includes waiting in the secondary rate limiter below.
	return otelhttp.NewTransport(rt, otelhttp.WithMeterProvider(m.meterProvider()))
}

// withRESTMiddleware adds the layers that only apply to REST requests: retries on 5xx and pagination.
func (m *CachingGitHubClientFactory) withRESTMiddleware(rt http.RoundTripper) http.RoundTripper {
	// retry
	retryFn := rehttp.RetryAll(
		rehttp.RetryStatusInterval(500, 600), // 5xx server errors
		rehttp.RetryMaxRetries(5),
	)
	delayFn := rehttp.ExpJitterDelay(5*time.Second, 30*time.Second)
	rt = rehttp.NewTransport(rt, retryFn, delayFn)

	// Pagination handling
	rt = githubpagination.New(rt, githubpagination.WithPerPage(30))

	return rt
}

// meterProvider returns the provider for the HTTP client metrics, or a no-op provider if metrics are disabled.
func (m *CachingGitHubClientFactory) meterProvider() metric.MeterProvider {
	if !m.config.EnableMetrics || m.config.MeterProvider == nil {
		return noop.NewMeterProvider()
	}
	return m.config.MeterProvider
}

// parseCredentials sets the GitHub App credentials for the manager after parsing them from a Kubernetes secret containing them.
func parseCredentials(secret v1.Secret) (*AppCredentials, error) {
	appIDStr := string(secret.Data["app-id"])
	privateKeyData := string(secret.Data["private-key"])

	if appIDStr == "" || privateKeyData == "" {
		return nil, errors.New("GitHub App secret is missing required fields (app-id, app-installation-id, private-key)")
	}

	appID, err := parseAppID(appIDStr)
	if err != nil {
		return nil, fmt.Errorf("invalid app-id in secret: %w", err)
	}

	privateKey, err := parseGithubPrivateKey(privateKeyData)
	if err != nil {
		return nil, fmt.Errorf("invalid private-key in secret: %w", err)
	}
	return &AppCredentials{
		AppID:      appID,
		PrivateKey: privateKey,
	}, nil
}

// parseGithubPrivateKey safely parses an RSA private key from PEM format
func parseGithubPrivateKey(value string) (*rsa.PrivateKey, error) {
	if value == "" {
		return nil, errors.New("private key cannot be empty")
	}

	block, _ := pem.Decode([]byte(value))
	if block == nil {
		return nil, errors.New("failed to decode PEM block - invalid format")
	}

	if block.Type != "RSA PRIVATE KEY" {
		return nil, fmt.Errorf("expected RSA PRIVATE KEY, got %s", block.Type)
	}

	privateKey, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse RSA private key: %w", err)
	}

	// Validate key size for security
	if privateKey.Size() < 256 { // 2048 bits minimum
		return nil, errors.New("RSA private key too small, minimum 2048 bits required")
	}

	return privateKey, nil
}

// parseAppID safely parses an app ID from string
func parseAppID(value string) (int64, error) {
	if value == "" {
		return 0, errors.New("app ID cannot be empty")
	}

	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid app ID format - must be a number: %sw", err)
	}

	if id <= 0 {
		return 0, errors.New("app ID must be positive")
	}

	return id, nil
}
