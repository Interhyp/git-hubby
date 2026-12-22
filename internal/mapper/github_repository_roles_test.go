package mapper

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("GitHub repository roles", func() {
	DescribeTable("normalizes repository roles",
		func(role, expected string) {
			Expect(NormalizeRepositoryRole(role)).To(Equal(expected))
		},
		Entry("empty defaults to read", "", "read"),
		Entry("whitespace defaults to read", "   ", "read"),
		Entry("trims whitespace", " write ", "write"),
		Entry("keeps custom role", "Custom role", "Custom role"),
	)

	DescribeTable("detects built-in repository roles",
		func(role string, expected bool) {
			Expect(IsBuiltInRepositoryRole(role)).To(Equal(expected))
		},
		Entry("read", "read", true),
		Entry("write", "write", true),
		Entry("triage", "triage", true),
		Entry("maintain", "maintain", true),
		Entry("moderate", "moderate", true),
		Entry("admin", "admin", true),
		Entry("case-insensitive and trimmed", " WRITE ", true),
		Entry("legacy pull is not a role", "pull", false),
		Entry("custom role", "Custom role", false),
	)

	DescribeTable("maps GitHub repository role names to REST permission values",
		func(roleName, expected string) {
			Expect(RestPermissionFromRole(roleName)).To(Equal(expected))
		},
		Entry("read", "Read", "pull"),
		Entry("write", "write", "push"),
		Entry("triage", "triage", "triage"),
		Entry("maintain", "Maintain", "maintain"),
		Entry("moderate", "moderate", "moderate"),
		Entry("admin", "Admin", "admin"),
		Entry("legacy pull", "pull", "pull"),
		Entry("legacy push", "push", "push"),
		Entry("custom role", "Custom role", "Custom role"),
		Entry("trims custom role", "  Custom role  ", "Custom role"),
	)
})
