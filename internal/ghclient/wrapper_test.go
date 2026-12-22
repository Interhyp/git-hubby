package ghclient

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Interhyp/git-hubby/internal/ratelimit"
	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/shurcooL/githubv4"
)

var _ = Describe("GitHubClientWrapper", func() {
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

	It("returns only teams with a direct grant on the repository", func() {
		var requestedPath string
		githubClient, err := github.NewClient(
			github.WithHTTPClient(&http.Client{
				Transport: graphQLTestTransport(func(req *http.Request) (*http.Response, error) {
					requestedPath = req.URL.Path
					return graphQLTestResponse(req, http.StatusOK, `[
						{"slug":"platform","permission":"push","access_source":"direct"},
						{"slug":"legacy","permission":"pull"},
						{"slug":"org-admins","permission":"admin","access_source":"organization"},
						{"slug":"enterprise-team","permission":"pull","access_source":"enterprise"}
					]`), nil
				}),
			}),
			github.WithDisableRateLimitCheck(),
		)
		Expect(err).NotTo(HaveOccurred())
		restClient := &GitHubClientWrapper{client: githubClient}

		teams, err := restClient.GetAllRepositoryTeams(ctx, "org", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(requestedPath).To(Equal("/repos/org/repo/teams"))
		Expect(teams).To(HaveLen(2))
		Expect(teams[0].GetSlug()).To(Equal("platform"))
		Expect(teams[1].GetSlug()).To(Equal("legacy"))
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
})
