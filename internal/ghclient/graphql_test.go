package ghclient

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/gofri/go-github-pagination/githubpagination"
	"github.com/gofri/go-github-ratelimit/v2/github_ratelimit/github_secondary_ratelimit"
	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/shurcooL/githubv4"
)

// graphQLTestTransport lets tests simulate GitHub responses without network access.
type graphQLTestTransport func(*http.Request) (*http.Response, error)

// RoundTrip delegates requests to the test's configured handler.
func (t graphQLTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// The handler controls the response and any transport error for each test.
	return t(req)
}

// graphQLTestResponse builds an HTTP response suitable for githubv4 and middleware.
func graphQLTestResponse(req *http.Request, status int, body string) *http.Response {
	// Include the request and a readable body so HTTP error handling can inspect both.
	return &http.Response{
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

var _ = Describe("GitHub GraphQL client", func() {
	var (
		ctx       context.Context
		client    *GitHubClientWrapper
		handler   graphQLTestTransport
		transport http.RoundTripper
		registry  *ratelimit.OrgRateLimitRegistry
	)

	BeforeEach(func() {
		ctx = context.Background()
		// Fresh GraphQL data keeps the pre-request check from issuing a /rate_limit refresh.
		registry = ratelimit.NewOrgRateLimitRegistry(ratelimit.DefaultOrgRegistryConfig())
		registry.Update("org", ratelimit.CategoryGraphQL, 5000, 5000, time.Now().Add(time.Hour), 123)
		handler = func(req *http.Request) (*http.Response, error) {
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"octocat"}}}`), nil
		}
		transport = newRateLimitTrackerTransport(graphQLTestTransport(func(req *http.Request) (*http.Response, error) {
			return handler(req)
		}), "org", 123, registry)
		client = &GitHubClientWrapper{
			graphQLClient:  githubv4.NewClient(&http.Client{Transport: graphQLCaptureTransport{inner: transport}}),
			registry:       registry,
			orgLogin:       "org",
			installationID: 123,
		}
	})

	It("lists direct collaborator roles across GraphQL pages, ignoring inherited grants", func() {
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			Expect(body.Query).To(ContainSubstring("affiliation: DIRECT"))
			Expect(body.Query).To(ContainSubstring("permissionSources"))
			Expect(body.Variables).To(HaveKeyWithValue("owner", "org"))
			Expect(body.Variables).To(HaveKeyWithValue("repo", "repo"))
			if attempts == 1 {
				Expect(body.Variables).To(HaveKeyWithValue("cursor", BeNil()))
				return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":{"collaborators":{"edges":[
					{"node":{"login":"alice"},"permissionSources":[{"roleName":"admin","source":{"__typename":"Team"}},{"roleName":"Read","source":{"__typename":"Repository"}}]},
					{"node":{"login":"bob"},"permissionSources":[{"roleName":"Write","source":{"__typename":"Repository"}}]},
					{"node":{"login":"carol"},"permissionSources":[{"roleName":"triage","source":{"__typename":"Repository"}}]}
				],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}}`), nil
			}
			Expect(body.Variables).To(HaveKeyWithValue("cursor", "next"))
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":{"collaborators":{"edges":[
				{"node":{"login":"dave"},"permissionSources":[{"roleName":"maintain","source":{"__typename":"Repository"}}]},
				{"node":{"login":"eve"},"permissionSources":[{"roleName":"admin","source":{"__typename":"Repository"}}]},
				{"node":{"login":"frank"},"permissionSources":[{"roleName":"Custom role","source":{"__typename":"Repository"}}]}
			],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`), nil
		}

		users, err := client.GetAllRepositoryCollaborators(ctx, "org", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(attempts).To(Equal(2))
		Expect(users).To(HaveLen(6))
		for i, role := range []string{"pull", "push", "triage", "maintain", "admin", "Custom role"} {
			Expect(users[i].GetRoleName()).To(Equal(role))
		}
		Expect(users[0].GetLogin()).To(Equal("alice"))
	})

	DescribeTable("maps GitHub repository role names to REST permission values",
		func(roleName, expected string) {
			Expect(apiRoleName(roleName)).To(Equal(expected))
		},
		Entry("read", "Read", "pull"),
		Entry("write", "write", "push"),
		Entry("triage", "triage", "triage"),
		Entry("maintain", "Maintain", "maintain"),
		Entry("moderate", "moderate", "moderate"),
		Entry("admin", "Admin", "admin"),
		Entry("custom role", "Custom role", "Custom role"),
	)

	It("ignores the redundant Repository source that mirrors an Organization role", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":{"collaborators":{"edges":[
				{"node":{"login":"alice"},"permissionSources":[
					{"permission":"ADMIN","roleName":null,"source":{"__typename":"Organization"}},
					{"permission":"WRITE","roleName":"write","source":{"__typename":"Repository"}},
					{"permission":"ADMIN","roleName":"admin","source":{"__typename":"Repository"}}
				]},
				{"node":{"login":"bob"},"permissionSources":[
					{"permission":"ADMIN","roleName":null,"source":{"__typename":"Organization"}},
					{"permission":"ADMIN","roleName":"admin","source":{"__typename":"Repository"}},
					{"permission":"ADMIN","roleName":"admin","source":{"__typename":"Repository"}}
				]},
				{"node":{"login":"carol"},"permissionSources":[
					{"permission":"ADMIN","roleName":null,"source":{"__typename":"Organization"}},
					{"permission":"WRITE","roleName":"maintain","source":{"__typename":"Repository"}},
					{"permission":"ADMIN","roleName":"admin","source":{"__typename":"Repository"}}
				]},
				{"node":{"login":"dave"},"permissionSources":[
					{"permission":"READ","roleName":null,"source":{"__typename":"Organization"}},
					{"permission":"READ","roleName":"triage","source":{"__typename":"Repository"}}
				]}
			],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`), nil
		}

		users, err := client.GetAllRepositoryCollaborators(ctx, "org", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(users).To(HaveLen(4))
		for i, role := range []string{"push", "admin", "maintain", "triage"} {
			Expect(users[i].GetRoleName()).To(Equal(role))
		}
	})

	It("accepts an empty collaborator list", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":{"collaborators":{"edges":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`), nil
		}
		users, err := client.GetAllRepositoryCollaborators(ctx, "org", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(users).To(BeEmpty())
	})

	DescribeTable("marks collaborators without a determinable direct role as unresolved",
		func(unresolvedEdge string) {
			bob := `{"node":{"login":"bob"},"permissionSources":[{"roleName":"Write","source":{"__typename":"Repository"}}]}`
			handler = func(req *http.Request) (*http.Response, error) {
				return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":{"collaborators":{"edges":[`+unresolvedEdge+`,`+bob+`],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`), nil
			}
			users, err := client.GetAllRepositoryCollaborators(ctx, "org", "repo")
			Expect(err).NotTo(HaveOccurred())
			Expect(users).To(HaveLen(2))
			Expect(users[0].GetLogin()).To(Equal("alice"))
			Expect(users[0].RoleName).To(BeNil())
			Expect(users[1].GetLogin()).To(Equal("bob"))
			Expect(users[1].GetRoleName()).To(Equal("push"))
		},
		Entry("missing sources", `{"node":{"login":"alice"},"permissionSources":[]}`),
		Entry("inherited sources only", `{"node":{"login":"alice"},"permissionSources":[{"roleName":"admin","source":{"__typename":"Team"}}]}`),
		Entry("null role name", `{"node":{"login":"alice"},"permissionSources":[{"permission":"WRITE","roleName":null,"source":{"__typename":"Repository"}}]}`),
		Entry("ambiguous direct grants", `{"node":{"login":"alice"},"permissionSources":[{"roleName":"read","source":{"__typename":"Repository"}},{"roleName":"admin","source":{"__typename":"Repository"}}]}`),
		Entry("ambiguous direct grants with organization mirror", `{"node":{"login":"alice"},"permissionSources":[{"permission":"ADMIN","roleName":null,"source":{"__typename":"Organization"}},{"permission":"READ","roleName":"read","source":{"__typename":"Repository"}},{"permission":"WRITE","roleName":"write","source":{"__typename":"Repository"}},{"permission":"ADMIN","roleName":"admin","source":{"__typename":"Repository"}}]}`),
		Entry("organization source without role or permission", `{"node":{"login":"alice"},"permissionSources":[{"roleName":null,"source":{"__typename":"Organization"}},{"roleName":"write","source":{"__typename":"Repository"}}]}`),
	)

	DescribeTable("rejects malformed collaborator identities",
		func(edges, message string) {
			handler = func(req *http.Request) (*http.Response, error) {
				return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":{"collaborators":{"edges":`+edges+`,"pageInfo":{"hasNextPage":false,"endCursor":null}}}}}`), nil
			}
			users, err := client.GetAllRepositoryCollaborators(ctx, "org", "repo")
			Expect(err).To(MatchError(ContainSubstring(message)))
			Expect(users).To(BeNil())
		},
		Entry("missing login", `[{"node":{"login":""},"permissionSources":[]}]`, "has no login"),
		Entry("duplicate login", `[{"node":{"login":"alice"},"permissionSources":[{"roleName":"read","source":{"__typename":"Repository"}}]},{"node":{"login":"ALICE"},"permissionSources":[{"roleName":"read","source":{"__typename":"Repository"}}]}]`, "duplicate collaborator"),
	)

	DescribeTable("rejects unavailable collaborator pages",
		func(repository, message string) {
			handler = func(req *http.Request) (*http.Response, error) {
				return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":`+repository+`}}`), nil
			}
			users, err := client.GetAllRepositoryCollaborators(ctx, "org", "repo")
			Expect(err).To(MatchError(ContainSubstring(message)))
			Expect(users).To(BeNil())
		},
		Entry("repository", `null`, "unavailable"),
		Entry("collaborators", `{"collaborators":null}`, "unavailable"),
		Entry("edges", `{"collaborators":{"edges":null,"pageInfo":{"hasNextPage":false}}}`, "incomplete collaborator page"),
		Entry("page info", `{"collaborators":{"edges":[],"pageInfo":null}}`, "incomplete collaborator page"),
	)

	It("discards previously fetched collaborators when a later page fails", func() {
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return graphQLTestResponse(req, http.StatusOK, `{"data":{"repository":{"collaborators":{"edges":[{"node":{"login":"alice"},"permissionSources":[{"roleName":"read","source":{"__typename":"Repository"}}]}],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}}`), nil
			}
			return graphQLTestResponse(req, http.StatusOK, `{"data":null,"errors":[{"message":"access denied"}]}`), nil
		}
		users, err := client.GetAllRepositoryCollaborators(ctx, "org", "repo")
		Expect(err).To(MatchError(ContainSubstring("access denied")))
		Expect(users).To(BeNil())
		Expect(attempts).To(Equal(2))
	})

	It("executes typed githubv4 queries with variables", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			Expect(req.Method).To(Equal(http.MethodPost))
			Expect(req.URL.Path).To(Equal("/graphql"))
			Expect(req.Header.Get("Content-Type")).To(Equal("application/json"))
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			Expect(body.Query).To(ContainSubstring("organization(login: $login)"))
			Expect(body.Variables).To(Equal(map[string]any{"login": "example"}))
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"organization":{"name":"Example"}}}`), nil
		}
		var query struct {
			Organization struct{ Name string } `graphql:"organization(login: $login)"`
		}
		err := client.QueryGraphQL(ctx, &query, map[string]any{"login": githubv4.String("example")})
		Expect(err).NotTo(HaveOccurred())
		Expect(query.Organization.Name).To(Equal("Example"))
	})

	It("does not override pagination or secondary rate-limit handling for GraphQL requests", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			Expect(githubpagination.GetConfigOverrides(req.Context())).To(BeEmpty())
			Expect(github_secondary_ratelimit.GetConfigOverrides(req.Context())).To(BeEmpty())
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"octocat"}}}`), nil
		}
		var query struct{ Viewer struct{ Login string } }
		Expect(client.QueryGraphQL(ctx, &query, nil)).To(Succeed())
	})

	It("preserves caller-defined aliases in typed queries", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			var body struct{ Query string }
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			Expect(body.Query).To(ContainSubstring("myViewer: viewer"))
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"myViewer":{"login":"octocat"}}}`), nil
		}
		var query struct {
			Viewer struct{ Login string } `graphql:"myViewer: viewer"`
		}
		Expect(client.QueryGraphQL(ctx, &query, nil)).To(Succeed())
		Expect(query.Viewer.Login).To(Equal("octocat"))
	})

	It("preserves caller-defined inline fragments in typed queries", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			var body struct{ Query string }
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			Expect(body.Query).To(ContainSubstring("... on Organization"))
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"repositoryOwner":{"name":"Example"}}}`), nil
		}
		var query struct {
			RepositoryOwner struct {
				Organization struct{ Name string } `graphql:"... on Organization"`
			} `graphql:"repositoryOwner(login: $login)"`
		}
		Expect(client.QueryGraphQL(ctx, &query, map[string]any{"login": githubv4.String("example")})).To(Succeed())
		Expect(query.RepositoryOwner.Organization.Name).To(Equal("Example"))
	})

	It("executes typed mutations without changing caller variables", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			Expect(body.Query).To(HavePrefix("mutation"))
			Expect(body.Query).NotTo(ContainSubstring("rateLimit"))
			Expect(body.Variables).To(HaveKey("input"))
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"addStar":{"starrable":{"id":"node"}}}}`), nil
		}
		var mutation struct {
			AddStar struct {
				Starrable struct{ ID githubv4.ID }
			} `graphql:"addStar(input: $input)"`
		}
		variables := map[string]any{"extra": githubv4.String("value")}
		err := client.MutateGraphQL(ctx, &mutation, githubv4.AddStarInput{StarrableID: githubv4.ID("node")}, variables)
		Expect(err).NotTo(HaveOccurred())
		Expect(mutation.AddStar.Starrable.ID).To(Equal(githubv4.ID("node")))
		Expect(variables).NotTo(HaveKey("input"))
	})

	It("preserves partial data and all structured GraphQL errors", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"partial"}},"errors":[{"message":"denied","type":"FORBIDDEN","path":["viewer","login"],"locations":[{"line":2,"column":3}],"extensions":{"code":"DENIED"}},{"message":"not found"}]}`), nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var gqlErrors GraphQLErrors
		Expect(errors.As(err, &gqlErrors)).To(BeTrue())
		Expect(gqlErrors).To(HaveLen(2))
		Expect(gqlErrors[0].Type).To(Equal("FORBIDDEN"))
		Expect(gqlErrors[0].Path).To(Equal([]any{"viewer", "login"}))
		Expect(gqlErrors[0].Locations).To(Equal([]GraphQLLocation{{Line: 2, Column: 3}}))
		Expect(gqlErrors[0].Extensions).To(HaveKeyWithValue("code", "DENIED"))
		Expect(query.Viewer.Login).To(Equal("partial"))
	})

	It("returns GraphQL errors together with decoding errors", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":42}},"errors":[{"message":"partial failure"}]}`), nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var gqlErrors GraphQLErrors
		Expect(errors.As(err, &gqlErrors)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("partial failure"))
		Expect(err.Error()).To(ContainSubstring("cannot unmarshal"))
	})

	It("surfaces primary and secondary GraphQL rate limits and prevents repeat requests", func() {
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			resp := graphQLTestResponse(req, http.StatusOK, `{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`)
			resp.Header.Set("X-RateLimit-Remaining", "0")
			resp.Header.Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
			return resp, nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		var gqlErrors GraphQLErrors
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(errors.As(err, &gqlErrors)).To(BeTrue())
		Expect(rateErr.ResetTime).To(Equal(reset.Add(ratelimit.DefaultResetGracePeriod)))
		Expect(errors.As(client.QueryGraphQL(ctx, &query, nil), &rateErr)).To(BeTrue())
		Expect(attempts).To(Equal(1))
	})

	It("stalls GraphQL before sending a request when the registry is below its threshold", func() {
		registry.Update("org", ratelimit.CategoryGraphQL, 0, 5000, time.Now().Add(time.Hour), 123)
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"octocat"}}}`), nil
		}
		var query struct{ Viewer struct{ Login string } }
		var rateErr *RateLimitedError
		Expect(errors.As(client.QueryGraphQL(ctx, &query, nil), &rateErr)).To(BeTrue())
		Expect(attempts).To(BeZero())
	})

	It("shares GraphQL cooldowns between wrappers using the same registry", func() {
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			resp := graphQLTestResponse(req, http.StatusOK, `{"errors":[{"type":"RATE_LIMITED","message":"secondary rate limit"}]}`)
			resp.Header.Set("Retry-After", "90")
			return resp, nil
		}
		var query struct{ Viewer struct{ Login string } }
		Expect(client.QueryGraphQL(ctx, &query, nil)).To(HaveOccurred())
		other := &GitHubClientWrapper{
			graphQLClient: client.graphQLClient, registry: registry, orgLogin: "org", installationID: 123,
		}
		var rateErr *RateLimitedError
		Expect(errors.As(other.QueryGraphQL(ctx, &query, nil), &rateErr)).To(BeTrue())
		Expect(attempts).To(Equal(1))
	})

	It("does not let a GraphQL cooldown stall REST categories", func() {
		var query struct{ Viewer struct{ Login string } }
		handler = func(req *http.Request) (*http.Response, error) {
			resp := graphQLTestResponse(req, http.StatusOK, `{"errors":[{"type":"RATE_LIMITED","message":"secondary rate limit"}]}`)
			resp.Header.Set("Retry-After", "90")
			return resp, nil
		}
		Expect(client.QueryGraphQL(ctx, &query, nil)).To(HaveOccurred())
		stalled, delay := registry.ShouldStall("org", ratelimit.CategoryGraphQL)
		Expect(stalled).To(BeTrue())
		Expect(delay).To(BeNumerically("~", 90*time.Second+ratelimit.DefaultResetGracePeriod, 2*time.Second))
		stalled, _ = registry.ShouldStall("org", ratelimit.CategoryCore, ratelimit.CategorySearch, ratelimit.CategoryCodeSearch)
		Expect(stalled).To(BeFalse())
	})

	It("applies the registry grace period to a GraphQL primary-limit response", func() {
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		registry.Update("org", ratelimit.CategoryGraphQL, 200, 5000, reset, 123)
		handler = func(req *http.Request) (*http.Response, error) {
			resp := graphQLTestResponse(req, http.StatusOK, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`)
			resp.Header.Set("X-RateLimit-Resource", "graphql")
			resp.Header.Set("X-RateLimit-Remaining", "0")
			resp.Header.Set("X-RateLimit-Limit", "5000")
			resp.Header.Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
			return resp, nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(rateErr.ResetTime).To(BeTemporally("~", reset.Add(ratelimit.DefaultResetGracePeriod), time.Second))
		Expect(registry.GetCategoryState("org", ratelimit.CategoryGraphQL).Remaining).To(BeZero())
	})

	It("retains the latest cooldown from concurrent GraphQL responses", func() {
		started := make(chan struct{}, 2)
		release := make(chan struct{}, 2)
		defer close(release)
		var attempts atomic.Int32
		handler = func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			var body struct{ Variables map[string]any }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			delay, ok := body.Variables["delay"].(string)
			if !ok {
				return nil, errors.New("missing delay")
			}
			started <- struct{}{}
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			resp := graphQLTestResponse(req, http.StatusOK, `{"errors":[{"type":"RATE_LIMITED","message":"secondary rate limit"}]}`)
			resp.Header.Set("Retry-After", delay)
			return resp, nil
		}
		results := make(chan error, 2)
		for _, delay := range []githubv4.String{"30", "90"} {
			go func() {
				var query struct {
					Organization struct{ Name string } `graphql:"organization(login: $delay)"`
				}
				results <- client.QueryGraphQL(ctx, &query, map[string]any{"delay": delay})
			}()
		}
		Eventually(started, 5*time.Second).Should(Receive())
		Eventually(started, 5*time.Second).Should(Receive())
		release <- struct{}{}
		release <- struct{}{}
		for range 2 {
			var rateErr *RateLimitedError
			var err error
			Eventually(results, 5*time.Second).Should(Receive(&err))
			Expect(errors.As(err, &rateErr)).To(BeTrue())
		}
		var query struct{ Viewer struct{ Login string } }
		var rateErr *RateLimitedError
		thirdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		Expect(errors.As(client.QueryGraphQL(thirdCtx, &query, nil), &rateErr)).To(BeTrue())
		Expect(time.Until(rateErr.ResetTime)).To(BeNumerically("~", 90*time.Second+ratelimit.DefaultResetGracePeriod, 3*time.Second))
		Expect(attempts.Load()).To(Equal(int32(2)))
	})

	It("respects Retry-After on HTTP 403 GraphQL errors", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			resp := graphQLTestResponse(req, http.StatusForbidden, `{"errors":[{"type":"RATE_LIMITED","message":"secondary rate limit"}]}`)
			resp.Header.Set("Retry-After", "90")
			return resp, nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		var gqlErrors GraphQLErrors
		var httpErr *github.ErrorResponse
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(errors.As(err, &gqlErrors)).To(BeTrue())
		Expect(errors.As(err, &httpErr)).To(BeTrue())
		Expect(httpErr.Response.StatusCode).To(Equal(http.StatusForbidden))
		Expect(time.Until(rateErr.ResetTime)).To(BeNumerically("~", 90*time.Second+ratelimit.DefaultResetGracePeriod, time.Second))
	})

	It("uses the shared secondary limiter reset for REST-shaped rate-limit responses", func() {
		transport = newRateLimitTrackerTransport(
			newSecondaryRateLimitGuard(graphQLTestTransport(func(req *http.Request) (*http.Response, error) {
				return handler(req)
			}), "org", 123, registry),
			"org", 123, registry,
		)
		client.graphQLClient = githubv4.NewClient(&http.Client{Transport: graphQLCaptureTransport{inner: transport}})
		handler = func(req *http.Request) (*http.Response, error) {
			resp := graphQLTestResponse(req, http.StatusForbidden, `{"message":"You have exceeded a secondary rate limit","documentation_url":"https://docs.github.com/rest/overview/resources-in-the-rest-api#secondary-rate-limits"}`)
			resp.Header.Set("Retry-After", "90")
			return resp, nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(time.Until(rateErr.ResetTime)).To(BeNumerically("~", 90*time.Second+ratelimit.DefaultResetGracePeriod, time.Second))
	})

	It("respects Retry-After on HTTP 200 GraphQL errors", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			resp := graphQLTestResponse(req, http.StatusOK, `{"errors":[{"type":"RATE_LIMITED","message":"secondary rate limit"}]}`)
			resp.Header.Set("Retry-After", "90")
			return resp, nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(time.Until(rateErr.ResetTime)).To(BeNumerically("~", 90*time.Second+ratelimit.DefaultResetGracePeriod, time.Second))
	})

	It("uses X-RateLimit-Reset for secondary GraphQL limits without Retry-After", func() {
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		handler = func(req *http.Request) (*http.Response, error) {
			resp := graphQLTestResponse(req, http.StatusOK, `{"errors":[{"type":"RATE_LIMITED","message":"secondary rate limit"}]}`)
			resp.Header.Set("X-RateLimit-Remaining", "100")
			resp.Header.Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
			return resp, nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(rateErr.ResetTime).To(Equal(reset.Add(ratelimit.DefaultResetGracePeriod)))
	})

	It("uses a one-minute cooldown for secondary limits without retry or reset headers", func() {
		handler = func(req *http.Request) (*http.Response, error) {
			return graphQLTestResponse(req, http.StatusOK, `{"errors":[{"type":"RATE_LIMITED","message":"secondary rate limit"}]}`), nil
		}
		var query struct{ Viewer struct{ Login string } }
		err := client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(time.Until(rateErr.ResetTime)).To(BeNumerically("~", time.Minute+ratelimit.DefaultResetGracePeriod, time.Second))
	})

	It("refreshes stale GraphQL quota even when REST quota was recently updated", func() {
		cfg := ratelimit.DefaultOrgRegistryConfig()
		cfg.StalenessThreshold = 10 * time.Millisecond
		registry := ratelimit.NewOrgRateLimitRegistry(cfg)
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		registry.Update("org", ratelimit.CategoryGraphQL, 500, 5000, reset, 123)
		Eventually(func() bool { return registry.IsCategoryStale("org", ratelimit.CategoryGraphQL) }).Should(BeTrue())
		registry.Update("org", ratelimit.CategoryCore, 4000, 5000, reset, 123)
		rateCalls, graphQLCalls := 0, 0
		handler = func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/rate_limit" {
				rateCalls++
				body := fmt.Sprintf(`{"resources":{"graphql":{"remaining":50,"limit":5000,"reset":%d}}}`, reset.Unix())
				return graphQLTestResponse(req, http.StatusOK, body), nil
			}
			graphQLCalls++
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"octocat"}}}`), nil
		}
		httpClient := &http.Client{Transport: transport}
		restClient, err := github.NewClient(github.WithHTTPClient(httpClient), github.WithDisableRateLimitCheck())
		Expect(err).NotTo(HaveOccurred())
		client.client = restClient
		client.registry = registry
		var query struct{ Viewer struct{ Login string } }
		err = client.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(rateCalls).To(Equal(1))
		Expect(graphQLCalls).To(BeZero())
	})

	It("streams typed query results and checks the rate limit before the next page", func() {
		reset := time.Now().Add(time.Hour)
		registry.Update("org", ratelimit.CategoryGraphQL, 200, 5000, reset, 123)
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			var body struct{ Variables map[string]any }
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			Expect(body.Variables).To(HaveKeyWithValue("cursor", BeNil()))
			resp := graphQLTestResponse(req, http.StatusOK, `{"data":{"organization":{"repositories":{"nodes":[{"name":"first"}],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}}`)
			resp.Header.Set("X-RateLimit-Resource", "graphql")
			resp.Header.Set("X-RateLimit-Remaining", "50")
			resp.Header.Set("X-RateLimit-Limit", "5000")
			resp.Header.Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
			return resp, nil
		}
		type repo struct{ Name string }
		fetch := func(ctx context.Context, cursor *githubv4.String) (GraphQLPage[repo], error) {
			var query struct {
				Organization struct {
					Repositories struct {
						Nodes    []repo
						PageInfo struct {
							HasNextPage bool
							EndCursor   githubv4.String
						}
					} `graphql:"repositories(first: 100, after: $cursor)"`
				} `graphql:"organization(login: $login)"`
			}
			err := client.QueryGraphQL(ctx, &query, map[string]any{"login": githubv4.String("org"), "cursor": cursor})
			if err != nil {
				return GraphQLPage[repo]{}, err
			}
			page := query.Organization.Repositories
			return GraphQLPage[repo]{Items: page.Nodes, HasMore: page.PageInfo.HasNextPage, Cursor: page.PageInfo.EndCursor}, nil
		}
		var names []string
		var rateErr *RateLimitedError
		for item, err := range IterateGraphQL(ctx, nil, fetch) {
			if err != nil {
				Expect(errors.As(err, &rateErr)).To(BeTrue())
				break
			}
			names = append(names, item.Name)
		}
		Expect(names).To(Equal([]string{"first"}))
		Expect(rateErr).To(HaveOccurred())
		Expect(attempts).To(Equal(1))
	})

	It("streams successive githubv4 query pages using the returned cursor", func() {
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			var body struct {
				Query     string
				Variables map[string]any
			}
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			if attempts == 1 {
				Expect(body.Variables).To(HaveKeyWithValue("cursor", BeNil()))
				return graphQLTestResponse(req, http.StatusOK, `{"data":{"repositories":{"nodes":[{"name":"first"}],"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}`), nil
			}
			Expect(body.Variables).To(HaveKeyWithValue("cursor", "next"))
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"repositories":{"nodes":[{"name":"second"}],"pageInfo":{"hasNextPage":false,"endCursor":"last"}}}}`), nil
		}
		type repo struct{ Name string }
		fetch := func(ctx context.Context, cursor *githubv4.String) (GraphQLPage[repo], error) {
			var query struct {
				Repositories struct {
					Nodes    []repo
					PageInfo struct {
						HasNextPage bool
						EndCursor   githubv4.String
					}
				} `graphql:"repositories(first: 1, after: $cursor)"`
			}
			if err := client.QueryGraphQL(ctx, &query, map[string]any{"cursor": cursor}); err != nil {
				return GraphQLPage[repo]{}, err
			}
			page := query.Repositories
			return GraphQLPage[repo]{Items: page.Nodes, HasMore: page.PageInfo.HasNextPage, Cursor: page.PageInfo.EndCursor}, nil
		}
		var names []string
		for item, err := range IterateGraphQL(ctx, nil, fetch) {
			Expect(err).NotTo(HaveOccurred())
			names = append(names, item.Name)
		}
		Expect(names).To(Equal([]string{"first", "second"}))
		Expect(attempts).To(Equal(2))
	})

	It("rejects malformed responses and invalid inputs without panicking", func() {
		attempts := 0
		handler = func(req *http.Request) (*http.Response, error) {
			attempts++
			return graphQLTestResponse(req, http.StatusOK, `{}`), nil
		}
		var query struct{ Viewer struct{ Login string } }
		Expect(client.QueryGraphQL(ctx, &query, nil)).To(MatchError(ContainSubstring("no data or errors")))
		Expect(client.QueryGraphQL(ctx, nil, nil)).To(MatchError(ContainSubstring("non-nil pointer")))
		Expect(client.QueryGraphQL(ctx, query, nil)).To(MatchError(ContainSubstring("non-nil pointer")))
		Expect(client.QueryGraphQL(ctx, &query, map[string]any{"cursor": nil})).To(MatchError(ContainSubstring("typed nil")))
		Expect(client.MutateGraphQL(ctx, &query, nil, nil)).To(MatchError(ContainSubstring("input cannot be nil")))
		Expect(attempts).To(Equal(1))
	})

	It("propagates context cancellation", func() {
		handler = func(req *http.Request) (*http.Response, error) { return nil, req.Context().Err() }
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		var query struct{ Viewer struct{ Login string } }
		Expect(errors.Is(client.QueryGraphQL(canceled, &query, nil), context.Canceled)).To(BeTrue())
	})

	It("keeps response capture isolated across concurrent queries", func() {
		var wg sync.WaitGroup
		errorsFound := make(chan error, 20)
		for range 20 {
			wg.Go(func() {
				var query struct{ Viewer struct{ Login string } }
				if err := client.QueryGraphQL(ctx, &query, nil); err != nil {
					errorsFound <- err
				} else if query.Viewer.Login != "octocat" {
					errorsFound <- fmt.Errorf("unexpected login %q", query.Viewer.Login)
				}
			})
		}
		wg.Wait()
		close(errorsFound)
		for err := range errorsFound {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("shares the factory transport, tracks GraphQL quota and does not block REST clients", func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		graphQLCalls, tokenCalls, rateCalls := 0, 0, 0
		oldTransport := http.DefaultTransport
		http.DefaultTransport = graphQLTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/app/installations/456/access_tokens":
				tokenCalls++
				return graphQLTestResponse(req, http.StatusCreated, `{"token":"test-token","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`), nil
			case "/rate_limit":
				rateCalls++
				Expect(req.Header.Get("Authorization")).To(Equal("token test-token"))
				body := fmt.Sprintf(`{"resources":{"core":{"remaining":4000,"limit":5000,"reset":%d},"graphql":{"remaining":4000,"limit":5000,"reset":%d}}}`, reset.Unix(), reset.Unix())
				return graphQLTestResponse(req, http.StatusOK, body), nil
			case "/graphql":
				graphQLCalls++
				Expect(req.URL.RawQuery).To(BeEmpty())
				Expect(req.Header.Get("Authorization")).To(Equal("token test-token"))
				resp := graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"octocat"}}}`)
				resp.Header.Set("X-RateLimit-Resource", "graphql")
				resp.Header.Set("X-RateLimit-Remaining", "50")
				resp.Header.Set("X-RateLimit-Limit", "5000")
				resp.Header.Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
				return resp, nil
			default:
				return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
			}
		})
		DeferCleanup(func() { http.DefaultTransport = oldTransport })

		registry := ratelimit.NewOrgRateLimitRegistry(ratelimit.DefaultOrgRegistryConfig())
		cfg := DefaultClientConfig()
		cfg.ResilientAuth = true
		factory, err := NewGitHubCachingClientFactory(cfg, nil, "secret", registry)
		Expect(err).NotTo(HaveOccurred())
		factory.credentials["secret"] = &AppCredentials{AppID: 123, PrivateKey: key}
		app := AppConfig{InstallationID: 456}
		cached, err := factory.GetClient(ctx, "org", app)
		Expect(err).NotTo(HaveOccurred())
		var query struct{ Viewer struct{ Login string } }
		Expect(cached.QueryGraphQL(WithCache(ctx), &query, nil)).To(Succeed())
		Expect(query.Viewer.Login).To(Equal("octocat"))
		Expect(registry.GetCategoryState("org", ratelimit.CategoryGraphQL).Remaining).To(Equal(50))
		err = cached.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(rateErr.ResetTime).To(BeTemporally("~", reset.Add(ratelimit.DefaultResetGracePeriod), time.Second))
		again, err := factory.GetClient(ctx, "org", app)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(BeIdenticalTo(cached))
		Expect(graphQLCalls).To(Equal(1))
		Expect(rateCalls).To(Equal(1))
		Expect(tokenCalls).To(Equal(1))
	})

	It("refreshes stale GraphQL quota through the shared factory transport", func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		rateCalls, graphQLCalls, tokenCalls := 0, 0, 0
		oldTransport := http.DefaultTransport
		http.DefaultTransport = graphQLTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/app/installations/456/access_tokens":
				tokenCalls++
				return graphQLTestResponse(req, http.StatusCreated, `{"token":"test-token","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`), nil
			case "/rate_limit":
				rateCalls++
				remaining := 500
				if rateCalls > 1 {
					remaining = 50
				}
				body := fmt.Sprintf(`{"resources":{"core":{"remaining":4000,"limit":5000,"reset":%d},"graphql":{"remaining":%d,"limit":5000,"reset":%d}}}`, reset.Unix(), remaining, reset.Unix())
				return graphQLTestResponse(req, http.StatusOK, body), nil
			case "/graphql":
				graphQLCalls++
				return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"octocat"}}}`), nil
			default:
				return nil, fmt.Errorf("unexpected request %s", req.URL.Path)
			}
		})
		DeferCleanup(func() { http.DefaultTransport = oldTransport })
		registryConfig := ratelimit.DefaultOrgRegistryConfig()
		registryConfig.StalenessThreshold = 10 * time.Millisecond
		registry := ratelimit.NewOrgRateLimitRegistry(registryConfig)
		cfg := DefaultClientConfig()
		cfg.ResilientAuth = true
		factory, err := NewGitHubCachingClientFactory(cfg, nil, "secret", registry)
		Expect(err).NotTo(HaveOccurred())
		factory.credentials["secret"] = &AppCredentials{AppID: 123, PrivateKey: key}
		cached, err := factory.GetClient(ctx, "org", AppConfig{InstallationID: 456})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool { return registry.IsCategoryStale("org", ratelimit.CategoryGraphQL) }).Should(BeTrue())
		registry.Update("org", ratelimit.CategoryCore, 4000, 5000, reset, 123)

		var query struct{ Viewer struct{ Login string } }
		err = cached.QueryGraphQL(ctx, &query, nil)
		var rateErr *RateLimitedError
		Expect(errors.As(err, &rateErr)).To(BeTrue())
		Expect(rateCalls).To(Equal(2))
		Expect(graphQLCalls).To(BeZero())
		Expect(tokenCalls).To(Equal(1))
	})

	It("does not automatically replay mutations on 5xx", func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		attempts := 0
		oldTransport := http.DefaultTransport
		http.DefaultTransport = graphQLTestTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/access_tokens") {
				return graphQLTestResponse(req, http.StatusCreated, `{"token":"test-token","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`), nil
			}
			attempts++
			return graphQLTestResponse(req, http.StatusInternalServerError, `{"message":"server error"}`), nil
		})
		DeferCleanup(func() { http.DefaultTransport = oldTransport })
		factory, err := NewGitHubCachingClientFactory(DefaultClientConfig(), nil, "secret", nil)
		Expect(err).NotTo(HaveOccurred())
		factory.credentials["secret"] = &AppCredentials{AppID: 123, PrivateKey: key}
		cached, err := factory.GetClient(ctx, "org", AppConfig{InstallationID: 456})
		Expect(err).NotTo(HaveOccurred())
		var mutation struct {
			AddStar struct{ ClientMutationID string } `graphql:"addStar(input: $input)"`
		}
		Expect(cached.MutateGraphQL(ctx, &mutation, githubv4.AddStarInput{StarrableID: githubv4.ID("node")}, nil)).To(HaveOccurred())
		Expect(attempts).To(Equal(1))
	})

	It("refreshes rejected credentials and safely replays a GraphQL request", func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		tokenCalls, graphQLCalls := 0, 0
		oldTransport := http.DefaultTransport
		http.DefaultTransport = graphQLTestTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/access_tokens") {
				tokenCalls++
				return graphQLTestResponse(req, http.StatusCreated, fmt.Sprintf(`{"token":"token-%d","expires_at":%q}`, tokenCalls, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))), nil
			}
			graphQLCalls++
			if graphQLCalls == 1 {
				Expect(req.Header.Get("Authorization")).To(Equal("token token-1"))
				return graphQLTestResponse(req, http.StatusUnauthorized, `{"message":"bad credentials"}`), nil
			}
			Expect(req.Header.Get("Authorization")).To(Equal("token token-2"))
			var body struct{ Query string }
			Expect(json.NewDecoder(req.Body).Decode(&body)).To(Succeed())
			Expect(body.Query).To(ContainSubstring("viewer"))
			return graphQLTestResponse(req, http.StatusOK, `{"data":{"viewer":{"login":"octocat"}}}`), nil
		})
		DeferCleanup(func() { http.DefaultTransport = oldTransport })
		cfg := DefaultClientConfig()
		cfg.ResilientAuth = true
		factory, err := NewGitHubCachingClientFactory(cfg, nil, "secret", nil)
		Expect(err).NotTo(HaveOccurred())
		factory.credentials["secret"] = &AppCredentials{AppID: 123, PrivateKey: key}
		cached, err := factory.GetClient(ctx, "org", AppConfig{InstallationID: 456})
		Expect(err).NotTo(HaveOccurred())
		var query struct{ Viewer struct{ Login string } }
		Expect(cached.QueryGraphQL(ctx, &query, nil)).To(Succeed())
		Expect(query.Viewer.Login).To(Equal("octocat"))
		Expect(tokenCalls).To(Equal(2))
		Expect(graphQLCalls).To(Equal(2))
	})
})

