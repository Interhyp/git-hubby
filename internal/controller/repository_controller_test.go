package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	githubv1alpha1 "github.com/Interhyp/git-hubby/api/v1alpha1"
	"github.com/Interhyp/git-hubby/internal/reconciler/reconcilerfactory"
	"github.com/Interhyp/git-hubby/test/mock"
	"github.com/Interhyp/git-hubby/test/mock/ghclientmock"
	"github.com/google/go-github/v93/github"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// Simplified Repository Controller Integration Tests
// Focus on integration-level concerns: K8s API, controller-runtime mechanics, end-to-end flow
// Detailed CRUD, webhook, ruleset, and actions logic is covered by unit tests in:
// - internal/reconciler/reporec/*_test.go (repository CRUD, webhooks, rulesets, actions, custom properties)
// - internal/reconciler/reconcilerfactory/factory_test.go (factory creation logic)
// - internal/reconciler/executor_test.go (label management, condition updates, concurrent execution)

var _ = Describe("Repository Controller - Integration Tests", func() {
	var (
		testEnv      *TestEnvironment
		mockClient   *ghclientmock.MockGitHubClientWrapper
		factory      *reconcilerfactory.Factory
		organization *githubv1alpha1.Organization
	)

	const (
		repoName      = "test-repo"
		orgName       = "test-org"
		namespaceName = "test-namespace"
		secretName    = "github-app-credentials"
	)

	BeforeEach(func() {
		testEnv = SetupTestEnvironment()
		mockClient = ghclientmock.NewMockGitHubClientWrapper()
		factory = &reconcilerfactory.Factory{
			ClientManager:    ghclientmock.NewGitHubMockClientFactory(mockClient),
			K8sClient:        testEnv.Client,
			SpreadingManager: &mock.NoOpSpreadManager{},
		}
		testEnv.CreateTestNamespace(namespaceName)
		testEnv.CreateSecret(namespaceName, secretName)
		organization = testEnv.SetupOrganizationTest(nil, namespaceName, orgName)
		organization.Spec.ActionsSettings.EnabledRepositories = new("all")
		Expect(testEnv.Client.Update(testEnv.Context, organization)).To(Succeed())
	})

	AfterEach(func() {
		testEnv.TeardownTestEnvironment()
	})

	Context("Basic reconciliation flow", func() {
		var (
			repository     *githubv1alpha1.Repository
			namespacedName types.NamespacedName
		)

		BeforeEach(func() {
			namespacedName = types.NamespacedName{
				Name:      repoName,
				Namespace: namespaceName,
			}
			repository = testEnv.SetupRepositoryTest(nil, namespaceName, repoName, orgName)
		})

		AfterEach(func() {
			if repository != nil {
				testEnv.CleanupTestResources(repository)
			}
		})

		It("should successfully reconcile a repository through factory and executor", func() {
			By("Setting up mock to return existing repository")
			mockClient.GetRepositoryFunc = func(ctx context.Context, owner, repo string) (*github.Repository, error) {
				return &github.Repository{
					ID:         new(int64(12345)),
					Name:       new(repoName),
					FullName:   new(owner + "/" + repo),
					Owner:      &github.User{Login: new(owner)},
					Archived:   new(false),
					Visibility: new("internal"),
				}, nil
			}

			By("Creating reconciler from factory")
			repoReconciler, err := factory.CreateForRepo(ctx, namespacedName)
			Expect(err).NotTo(HaveOccurred())
			Expect(repoReconciler).NotTo(BeNil())

			By("Reconciling the repository")
			err = repoReconciler.Reconcile(testEnv.Context)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying GitHub API was called")
			Expect(mockClient.GetRepositoryCalls()).NotTo(BeEmpty())
		})

		It("should handle organization reference not found", func() {
			By("Deleting the organization")
			Expect(testEnv.Client.Delete(testEnv.Context, organization)).To(Succeed())

			By("Creating reconciler from factory should fail")
			_, err := factory.CreateForRepo(ctx, namespacedName)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("Repository deletion with finalizer", func() {
		var (
			repository     *githubv1alpha1.Repository
			namespacedName types.NamespacedName
		)

		BeforeEach(func() {
			// Enable archive mode for deletion tests via the factory field.
			factory.Config.RepositoryFinalizerMode = "archive"
			namespacedName = types.NamespacedName{
				Name:      repoName,
				Namespace: namespaceName,
			}
			repository = testEnv.SetupRepositoryTest(nil, namespaceName, repoName, orgName)
			repository.Finalizers = []string{"repository.github.interhyp.de/finalizer"}
			Expect(testEnv.Client.Update(testEnv.Context, repository)).To(Succeed())
			Expect(testEnv.Client.Delete(testEnv.Context, repository)).To(Succeed())
		})

		AfterEach(func() {
			if repository != nil {
				testEnv.CleanupTestResources(repository)
			}
		})

		It("should archive repository when marked for deletion", func() {
			By("Setting up mock to return unarchived repository")
			mockClient.SetRepositoryArchived(orgName, repoName, false)

			By("Creating reconciler from factory")
			repoReconciler, err := factory.CreateForRepo(ctx, namespacedName)
			Expect(err).NotTo(HaveOccurred())

			By("Reconciling the repository")
			_ = repoReconciler.Reconcile(testEnv.Context)

			By("Verifying repository archive was attempted")
			Expect(mockClient.GetRepositoryCalls()).To(ContainElement(HaveField("Method", Equal("EditRepository"))))
		})
	})

	Context("Status updates through K8s client", func() {
		var (
			repository     *githubv1alpha1.Repository
			namespacedName types.NamespacedName
		)

		BeforeEach(func() {
			namespacedName = types.NamespacedName{
				Name:      repoName,
				Namespace: namespaceName,
			}
			repository = testEnv.SetupRepositoryTest(nil, namespaceName, repoName, orgName)
		})

		AfterEach(func() {
			if repository != nil {
				testEnv.CleanupTestResources(repository)
			}
		})

		It("should update repository status with GitHub ID", func() {
			By("Setting up mock to return repository with ID")
			mockClient.GetRepositoryFunc = func(ctx context.Context, owner, repo string) (*github.Repository, error) {
				return &github.Repository{
					ID:                  new(int64(99999)),
					Name:                new(repoName),
					FullName:            new(owner + "/" + repo),
					Owner:               &github.User{Login: new(owner)},
					Archived:            new(false),
					Visibility:          new("internal"),
					HasIssues:           new(true),
					HasProjects:         new(false),
					HasWiki:             new(false),
					HasDownloads:        new(false),
					IsTemplate:          new(false),
					AutoInit:            new(true),
					AllowSquashMerge:    new(false),
					AllowRebaseMerge:    new(false),
					AllowMergeCommit:    new(false),
					DeleteBranchOnMerge: new(true),
					MergeCommitTitle:    new("MERGE_MESSAGE"),
					MergeCommitMessage:  new("PR_TITLE"),
					Homepage:            new(""),
					Description:         new(""),
					DefaultBranch:       new(""),
				}, nil
			}

			By("Creating reconciler and reconciling")
			repoReconciler, err := factory.CreateForRepo(ctx, namespacedName)
			Expect(err).NotTo(HaveOccurred())
			err = repoReconciler.Reconcile(testEnv.Context)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying status was updated")
			var updatedRepo githubv1alpha1.Repository
			err = testEnv.Client.Get(testEnv.Context, namespacedName, &updatedRepo)
			Expect(err).NotTo(HaveOccurred())
			Expect(*updatedRepo.Status.ID).To(Equal(int64(99999)))
		})
	})
})

var _ = Describe("isArchivedRepoError", func() {
	It("detects GitHub's read-only response", func() {
		err := fmt.Errorf("webhooks: %w", &github.ErrorResponse{
			Response: &http.Response{StatusCode: http.StatusForbidden},
			Message:  "Repository was archived so is read-only.",
		})
		Expect(isArchivedRepoError(err)).To(BeTrue())
	})

	It("ignores other errors", func() {
		Expect(isArchivedRepoError(errors.New("boom"))).To(BeFalse())
		Expect(isArchivedRepoError(&github.ErrorResponse{
			Response: &http.Response{StatusCode: http.StatusForbidden},
			Message:  "Resource not accessible by integration",
		})).To(BeFalse())
	})
})

var _ = Describe("Repository team watch", func() {
	It("enqueues only repositories in the team's namespace that reference it", func() {
		scheme := runtime.NewScheme()
		Expect(githubv1alpha1.AddToScheme(scheme)).To(Succeed())

		referencingRepo := &githubv1alpha1.Repository{
			Name: "repo-one", Namespace: "team-namespace",
			Spec: githubv1alpha1.RepositorySpec{
				Teams: []githubv1alpha1.RepositoryTeamRole{{TeamRef: githubv1alpha1.TeamRef{Name: "platform"}}},
			},
		}
		otherReferencingRepo := &githubv1alpha1.Repository{
			Name: "repo-two", Namespace: "team-namespace",
			Spec: githubv1alpha1.RepositorySpec{
				Teams: []githubv1alpha1.RepositoryTeamRole{{TeamRef: githubv1alpha1.TeamRef{Name: "platform"}}},
			},
		}
		sameNameDifferentNamespace := &githubv1alpha1.Repository{
			Name: "repo-three", Namespace: "other-namespace",
			Spec: githubv1alpha1.RepositorySpec{
				Teams: []githubv1alpha1.RepositoryTeamRole{{TeamRef: githubv1alpha1.TeamRef{Name: "platform"}}},
			},
		}
		unrelatedRepo := &githubv1alpha1.Repository{
			Name: "repo-four", Namespace: "team-namespace",
			Spec: githubv1alpha1.RepositorySpec{
				Teams: []githubv1alpha1.RepositoryTeamRole{{TeamRef: githubv1alpha1.TeamRef{Name: "backend"}}},
			},
		}
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithIndex(&githubv1alpha1.Repository{}, "spec.teams.teamRef.name", func(rawObj client.Object) []string {
				repo := rawObj.(*githubv1alpha1.Repository)
				teamNames := make([]string, 0, len(repo.Spec.Teams))
				for _, team := range repo.Spec.Teams {
					teamNames = append(teamNames, team.TeamRef.Name)
				}
				return teamNames
			}).
			WithObjects(referencingRepo, otherReferencingRepo, sameNameDifferentNamespace, unrelatedRepo).
			Build()
		reconcilerFactory := &reconcilerfactory.Factory{K8sClient: k8sClient}
		repositoryController := &RepositoryCtl{ReconcilerFactory: reconcilerFactory}
		team := &githubv1alpha1.Team{Name: "platform", Namespace: "team-namespace"}

		requests := repositoryController.findRepositoriesForTeam(context.Background(), team)

		Expect(requests).To(ConsistOf(
			reconcile.Request{Name: "repo-one", Namespace: "team-namespace"},
			reconcile.Request{Name: "repo-two", Namespace: "team-namespace"},
		))
	})

	It("accepts team slug updates and rejects unrelated status updates", func() {
		predicate := teamSlugChangedPredicate()
		oldTeam := &githubv1alpha1.Team{Generation: 1}
		newTeam := oldTeam.DeepCopy()
		newTeam.Status.Slug = new("platform")

		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldTeam, ObjectNew: newTeam})).To(BeTrue())

		oldTeam = newTeam.DeepCopy()
		newTeam = oldTeam.DeepCopy()
		newTeam.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldTeam, ObjectNew: newTeam})).To(BeFalse())

		newTeam.Status.Slug = nil
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldTeam, ObjectNew: newTeam})).To(BeFalse())

		newTeam.Status.Slug = new("platform-renamed")
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: oldTeam, ObjectNew: newTeam})).To(BeTrue())
	})

	It("ignores Team creation, deletion, and spec changes", func() {
		filter := teamSlugChangedPredicate()
		team := &githubv1alpha1.Team{Generation: 1}
		Expect(filter.Create(event.CreateEvent{Object: team})).To(BeFalse())
		Expect(filter.Delete(event.DeleteEvent{Object: team})).To(BeFalse())

		specChanged := team.DeepCopy()
		specChanged.Generation = 2
		Expect(filter.Update(event.UpdateEvent{ObjectOld: team, ObjectNew: specChanged})).To(BeFalse())
	})
})
