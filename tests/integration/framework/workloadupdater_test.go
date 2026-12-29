package framework

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Optional workload updater", func() {
	It("reconciles the seeded KubeVirt resource when enabled", func(ctx SpecContext) {
		f := New(WithWorkloadUpdater())
		f.Start(context.Background())
		Eventually(ctx, func(g Gomega) {
			kv, err := f.VirtClient().KubeVirt(testNamespace).Get(ctx, "kubevirt", metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(kv.Status.OutdatedVirtualMachineInstanceWorkloads).To(HaveValue(BeZero()))
		}, 15*time.Second, 100*time.Millisecond).Should(Succeed())
	})
})
