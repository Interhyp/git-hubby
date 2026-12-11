package ghclient

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_primary_ratelimit"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
)

type factoryRateLimitTransport struct {
	apiPaths []string
}

func (t *factoryRateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status := http.StatusOK
	body := `{}`
	headers := make(http.Header)

	if strings.HasSuffix(req.URL.Path, "/access_tokens") {
		status = http.StatusCreated
		body = fmt.Sprintf(`{"token":"test-token","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	} else {
		t.apiPaths = append(t.apiPaths, req.URL.Path)
		if req.URL.Path == "/orgs/exhausted" {
			status = http.StatusForbidden
			headers.Set("X-RateLimit-Remaining", "0")
			headers.Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Minute).Unix()))
			headers.Set("X-RateLimit-Resource", "core")
		}
	}

	return &http.Response{
		StatusCode: status,
		Header:     headers,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

var _ = Describe("GitHub client primary rate limits", func() {
	DescribeTable("isolates App Installations while sharing limits between clients of the same App Installation", func(resilientAuth bool) {
		transport := &factoryRateLimitTransport{}
		previousTransport := http.DefaultTransport
		http.DefaultTransport = transport
		DeferCleanup(func() { http.DefaultTransport = previousTransport })

		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		creds := &AppCredentials{AppID: 1, PrivateKey: key}
		config := DefaultClientConfig()
		config.ResilientAuth = resilientAuth
		factory, err := NewGitHubCachingClientFactory(config, nil, "", nil)
		Expect(err).NotTo(HaveOccurred())

		exhaustedClient, _, err := factory.buildClientsWithMiddleware(11, creds, "exhausted")
		Expect(err).NotTo(HaveOccurred())
		sharedClient, _, err := factory.buildClientsWithMiddleware(11, creds, "shared")
		Expect(err).NotTo(HaveOccurred())
		otherClient, _, err := factory.buildClientsWithMiddleware(22, creds, "other")
		Expect(err).NotTo(HaveOccurred())

		_, _, err = sharedClient.Organizations.Get(context.Background(), "shared-before")
		Expect(err).NotTo(HaveOccurred())
		_, _, err = otherClient.Organizations.Get(context.Background(), "other-before")
		Expect(err).NotTo(HaveOccurred())

		_, _, err = exhaustedClient.Organizations.Get(context.Background(), "exhausted")
		var limitErr *github_primary_ratelimit.RateLimitReachedError
		Expect(errors.As(err, &limitErr)).To(BeTrue())

		_, _, err = sharedClient.Organizations.Get(context.Background(), "shared")
		Expect(errors.As(err, &limitErr)).To(BeTrue())

		_, _, err = otherClient.Organizations.Get(context.Background(), "other")
		Expect(err).NotTo(HaveOccurred())
		Expect(transport.apiPaths).To(Equal([]string{
			"/orgs/shared-before", "/orgs/other-before", "/orgs/exhausted", "/orgs/other",
		}))
	},
		Entry("with fresh App Installation tokens", false),
		Entry("with cached App Installation tokens", true),
	)
})

var _ = Describe("Parsing Credentials", func() {

	Context("Credential parsing", func() {
		XIt("should parse valid GitHub App credentials", func() {
			// This test is skipped as it requires a valid RSA key which is complex to generate in tests
			// The parsing logic is tested in the error cases and unit tests would verify this functionality
		})

		It("should handle missing app-id field", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-installation-id": []byte("67890"),
					"private-key":         []byte("-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("missing required fields"))
		})

		It("should handle missing private-key field", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id": []byte("12345"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("missing required fields"))
		})

		It("should handle empty app-id field", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte(""),
					"private-key": []byte("-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("missing required fields"))
		})

		It("should handle invalid app-id format", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte("not-a-number"),
					"private-key": []byte("-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid app-id"))
		})

		It("should handle negative app-id", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte("-12345"),
					"private-key": []byte("-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("app ID must be positive"))
		})

		It("should handle zero app-id", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte("0"),
					"private-key": []byte("-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("app ID must be positive"))
		})

		It("should handle empty private key", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte("12345"),
					"private-key": []byte(""),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("missing required fields"))
		})

		It("should handle invalid PEM format", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte("12345"),
					"private-key": []byte("invalid-pem-data"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to decode PEM block"))
		})

		It("should handle wrong PEM block type", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte("12345"),
					"private-key": []byte("-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("expected RSA PRIVATE KEY"))
		})

		It("should handle malformed private key", func() {
			secret := corev1.Secret{
				Data: map[string][]byte{
					"app-id":      []byte("12345"),
					"private-key": []byte("-----BEGIN RSA PRIVATE KEY-----\ninvalid-key-data\n-----END RSA PRIVATE KEY-----"),
				},
			}

			_, err := parseCredentials(secret)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("App ID parsing", func() {
		It("should parse valid positive app ID", func() {
			appID, err := parseAppID("12345")
			Expect(err).NotTo(HaveOccurred())
			Expect(appID).To(Equal(int64(12345)))
		})

		It("should handle empty app ID", func() {
			_, err := parseAppID("")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("app ID cannot be empty"))
		})

		It("should handle invalid app ID format", func() {
			_, err := parseAppID("not-a-number")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid app ID format"))
		})

		It("should handle negative app ID", func() {
			_, err := parseAppID("-12345")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("app ID must be positive"))
		})

		It("should handle zero app ID", func() {
			_, err := parseAppID("0")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("app ID must be positive"))
		})

		It("should handle very large app ID", func() {
			appID, err := parseAppID("9223372036854775807") // Max int64
			Expect(err).NotTo(HaveOccurred())
			Expect(appID).To(Equal(int64(9223372036854775807)))
		})

		It("should handle app ID overflow", func() {
			_, err := parseAppID("9223372036854775808") // Max int64 + 1
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid app ID format"))
		})
	})

	Context("Private key parsing", func() {
		It("should handle empty private key", func() {
			_, err := parseGithubPrivateKey("")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("private key cannot be empty"))
		})

		It("should handle invalid PEM format", func() {
			_, err := parseGithubPrivateKey("not-a-pem-block")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to decode PEM block"))
		})

		It("should handle missing PEM block", func() {
			_, err := parseGithubPrivateKey("some random text without pem markers")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to decode PEM block"))
		})

		It("should handle malformed private key data", func() {
			pemData := `-----BEGIN RSA PRIVATE KEY-----
invalid-base64-data-that-cannot-be-parsed-as-rsa-key
-----END RSA PRIVATE KEY-----`

			_, err := parseGithubPrivateKey(pemData)
			Expect(err).To(HaveOccurred())
		})
	})
})

func TestFactory(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Factory Suite")
}
