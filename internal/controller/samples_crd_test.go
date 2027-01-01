package controller

import (
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// These tests apply every manifest under config/samples to the envtest API server (see suite_test.go).
// This catches sample manifests that drift from the current CRD schemas in the fast unit test suite
// instead of only during the e2e run. Keep the samples updated when changing the API.
var _ = Describe("config/samples", func() {
	const namespace = "default"

	It("is accepted by the current CRD schemas", func() {
		samplesDir := filepath.Join("..", "..", "config", "samples")
		entries, err := filepath.Glob(filepath.Join(samplesDir, "*.yaml"))
		Expect(err).NotTo(HaveOccurred())
		// kustomization.yaml is a kustomize file, not a custom resource.
		filtered := entries[:0:0]
		for _, entry := range entries {
			if filepath.Base(entry) == "kustomization.yaml" {
				continue
			}
			filtered = append(filtered, entry)
		}
		entries = filtered
		Expect(entries).NotTo(BeEmpty(), "no sample manifests found in %s", samplesDir)

		applied := 0
		for _, entry := range entries {
			contents, err := os.ReadFile(entry)
			Expect(err).NotTo(HaveOccurred(), "failed to read %s", entry)

			for i, document := range strings.Split(string(contents), "\n---") {
				if strings.TrimSpace(document) == "" {
					continue
				}

				obj := &unstructured.Unstructured{Object: map[string]any{}}
				Expect(yaml.Unmarshal([]byte(document), &obj.Object)).To(Succeed(), "failed to parse %s", entry)
				// The scheme only recognizes unstructured objects with an explicitly set GVK.
				gvk := obj.GroupVersionKind()
				Expect(gvk.Kind).NotTo(BeEmpty(), "sample %s (document %d) has no kind", entry, i+1)
				obj.SetGroupVersionKind(gvk)
				obj.SetNamespace(namespace)

				err = k8sClient.Create(ctx, obj)
				Expect(err).NotTo(HaveOccurred(),
					"sample %s (document %d, %s/%s) was rejected by the API server",
					entry, i+1, obj.GetKind(), obj.GetName())
				applied++
			}
		}

		Expect(applied).To(BeNumerically(">=", 1), "no sample manifests were applied")
	})
})