var _ = Describe("GraphQL streaming pagination", func() {
	It("fetches typed pages lazily and stops immediately when the caller breaks", func() {
		calls := 0
		fetch := func(_ context.Context, cursor *githubv4.String) (GraphQLPage[int], error) {
			calls++
			if calls == 1 {
				Expect(cursor).To(BeNil())
			} else {
				Expect(*cursor).To(Equal(githubv4.String("page-1")))
			}
			items := make([]int, 100)
			for i := range items {
				items[i] = (calls-1)*100 + i
			}
			return GraphQLPage[int]{Items: items, Cursor: githubv4.String(fmt.Sprintf("page-%d", calls)), HasMore: true}, nil
		}
		sequence := IterateGraphQL(context.Background(), nil, fetch)
		Expect(calls).To(BeZero())
		var items []int
		for item, err := range sequence {
			Expect(err).NotTo(HaveOccurred())
			items = append(items, item)
			if len(items) == 150 {
				break
			}
		}
		Expect(items).To(HaveLen(150))
		Expect(items[0]).To(Equal(0))
		Expect(items[149]).To(Equal(149))
		Expect(calls).To(Equal(2))
	})

	It("uses a supplied starting cursor without mutating it", func() {
		initial := githubv4.String("start")
		fetch := func(_ context.Context, cursor *githubv4.String) (GraphQLPage[string], error) {
			Expect(*cursor).To(Equal(initial))
			*cursor = "changed"
			return GraphQLPage[string]{Items: []string{"item"}}, nil
		}
		var items []string
		for item, err := range IterateGraphQL(context.Background(), &initial, fetch) {
			Expect(err).NotTo(HaveOccurred())
			items = append(items, item)
		}
		Expect(items).To(Equal([]string{"item"}))
		Expect(initial).To(Equal(githubv4.String("start")))
	})

	It("returns a fetch error once after previously yielded items", func() {
		expected := errors.New("page failed")
		calls := 0
		fetch := func(_ context.Context, _ *githubv4.String) (GraphQLPage[int], error) {
			calls++
			if calls == 1 {
				return GraphQLPage[int]{Items: []int{1}, Cursor: "next", HasMore: true}, nil
			}
			return GraphQLPage[int]{}, expected
		}
		var items []int
		var got error
		errorCount := 0
		for item, err := range IterateGraphQL(context.Background(), nil, fetch) {
			if err != nil {
				got = err
				errorCount++
				continue
			}
			items = append(items, item)
		}
		Expect(items).To(Equal([]int{1}))
		Expect(got).To(BeIdenticalTo(expected))
		Expect(errorCount).To(Equal(1))
		Expect(calls).To(Equal(2))
	})

	It("detects cursor cycles across multiple pages", func() {
		cursors := []githubv4.String{"a", "b", "a"}
		calls := 0
		fetch := func(_ context.Context, _ *githubv4.String) (GraphQLPage[int], error) {
			cursor := cursors[calls]
			calls++
			return GraphQLPage[int]{Items: []int{calls}, Cursor: cursor, HasMore: true}, nil
		}
		var items []int
		var got error
		for item, err := range IterateGraphQL(context.Background(), nil, fetch) {
			if err != nil {
				got = err
				break
			}
			items = append(items, item)
		}
		Expect(items).To(Equal([]int{1, 2}))
		Expect(got).To(MatchError(ContainSubstring("repeated cursor")))
		Expect(calls).To(Equal(3))
	})

	It("rejects missing and repeated cursors instead of looping", func() {
		for _, cursor := range []githubv4.String{"", "start"} {
			initial := githubv4.String("start")
			calls := 0
			fetch := func(_ context.Context, _ *githubv4.String) (GraphQLPage[int], error) {
				calls++
				return GraphQLPage[int]{Items: []int{1}, Cursor: cursor, HasMore: true}, nil
			}
			var got error
			for _, err := range IterateGraphQL(context.Background(), &initial, fetch) {
				got = err
			}
			Expect(got).To(HaveOccurred())
			Expect(calls).To(Equal(1))
		}
	})

	It("yields cancellation without fetching another page", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		fetch := func(_ context.Context, _ *githubv4.String) (GraphQLPage[int], error) {
			calls++
			return GraphQLPage[int]{Items: []int{1}, Cursor: "next", HasMore: true}, nil
		}
		var got error
		for _, err := range IterateGraphQL(ctx, nil, fetch) {
			if err == nil {
				cancel()
			} else {
				got = err
			}
		}
		Expect(errors.Is(got, context.Canceled)).To(BeTrue())
		Expect(calls).To(Equal(1))
	})
})
