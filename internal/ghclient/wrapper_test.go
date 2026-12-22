package ghclient

import (
	"context"
	"net/http"

	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("GetAllRepositoryTeams", func() {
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
		client := &GitHubClientWrapper{client: githubClient}

		teams, err := client.GetAllRepositoryTeams(context.Background(), "org", "repo")
		Expect(err).NotTo(HaveOccurred())
		Expect(requestedPath).To(Equal("/repos/org/repo/teams"))
		Expect(teams).To(HaveLen(2))
		Expect(teams[0].GetSlug()).To(Equal("platform"))
		Expect(teams[1].GetSlug()).To(Equal("legacy"))
	})
})
