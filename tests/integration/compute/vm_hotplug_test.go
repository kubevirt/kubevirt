package compute_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	virtv1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/libvmi"
	"kubevirt.io/kubevirt/pkg/pointer"
	"kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/integration/framework"
)

var _ = Describe("Pending resource hotplug", func() {
	type hotplugCase struct {
		path           string
		requested      any
		increased      any
		condition      virtv1.VirtualMachineInstanceConditionType
		failureReason  string
		failureMessage string
	}

	var f *framework.Framework

	BeforeEach(func() {
		f = framework.New(framework.WithKubeVirtConfig(&virtv1.KubeVirtConfiguration{
			VMRolloutStrategy: pointer.P(virtv1.VMRolloutStrategyLiveUpdate),
		}), framework.WithWorkloadUpdater())
		f.Start(context.Background())
	})

	// Document the existing failure when changing a pending increase
	// that has not reached the guest. No virt-handler or migration controller
	// runs here, so guest status stays at its boot values throughout the test.
	DescribeTable("rejects changes while a resource increase is pending",
		func(ctx SpecContext, tc hotplugCase) {
			ns := f.CreateNamespace(ctx)
			vm, vmi := createRunningHotplugVM(ctx, f, ns)

			By("requesting an increase through the VM template")
			vm = patchVM(ctx, f, vm, patch.WithReplace("/spec/template"+tc.path, tc.increased))
			Eventually(ctx, matcher.ThisVMIWith(ns, vm.Name), 10*time.Second, 100*time.Millisecond).
				Should(matcher.HaveConditionTrue(tc.condition))

			pendingVMI, err := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the workload updater to request a migration")
			var migration *virtv1.VirtualMachineInstanceMigration
			Eventually(ctx, func(g Gomega) {
				migrations, listErr := f.VirtClient().VirtualMachineInstanceMigration(ns).List(ctx, metav1.ListOptions{})
				g.Expect(listErr).NotTo(HaveOccurred())
				g.Expect(migrations.Items).To(HaveLen(1))
				migration = migrations.Items[0].DeepCopy()
				g.Expect(migration.Spec.VMIName).To(Equal(vm.Name))
				g.Expect(migration.Annotations).To(HaveKey(virtv1.WorkloadUpdateMigrationAnnotation))
			}, 15*time.Second, 100*time.Millisecond).Should(Succeed())

			By("requesting the running size or a reduction below it")
			vm = patchVM(ctx, f, vm, patch.WithReplace("/spec/template"+tc.path, tc.requested))
			// FIXME: assert the fixed resource and condition behavior as in PR #20439.
			By("checking the VM outcome and the VMI resource state")
			Eventually(ctx, func(g Gomega) {
				currentVM, getErr := f.VirtClient().VirtualMachine(ns).Get(ctx, vm.Name, metav1.GetOptions{})
				g.Expect(getErr).NotTo(HaveOccurred())
				g.Expect(currentVM).To(matcher.HaveConditionTrueWithReason(virtv1.VirtualMachineFailure, tc.failureReason))
				g.Expect(currentVM).To(matcher.HaveConditionTrueWithMessage(virtv1.VirtualMachineFailure, tc.failureMessage))
				g.Expect(currentVM).To(matcher.HaveConditionMissingOrFalse(virtv1.VirtualMachineRestartRequired))

				currentVMI, getErr := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
				g.Expect(getErr).NotTo(HaveOccurred())
				g.Expect(currentVMI.UID).To(Equal(vmi.UID))
				g.Expect(currentVMI).To(matcher.BeInPhase(virtv1.Running))
				g.Expect(currentVMI).To(matcher.HaveConditionTrue(tc.condition))
				g.Expect(currentVMI.Spec.Domain.CPU).To(Equal(pendingVMI.Spec.Domain.CPU))
				g.Expect(currentVMI.Spec.Domain.Memory).To(Equal(pendingVMI.Spec.Domain.Memory))
				g.Expect(currentVMI.Spec.Domain.Resources).To(Equal(pendingVMI.Spec.Domain.Resources))
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			By("retaining the same pending migration across workload-updater reconciliations")
			// FIXME: expect migration deletion as in PR #20439.
			// Observe more than two five-second workload-updater throttle intervals.
			Consistently(ctx, func(g Gomega) {
				migrations, listErr := f.VirtClient().VirtualMachineInstanceMigration(ns).List(ctx, metav1.ListOptions{})
				g.Expect(listErr).NotTo(HaveOccurred())
				g.Expect(migrations.Items).To(HaveLen(1))
				g.Expect(migrations.Items[0].UID).To(Equal(migration.UID))
				g.Expect(migrations.Items[0].DeletionTimestamp).To(BeNil())
			}, 12*time.Second, 100*time.Millisecond).Should(Succeed())
		},
		Entry("cancel pending CPU increase", hotplugCase{
			path:           "/spec/domain/cpu/sockets",
			requested:      uint32(2),
			increased:      uint32(3),
			condition:      virtv1.VirtualMachineInstanceVCPUChange,
			failureReason:  "HotPlugCPUError",
			failureMessage: "another CPU hotplug is in progress",
		}),
		Entry("cancel pending memory increase", hotplugCase{
			path:           "/spec/domain/memory/guest",
			requested:      "2Gi",
			increased:      "3Gi",
			condition:      virtv1.VirtualMachineInstanceMemoryChange,
			failureReason:  "HotPlugMemoryError",
			failureMessage: "another memory hotplug is in progress",
		}),
		Entry("reduce CPU below the running count", hotplugCase{
			path:           "/spec/domain/cpu/sockets",
			requested:      uint32(1),
			increased:      uint32(3),
			condition:      virtv1.VirtualMachineInstanceVCPUChange,
			failureReason:  "HotPlugCPUError",
			failureMessage: "another CPU hotplug is in progress",
		}),
		Entry("reduce memory below boot memory", hotplugCase{
			path:           "/spec/domain/memory/guest",
			requested:      "1Gi",
			increased:      "3Gi",
			condition:      virtv1.VirtualMachineInstanceMemoryChange,
			failureReason:  "HotPlugMemoryError",
			failureMessage: "another memory hotplug is in progress",
		}),
	)
})

// createRunningHotplugVM supplies the guest state normally reported by
// virt-handler, while leaving the real VM/VMI controllers to reconcile edits.
func createRunningHotplugVM(
	ctx context.Context, f *framework.Framework, ns string,
) (*virtv1.VirtualMachine, *virtv1.VirtualMachineInstance) {
	GinkgoHelper()
	vm := libvmi.NewVirtualMachine(libvmi.New(
		libvmi.WithMemoryRequest("2Gi"),
		libvmi.WithGuestMemory("2Gi"),
		libvmi.WithMaxGuest("4Gi"),
		libvmi.WithCPUCount(1, 1, 2),
		libvmi.WithMaxSockets(4),
	), libvmi.WithRunStrategy(virtv1.RunStrategyAlways))
	vm, err := f.VirtClient().VirtualMachine(ns).Create(ctx, vm, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())

	Eventually(ctx, matcher.ThisVMIWith(ns, vm.Name), 30*time.Second, 100*time.Millisecond).
		Should(matcher.BeInPhase(virtv1.Scheduled))

	By("reporting the running guest state normally supplied by virt-handler")
	vmi, err := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	payload, err := patch.New(
		patch.WithAdd("/status/phase", virtv1.Running),
		patch.WithAdd("/status/currentCPUTopology", &virtv1.CPUTopology{Sockets: 2, Cores: 1, Threads: 1}),
		patch.WithAdd("/status/memory", &virtv1.MemoryStatus{
			GuestAtBoot:    vmi.Spec.Domain.Memory.Guest,
			GuestCurrent:   vmi.Spec.Domain.Memory.Guest,
			GuestRequested: vmi.Spec.Domain.Memory.Guest,
		}),
	).GeneratePayload()
	Expect(err).NotTo(HaveOccurred())
	_, err = f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
	Expect(err).NotTo(HaveOccurred())
	// Memory hotplug requires a migratable VMI. The framework's network
	// evaluator reports Unknown, so supply this virt-handler condition.
	Eventually(ctx, func(g Gomega) {
		current, getErr := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
		g.Expect(getErr).NotTo(HaveOccurred())
		previousConditions := append([]virtv1.VirtualMachineInstanceCondition(nil), current.Status.Conditions...)
		controller.NewVirtualMachineInstanceConditionManager().UpdateCondition(current, &virtv1.VirtualMachineInstanceCondition{
			Type: virtv1.VirtualMachineInstanceIsMigratable, Status: k8sv1.ConditionTrue,
		})
		conditionPatch, patchErr := patch.New(
			patch.WithTest("/status/conditions", previousConditions),
			patch.WithReplace("/status/conditions", current.Status.Conditions),
		).GeneratePayload()
		g.Expect(patchErr).NotTo(HaveOccurred())
		_, patchErr = f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, vm.Name, types.JSONPatchType, conditionPatch, metav1.PatchOptions{})
		g.Expect(patchErr).NotTo(HaveOccurred())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

	return vm, vmi
}
