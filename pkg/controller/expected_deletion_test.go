package controller

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("AddExpectedDeletion", func() {
	It("should keep pending creation expectations", func() {
		exp := NewUIDTrackingControllerExpectations(NewControllerExpectations())
		exp.SetExpectations("key", 0, 0)
		exp.RaiseExpectations("key", 1, 0)

		exp.AddExpectedDeletion("key", "old-resource")

		e, exists, err := exp.GetExpectations("key")
		Expect(err).ToNot(HaveOccurred())
		Expect(exists).To(BeTrue())
		adds, dels := e.GetExpectations()
		Expect(adds).To(BeEquivalentTo(1))
		Expect(dels).To(BeEquivalentTo(1))
	})
})
