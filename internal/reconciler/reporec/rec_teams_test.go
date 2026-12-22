package reporec

import (
	"context"
	"errors"

	"github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/reconciler"
	"github.com/Interhyp/git-hubby/test/mock/ghclientmock"
	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("ReconcileTeams", func() {
	var (
		ctx        context.Context
		mockClient *ghclientmock.MockGitHubClientWrapper
		k8sClient  client.Client
		rec        *GitHubRepoReconciler
		scheme     *runtime.Scheme
		repo       *v1alpha1.Repository

		desiredTeams    []v1alpha1.RepositoryTeamRole
		teamResources   []*v1alpha1.Team
		repositoryTeams []*github.Team
		teamRoleNames   map[string]string
		teamRoleLookups int
		teamRoleErr     error

		addCalls    []ghclientmock.TeamCall
		removeCalls []ghclientmock.TeamCall

		listRepoErr error
		addErr      error
		removeErr   error
		teamGetErr  error

		err error
	)

	BeforeEach(func() {
		ctx = context.Background()
		mockClient = ghclientmock.NewMockGitHubClientWrapper()

		scheme = runtime.NewScheme()
		schemeErr := v1alpha1.AddToScheme(scheme)
		Expect(schemeErr).NotTo(HaveOccurred())

		desiredTeams = []v1alpha1.RepositoryTeamRole{}
		teamResources = []*v1alpha1.Team{
			{
				Name: "platform-team", Namespace: "default",
				Spec: v1alpha1.TeamSpec{
					Name:             "platform-team",
					OrganizationRefs: []v1alpha1.OrganizationRef{{Name: "acme-corp"}},
				},
				Status: v1alpha1.TeamStatus{Slug: new("platform-team")},
			},
		}
		repositoryTeams = []*github.Team{}
		teamRoleNames = map[string]string{}
		teamRoleLookups = 0
		teamRoleErr = nil

		addCalls = []ghclientmock.TeamCall{}
		removeCalls = []ghclientmock.TeamCall{}

		listRepoErr = nil
		addErr = nil
		removeErr = nil
		teamGetErr = nil

		mockClient.GetAllRepositoryTeamsFunc = func(ctx context.Context, owner, repo string) ([]*github.Team, error) {
			return repositoryTeams, listRepoErr
		}

		mockClient.GetRepositoryTeamRoleNameFunc = func(ctx context.Context, org, slug, owner, repo string) (string, error) {
			teamRoleLookups++
			if teamRoleErr != nil {
				return "", teamRoleErr
			}
			if roleName, ok := teamRoleNames[slug]; ok {
				return roleName, nil
			}
			// Built-in roles report the same name as their legacy permission, so that is the fallback.
			for _, team := range repositoryTeams {
				if team.GetSlug() == slug {
					return team.GetPermission(), nil
				}
			}
			return "", nil
		}

		mockClient.AddRepositoryTeamFunc = func(ctx context.Context, org, slug, owner, repo, permission string) error {
			addCalls = append(addCalls, ghclientmock.TeamCall{Method: "AddRepositoryTeam", Org: org, Slug: slug, Owner: owner, Repo: repo, Permission: permission})
			return addErr
		}

		mockClient.RemoveTeamFromRepoFunc = func(ctx context.Context, org, slug, owner, repo string) error {
			removeCalls = append(removeCalls, ghclientmock.TeamCall{Method: "RemoveRepositoryTeam", Org: org, Slug: slug, Owner: owner, Repo: repo})
			return removeErr
		}
	})

	JustBeforeEach(func() {
		repo = &v1alpha1.Repository{
			Name:      "test-repo",
			Namespace: "default",
			Spec: v1alpha1.RepositorySpec{
				Name:            "test-repo",
				OrganizationRef: v1alpha1.OrganizationRef{Name: "acme-corp"},
				Teams:           desiredTeams,
			},
		}

		objs := []client.Object{repo}
		for _, team := range teamResources {
			objs = append(objs, team)
		}

		k8sClient = fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(repo).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == "missing-team-cr" && teamGetErr != nil {
						return teamGetErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).
			Build()

		rec = &GitHubRepoReconciler{
			GitHub: reconciler.GitHub[GitHubRepoIdentifier]{
				Client: mockClient,
				Resource: GitHubRepoIdentifier{
					Owner: "test-org",
					Name:  "test-repo",
				},
			},
			Kubernetes: reconciler.Kubernetes[*v1alpha1.Repository]{
				Client:   k8sClient,
				Resource: repo,
			},
		}

		err = rec.reconcileTeams(ctx)
	})

	Context("when desired state matches existing repository team roles", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "write",
			}}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
			}}
		})

		It("should not change team assignments", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(teamRoleLookups).To(Equal(0))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when repository team is missing", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "maintain",
			}}
		})

		It("should add team role", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Slug).To(Equal("platform-team"))
			Expect(addCalls[0].Permission).To(Equal("maintain"))
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when role differs", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "admin",
			}}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
			}}
		})

		It("should update team role without resolving the exact current role", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Permission).To(Equal("admin"))
			Expect(removeCalls).To(BeEmpty())
			Expect(teamRoleLookups).To(Equal(0))
		})
	})

	Context("when team has empty role in spec", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
			}}
		})

		It("should default to the read role mapped to pull", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Permission).To(Equal("pull"))
		})
	})

	Context("when a role name is specified", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "write",
			}}
		})

		It("should map the write role to the legacy push permission", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Permission).To(Equal("push"))
		})
	})

	Context("when a role name matches the legacy permission returned by GitHub", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "read",
			}}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("pull"),
			}}
		})

		It("should not update the team role", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(teamRoleLookups).To(Equal(0))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when a custom repository role is configured", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "Labeler",
			}}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
			}}
			teamRoleNames = map[string]string{"platform-team": "labeler"}
		})

		It("should match the custom role name case-insensitively", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(teamRoleLookups).To(Equal(1))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when a nested team has a parent with a higher permission", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "write",
			}}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
				Parent: &github.Team{
					Slug:       new("parent-team"),
					Permission: new("admin"),
				},
			}}
		})

		It("should use the direct list permission without an exact role lookup", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(teamRoleLookups).To(Equal(0))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when a nested team is configured with a custom repository role", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "Labeler",
			}}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
				Parent: &github.Team{
					Slug: new("parent-team"),
				},
			}}
		})

		It("should leave the nested team unchanged and report the error", func() {
			Expect(err).To(MatchError(ContainSubstring("nested")))
			Expect(err).To(MatchError(ContainSubstring("platform-team")))
			Expect(teamRoleLookups).To(Equal(0))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when the repository team list omits the team permission", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "write",
			}}
			repositoryTeams = []*github.Team{{
				Slug: new("platform-team"),
			}}
		})

		It("should leave the team unchanged and report the error", func() {
			Expect(err).To(MatchError(ContainSubstring("platform-team")))
			Expect(err).To(MatchError(ContainSubstring("left unchanged")))
			Expect(teamRoleLookups).To(Equal(0))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when the permission endpoint would not report a role name for a built-in role", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "write",
			}}
			repositoryTeams = []*github.Team{
				{Slug: new("platform-team"), Permission: new("push")},
				{Slug: new("security-team"), Permission: new("triage")},
			}
			teamRoleNames = map[string]string{"platform-team": ""}
		})

		It("should rely on the direct list permission and prune other teams", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(teamRoleLookups).To(Equal(0))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(HaveLen(1))
			Expect(removeCalls[0].Slug).To(Equal("security-team"))
		})
	})

	Context("when reading a custom role fails", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "Labeler",
			}}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
			}}
			teamRoleErr = errors.New("role lookup failed")
		})

		It("should leave the team unchanged and return the error", func() {
			Expect(teamRoleLookups).To(Equal(1))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
			Expect(err).To(MatchError(ContainSubstring("platform-team")))
		})
	})

	Context("when adding a custom repository role", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "Labeler",
			}}
		})

		It("should pass the custom role name through to the REST API", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Permission).To(Equal("Labeler"))
		})
	})

	Context("when repository has extra team assignments", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "write",
			}}
			repositoryTeams = []*github.Team{
				{Slug: new("platform-team"), Permission: new("push")},
				{Slug: new("security-team"), Permission: new("triage")},
			}
		})

		It("should remove teams not present in spec", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(HaveLen(1))
			Expect(removeCalls[0].Slug).To(Equal("security-team"))
		})
	})

	Context("when desired team is not found in organization", func() {
		BeforeEach(func() {
			teamResources = []*v1alpha1.Team{
				{
					Name: "does-not-exist", Namespace: "default",
					Spec: v1alpha1.TeamSpec{
						Name:             "does-not-exist",
						OrganizationRefs: []v1alpha1.OrganizationRef{{Name: "some-other-org"}},
					},
					Status: v1alpha1.TeamStatus{Slug: new("does-not-exist")},
				},
			}
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "does-not-exist"},
				Role:    "read",
			}}
			repositoryTeams = []*github.Team{{Slug: new("security-team"), Permission: new("triage")}}
		})

		It("should report the team outside the organization and keep existing assignments", func() {
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
			Expect(err).To(MatchError(ContainSubstring("does-not-exist does not reference organization acme-corp")))
		})
	})

	Context("when Team CR has not synced its slug to GitHub yet", func() {
		BeforeEach(func() {
			teamResources = []*v1alpha1.Team{
				{
					Name: "platform-team", Namespace: "default",
					Spec: v1alpha1.TeamSpec{
						Name:             "platform-team",
						OrganizationRefs: []v1alpha1.OrganizationRef{{Name: "acme-corp"}},
					},
				},
			}
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "read",
			}}
			repositoryTeams = []*github.Team{{Slug: new("security-team"), Permission: new("triage")}}
		})

		It("should report the unsynced team and keep existing assignments", func() {
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
			Expect(err).To(MatchError(ContainSubstring("platform-team has not been synced to GitHub yet")))
		})
	})

	Context("when referenced Team CRD does not exist", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "missing-team-cr"},
				Role:    "read",
			}}
		})

		It("should return an error", func() {
			Expect(err).To(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when one of several referenced Team CRDs does not exist", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{
				{
					TeamRef: v1alpha1.TeamRef{Name: "missing-team-cr"},
					Role:    "read",
				},
				{
					TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
					Role:    "write",
				},
			}
			repositoryTeams = []*github.Team{
				{Slug: new("security-team"), Permission: new("triage")},
			}
		})

		It("should reconcile the remaining teams without pruning existing assignments", func() {
			Expect(err).To(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Slug).To(Equal("platform-team"))
			Expect(addCalls[0].Permission).To(Equal("push"))
			Expect(removeCalls).To(BeEmpty())
		})

		Context("when fetching the Team fails temporarily", func() {
			BeforeEach(func() {
				teamGetErr = errors.New("temporary API failure")
			})

			It("should report the failure and preserve existing assignments", func() {
				Expect(err).To(MatchError(ContainSubstring("temporary API failure")))
				Expect(addCalls).To(HaveLen(1))
				Expect(removeCalls).To(BeEmpty())
			})
		})
	})

	Context("when teams is nil (not specified)", func() {
		BeforeEach(func() {
			desiredTeams = nil
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
			}}
		})

		It("should skip reconciliation and leave GitHub untouched", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when teams is an explicit empty list", func() {
		BeforeEach(func() {
			desiredTeams = []v1alpha1.RepositoryTeamRole{}
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("push"),
			}}
		})

		It("should remove all existing team roles", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(HaveLen(1))
			Expect(removeCalls[0].Slug).To(Equal("platform-team"))
		})
	})

	Context("when listing repository teams fails", func() {
		BeforeEach(func() {
			listRepoErr = errors.New("list repo teams failed")
		})

		It("should return the error", func() {
			Expect(err).To(MatchError("list repo teams failed"))
		})
	})

	Context("when adding team role fails", func() {
		BeforeEach(func() {
			addErr = errors.New("add team failed")
			desiredTeams = []v1alpha1.RepositoryTeamRole{{
				TeamRef: v1alpha1.TeamRef{Name: "platform-team"},
				Role:    "read",
			}}
		})

		It("should return the error", func() {
			Expect(err).To(MatchError("add team failed"))
		})
	})

	Context("when removing team role fails", func() {
		BeforeEach(func() {
			removeErr = errors.New("remove team failed")
			repositoryTeams = []*github.Team{{
				Slug:       new("platform-team"),
				Permission: new("pull"),
			}}
		})

		It("should return the error", func() {
			Expect(err).To(MatchError("remove team failed"))
		})
	})
})
