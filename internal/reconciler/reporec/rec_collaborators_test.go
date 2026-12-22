package reporec

import (
	"context"
	"errors"

	"github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/config"
	"github.com/Interhyp/git-hubby/internal/reconciler"
	"github.com/Interhyp/git-hubby/test/mock/ghclientmock"
	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("ReconcileCollaborators", func() {
	var (
		ctx        context.Context
		mockClient *ghclientmock.MockGitHubClientWrapper
		k8sClient  client.Client
		rec        *GitHubRepoReconciler
		scheme     *runtime.Scheme
		repo       *v1alpha1.Repository
		org        *v1alpha1.Organization

		desiredCollaborators  []v1alpha1.RepositoryCollaboratorRole
		existingCollaborators []*github.User
		orgMembers            []*github.User
		memberSuffix          string

		addCalls    []ghclientmock.CollaboratorCall
		removeCalls []ghclientmock.CollaboratorCall

		listErr        error
		listMembersErr error
		listMembers    int
		addErr         error
		removeErr      error

		err error
	)

	BeforeEach(func() {
		ctx = context.Background()
		mockClient = ghclientmock.NewMockGitHubClientWrapper()
		org = nil
		memberSuffix = ""

		scheme = runtime.NewScheme()
		schemeErr := v1alpha1.AddToScheme(scheme)
		Expect(schemeErr).NotTo(HaveOccurred())

		desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{}
		existingCollaborators = []*github.User{}
		orgMembers = []*github.User{}
		addCalls = []ghclientmock.CollaboratorCall{}
		removeCalls = []ghclientmock.CollaboratorCall{}
		listErr = nil
		listMembersErr = nil
		listMembers = 0
		addErr = nil
		removeErr = nil

		mockClient.GetAllRepositoryCollaboratorsFunc = func(ctx context.Context, owner, repo string) ([]*github.User, error) {
			return existingCollaborators, listErr
		}
		mockClient.ListMembersFunc = func(ctx context.Context, org string) ([]*github.User, error) {
			listMembers++
			return orgMembers, listMembersErr
		}
		mockClient.AddRepositoryCollaboratorFunc = func(ctx context.Context, owner, repo, username, permission string) error {
			addCalls = append(addCalls, ghclientmock.CollaboratorCall{Method: "AddRepositoryCollaborator", Owner: owner, Repo: repo, Username: username, Permission: permission})
			return addErr
		}
		mockClient.RemoveRepositoryCollaboratorFunc = func(ctx context.Context, owner, repo, username string) error {
			removeCalls = append(removeCalls, ghclientmock.CollaboratorCall{Method: "RemoveRepositoryCollaborator", Owner: owner, Repo: repo, Username: username})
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
				Collaborators:   desiredCollaborators,
			},
		}

		if org == nil {
			org = &v1alpha1.Organization{
				Name:      "acme-corp",
				Namespace: "default",
				Spec: v1alpha1.OrganizationSpec{
					Name:                       "acme-corp",
					AllowExternalCollaborators: true,
				},
			}
		}

		k8sClient = fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(repo, org).
			WithStatusSubresource(repo).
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
			MemberSuffix: memberSuffix,
		}

		err = rec.reconcileCollaborators(ctx)
	})

	Context("when desired collaborators match current collaborators", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "write",
			}}
			existingCollaborators = []*github.User{{
				Login:    new("alice"),
				RoleName: new("push"),
			}}
		})

		It("should not call add or remove", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when the desired username differs from GitHub login casing", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "Alice",
				Role:     "write",
			}}
			existingCollaborators = []*github.User{{
				Login:    new("alice"),
				RoleName: new("push"),
			}}
		})

		It("should match the existing collaborator without adding or removing access", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when collaborator is missing", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "maintain",
			}}
			orgMembers = []*github.User{{Login: new("alice")}}
		})

		It("should add collaborator with requested role", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice"))
			Expect(addCalls[0].Permission).To(Equal("maintain"))
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when the organization has a member suffix", func() {
		BeforeEach(func() {
			org = &v1alpha1.Organization{
				Name:      "acme-corp",
				Namespace: "default",
				Spec: v1alpha1.OrganizationSpec{
					Name:                       "acme-corp",
					MemberSuffix:               "_memberSuffix",
					AllowExternalCollaborators: true,
				},
			}
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "write",
			}}
			orgMembers = []*github.User{{Login: new("alice_memberSuffix")}}
		})

		It("should append the organization suffix before reconciling the collaborator", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice_membersuffix"))
			Expect(addCalls[0].Permission).To(Equal("push"))
		})
	})

	Context("when the environment and organization suffixes are both set", func() {
		BeforeEach(func() {
			GinkgoT().Setenv("WATCH_NAMESPACE", "default")
			GinkgoT().Setenv("APP_CREDENTIALS_SECRET_NAMESPACE", "default")
			GinkgoT().Setenv("GITHUB_MEMBER_SUFFIX", "_globalMemberSuffix")
			parsedConfig, parseErr := config.Parse()
			Expect(parseErr).NotTo(HaveOccurred())

			org = &v1alpha1.Organization{
				Name:      "acme-corp",
				Namespace: "default",
				Spec: v1alpha1.OrganizationSpec{
					Name:                       "acme-corp",
					MemberSuffix:               "_memberSuffix",
					AllowExternalCollaborators: true,
				},
			}
			memberSuffix = parsedConfig.GitHubMemberSuffix
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "write",
			}}
			orgMembers = []*github.User{{Login: new("alice_globalMemberSuffix")}}
		})

		It("should prefer the global member suffix", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice_globalmembersuffix"))
		})
	})

	Context("when the organization does not allow external collaborators", func() {
		BeforeEach(func() {
			org = &v1alpha1.Organization{
				Name:      "acme-corp",
				Namespace: "default",
				Spec:      v1alpha1.OrganizationSpec{Name: "acme-corp"},
			}
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "write",
			}}
		})

		It("should skip adding an external collaborator", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
			Expect(listMembers).To(Equal(1))
		})

		Context("when no collaborator changes are needed", func() {
			BeforeEach(func() {
				desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
					Username: "alice",
					Role:     "write",
				}}
				existingCollaborators = []*github.User{
					{Login: new("alice"), RoleName: new("push")},
					{Login: new("bob"), RoleName: new("pull")},
				}
				listMembersErr = errors.New("list members failed")
			})

			It("should not list organization members and should still remove extra collaborators", func() {
				Expect(err).NotTo(HaveOccurred())
				Expect(listMembers).To(Equal(0))
				Expect(addCalls).To(BeEmpty())
				Expect(removeCalls).To(HaveLen(1))
				Expect(removeCalls[0].Username).To(Equal("bob"))
			})
		})

		Context("when listing organization members fails while a change is needed", func() {
			BeforeEach(func() {
				listMembersErr = errors.New("list members failed")
			})

			It("should return the error without adding the collaborator", func() {
				Expect(err).To(MatchError("list members failed"))
				Expect(listMembers).To(Equal(1))
				Expect(addCalls).To(BeEmpty())
			})
		})
	})

	Context("when a collaborator belongs to the organization but external collaborators are disabled", func() {
		BeforeEach(func() {
			org = &v1alpha1.Organization{
				Name:      "acme-corp",
				Namespace: "default",
				Spec:      v1alpha1.OrganizationSpec{Name: "acme-corp"},
			}
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "maintain",
			}}
			orgMembers = []*github.User{{Login: new("alice")}}
		})

		It("should add the organization member", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice"))
			Expect(addCalls[0].Permission).To(Equal("maintain"))
		})
	})

	Context("when an organization member's login casing differs from the desired username", func() {
		BeforeEach(func() {
			org = &v1alpha1.Organization{
				Name:      "acme-corp",
				Namespace: "default",
				Spec:      v1alpha1.OrganizationSpec{Name: "acme-corp"},
			}
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "Alice",
				Role:     "maintain",
			}}
			orgMembers = []*github.User{{Login: new("alice")}}
		})

		It("should reconcile the organization member using a normalized login", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice"))
			Expect(addCalls[0].Permission).To(Equal("maintain"))
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when collaborator is external to the organization", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "maintain",
			}}
			orgMembers = []*github.User{{Login: new("bob")}}
		})

		It("should add the external collaborator", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice"))
			Expect(addCalls[0].Permission).To(Equal("maintain"))
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when role differs", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "admin",
			}}
			existingCollaborators = []*github.User{{
				Login:    new("alice"),
				RoleName: new("push"),
			}}
		})

		It("should update collaborator role", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice"))
			Expect(addCalls[0].Permission).To(Equal("admin"))
		})
	})

	Context("when role is omitted", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
			}}
		})

		It("should default to the read role mapped to pull", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("alice"))
			Expect(addCalls[0].Permission).To(Equal("pull"))
		})
	})

	Context("when roles are specified", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{
				{Username: "alice", Role: "read"},
				{Username: "bob", Role: "write"},
			}
			orgMembers = []*github.User{{Login: new("alice")}, {Login: new("bob")}}
		})

		It("should map built-in role names to legacy REST permissions", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(2))
			Expect(addCalls[0].Permission).To(Equal("pull"))
			Expect(addCalls[1].Permission).To(Equal("push"))
		})
	})

	Context("when role names match legacy permissions returned by GitHub", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{
				{Username: "alice", Role: "read"},
				{Username: "bob", Role: "write"},
			}
			existingCollaborators = []*github.User{
				{Login: new("alice"), RoleName: new("pull")},
				{Login: new("bob"), RoleName: new("push")},
			}
		})

		It("should not update collaborators", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when a custom repository role is configured", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "Labeler",
			}}
			existingCollaborators = []*github.User{{
				Login:    new("alice"),
				RoleName: new("labeler"),
			}}
		})

		It("should match the custom role name case-insensitively", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when adding a custom repository role", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "Labeler",
			}}
			orgMembers = []*github.User{{Login: new("alice")}}
		})

		It("should pass the custom role name through to the REST API", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Permission).To(Equal("Labeler"))
		})
	})

	Context("when repository has extra collaborators", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "write",
			}}
			existingCollaborators = []*github.User{
				{Login: new("alice"), RoleName: new("push")},
				{Login: new("Bob"), RoleName: new("pull")},
			}
		})

		It("should remove collaborators not in desired spec", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(HaveLen(1))
			Expect(removeCalls[0].Username).To(Equal("Bob"))
		})
	})

	Context("when collaborators is nil (not specified)", func() {
		BeforeEach(func() {
			desiredCollaborators = nil
			existingCollaborators = []*github.User{
				{Login: new("bob"), RoleName: new("pull")},
			}
		})

		It("should skip reconciliation and leave GitHub untouched", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when collaborators is an explicit empty list", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{}
			existingCollaborators = []*github.User{
				{Login: new("bob"), RoleName: new("pull")},
			}
		})

		It("should remove all existing collaborators", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(HaveLen(1))
			Expect(removeCalls[0].Username).To(Equal("bob"))
		})
	})

	Context("when reconciling again after an update", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "maintain",
			}}
			existingCollaborators = []*github.User{{
				Login:    new("alice"),
				RoleName: new("pull"),
			}}
		})

		It("should make no further writes once the direct role matches", func() {
			Expect(err).NotTo(HaveOccurred())
			Expect(addCalls).To(HaveLen(1))

			existingCollaborators = []*github.User{{Login: new("alice"), RoleName: new("maintain")}}
			addCalls = nil
			Expect(rec.reconcileCollaborators(ctx)).To(Succeed())
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when a collaborator's repository role cannot be determined", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{
				{Username: "alice", Role: "write"},
				{Username: "carol", Role: "read"},
			}
			existingCollaborators = []*github.User{
				{Login: new("alice")},
				{Login: new("bob"), RoleName: new("pull")},
			}
		})

		It("should leave the unknown collaborator unchanged while reconciling the others", func() {
			Expect(addCalls).To(HaveLen(1))
			Expect(addCalls[0].Username).To(Equal("carol"))
			Expect(removeCalls).To(HaveLen(1))
			Expect(removeCalls[0].Username).To(Equal("bob"))
			Expect(err).To(MatchError(ContainSubstring("alice")))
		})
	})

	Context("when a collaborator with an unknown role is absent from the desired list", func() {
		BeforeEach(func() {
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{}
			existingCollaborators = []*github.User{
				{Login: new("alice")},
				{Login: new("bob"), RoleName: new("pull")},
			}
		})

		It("should not remove the unknown collaborator", func() {
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(HaveLen(1))
			Expect(removeCalls[0].Username).To(Equal("bob"))
			Expect(err).To(MatchError(ContainSubstring("alice")))
		})
	})

	Context("when listing collaborators fails", func() {
		BeforeEach(func() {
			listErr = errors.New("list collaborators failed")
		})

		It("should return the error", func() {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("list collaborators failed"))
			Expect(addCalls).To(BeEmpty())
			Expect(removeCalls).To(BeEmpty())
		})
	})

	Context("when add collaborator fails", func() {
		BeforeEach(func() {
			addErr = errors.New("add collaborator failed")
			desiredCollaborators = []v1alpha1.RepositoryCollaboratorRole{{
				Username: "alice",
				Role:     "read",
			}}
		})

		It("should return the error", func() {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("add collaborator failed"))
		})
	})

	Context("when remove collaborator fails", func() {
		BeforeEach(func() {
			removeErr = errors.New("remove collaborator failed")
			existingCollaborators = []*github.User{{
				Login:    new("bob"),
				RoleName: new("pull"),
			}}
		})

		It("should return the error", func() {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("remove collaborator failed"))
		})
	})
})
