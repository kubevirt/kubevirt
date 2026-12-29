package compute_test

import (
	"context"
	"fmt"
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
	"kubevirt.io/kubevirt/tests/framework/matcher"
	"kubevirt.io/kubevirt/tests/integration/framework"
)

const (
	metadataSyncLabelKey      = "example.com/tier"
	metadataSyncAnnotationKey = "example.com/owner"
	externalMetadataKey       = "added.example.com/by"
)

var _ = Describe("VM template metadata", func() {
	var (
		f   *framework.Framework
		ns  string
		vm  *virtv1.VirtualMachine
		vmi *virtv1.VirtualMachineInstance
		pod *k8sv1.Pod
	)

	getPod := func(ctx context.Context) (*k8sv1.Pod, error) {
		pods, err := f.K8sClient().CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
			LabelSelector: fmt.Sprintf("%s=virt-launcher,%s=%s", virtv1.AppLabel, virtv1.DeprecatedVirtualMachineNameLabel, vm.Name),
		})
		if err != nil {
			return nil, err
		}
		if len(pods.Items) != 1 {
			return nil, fmt.Errorf("expected one virt-launcher pod, found %d", len(pods.Items))
		}
		return &pods.Items[0], nil
	}

	startVM := func(ctx context.Context, strategy virtv1.VMRolloutStrategy, opts ...framework.Option) {
		f = framework.New(append(opts, framework.WithKubeVirtConfig(&virtv1.KubeVirtConfiguration{
			VMRolloutStrategy: new(strategy),
		}))...)
		f.Start(context.Background())
		ns = f.CreateNamespace(ctx)

		var err error
		vm, err = f.VirtClient().VirtualMachine(ns).Create(ctx, libvmi.NewVirtualMachine(
			libvmi.New(
				libvmi.WithMemoryRequest("128Mi"),
				libvmi.WithLabel(metadataSyncLabelKey, "db"),
				libvmi.WithAnnotation(metadataSyncAnnotationKey, "team-a"),
			),
			libvmi.WithRunStrategy(virtv1.RunStrategyAlways),
		), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the VMI and its virt-launcher pod")
		Eventually(ctx, matcher.ThisVMIWith(ns, vm.Name), 10*time.Second, 100*time.Millisecond).Should(matcher.BeInPhase(virtv1.Scheduled))
		vmi, err = f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		pod, err = getPod(ctx)
		Expect(err).NotTo(HaveOccurred())
	}

	patchTemplate := func(ctx context.Context, options ...patch.PatchOption) {
		payload, err := patch.New(options...).GeneratePayload()
		Expect(err).NotTo(HaveOccurred())
		_, err = f.VirtClient().VirtualMachine(ns).Patch(ctx, vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
		Expect(err).NotTo(HaveOccurred())
	}

	templateLabel := func(key string) string {
		return "/spec/template/metadata/labels/" + patch.EscapeJSONPointer(key)
	}
	templateAnnotation := func(key string) string {
		return "/spec/template/metadata/annotations/" + patch.EscapeJSONPointer(key)
	}

	// metadataOf returns the labels and annotations of the VMI and of the virt-launcher pod, and checks
	// that neither was replaced.
	metadataOf := func(g Gomega, ctx context.Context) (vmiMeta, podMeta metav1.ObjectMeta) {
		currentVMI, err := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(currentVMI.UID).To(Equal(vmi.UID))
		currentPod, err := getPod(ctx)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(currentPod.UID).To(Equal(pod.UID))
		return currentVMI.ObjectMeta, currentPod.ObjectMeta
	}

	hasRestartRequired := func(ctx context.Context) (bool, error) {
		currentVM, err := f.VirtClient().VirtualMachine(ns).Get(ctx, vm.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		return controller.NewVirtualMachineConditionManager().HasCondition(currentVM, virtv1.VirtualMachineRestartRequired), nil
	}

	Context("with the LiveUpdate rollout strategy", func() {
		BeforeEach(func(ctx SpecContext) {
			startVM(ctx, virtv1.VMRolloutStrategyLiveUpdate)
		})

		It("should apply ordinary changes in place and remove keys that are not desired", func(ctx SpecContext) {
			By("updating the template label and annotation")
			patchTemplate(ctx,
				patch.WithReplace(templateLabel(metadataSyncLabelKey), "web"),
				patch.WithReplace(templateAnnotation(metadataSyncAnnotationKey), "team-b"),
			)
			Eventually(ctx, func(g Gomega, ctx context.Context) {
				vmiMeta, podMeta := metadataOf(g, ctx)
				for _, meta := range []metav1.ObjectMeta{vmiMeta, podMeta} {
					g.Expect(meta.Labels).To(HaveKeyWithValue(metadataSyncLabelKey, "web"))
					g.Expect(meta.Annotations).To(HaveKeyWithValue(metadataSyncAnnotationKey, "team-b"))
				}
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			By("adding labels that are not in the template to the VMI and to the pod")
			payload, err := patch.New(patch.WithAdd(
				"/metadata/labels/"+patch.EscapeJSONPointer(externalMetadataKey), "someone",
			)).GeneratePayload()
			Expect(err).NotTo(HaveOccurred())
			_, err = f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
			Expect(err).NotTo(HaveOccurred())
			_, err = f.K8sClient().CoreV1().Pods(ns).Patch(ctx, pod.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
			Expect(err).NotTo(HaveOccurred())

			By("removing the template label and annotation")
			patchTemplate(ctx,
				patch.WithRemove(templateLabel(metadataSyncLabelKey)),
				patch.WithRemove(templateAnnotation(metadataSyncAnnotationKey)),
			)
			Eventually(ctx, func(g Gomega, ctx context.Context) {
				vmiMeta, podMeta := metadataOf(g, ctx)
				for _, meta := range []metav1.ObjectMeta{vmiMeta, podMeta} {
					g.Expect(meta.Labels).NotTo(HaveKey(metadataSyncLabelKey))
					g.Expect(meta.Labels).NotTo(HaveKey(externalMetadataKey))
					g.Expect(meta.Annotations).NotTo(HaveKey(metadataSyncAnnotationKey))
				}
				g.Expect(podMeta.Labels).To(HaveKeyWithValue(virtv1.AppLabel, "virt-launcher"), "protected labels are kept")
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
			Expect(hasRestartRequired(ctx)).To(BeFalse())
		})

		It("should require a restart for a render-affecting change that cannot be rolled out by live migration", func(ctx SpecContext) {
			patchTemplate(ctx, patch.WithAdd(templateAnnotation(virtv1.CustomLibvirtLogFiltersAnnotation), "3:remote 1:*"))

			Eventually(ctx, hasRestartRequired, 10*time.Second, 100*time.Millisecond).Should(BeTrue())
			Consistently(ctx, func(g Gomega, ctx context.Context) {
				vmiMeta, podMeta := metadataOf(g, ctx)
				g.Expect(vmiMeta.Annotations).NotTo(HaveKey(virtv1.CustomLibvirtLogFiltersAnnotation))
				g.Expect(podMeta.Annotations).NotTo(HaveKey(virtv1.CustomLibvirtLogFiltersAnnotation))
			}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
		})
	})

	Context("with the LiveUpdate rollout strategy and live migration of workloads", func() {
		BeforeEach(func(ctx SpecContext) {
			startVM(ctx, virtv1.VMRolloutStrategyLiveUpdate, framework.WithWorkloadUpdateMethods(virtv1.WorkloadUpdateMethodLiveMigrate))
		})

		It("should hand a render-affecting change of a live-migratable VMI over for an automatic migration", func(ctx SpecContext) {
			By("marking the VMI running and live-migratable, like virt-handler does")
			Eventually(ctx, func(ctx context.Context) error {
				current, err := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				conditions := append(current.Status.Conditions, virtv1.VirtualMachineInstanceCondition{
					Type:   virtv1.VirtualMachineInstanceIsMigratable,
					Status: k8sv1.ConditionTrue,
				})
				payload, err := patch.New(
					patch.WithReplace("/status/phase", virtv1.Running),
					patch.WithAdd("/status/conditions", conditions),
				).GeneratePayload()
				if err != nil {
					return err
				}
				_, err = f.VirtClient().VirtualMachineInstance(ns).Patch(ctx, vm.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
				return err
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			patchTemplate(ctx, patch.WithAdd(templateAnnotation(virtv1.CustomLibvirtLogFiltersAnnotation), "3:remote 1:*"))

			Eventually(ctx, func(g Gomega, ctx context.Context) {
				currentVMI, err := f.VirtClient().VirtualMachineInstance(ns).Get(ctx, vm.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(currentVMI.Annotations).To(HaveKeyWithValue(virtv1.CustomLibvirtLogFiltersAnnotation, "3:remote 1:*"))
				g.Expect(controller.NewVirtualMachineInstanceConditionManager().HasConditionWithStatusAndReason(currentVMI,
					virtv1.VirtualMachineInstanceMigrationRequired, k8sv1.ConditionTrue,
					virtv1.VirtualMachineInstanceReasonAutoMigrationDueToAnnotationLabelChange)).To(BeTrue())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
			Consistently(ctx, func(g Gomega, ctx context.Context) {
				_, podMeta := metadataOf(g, ctx)
				g.Expect(podMeta.Annotations).NotTo(HaveKey(virtv1.CustomLibvirtLogFiltersAnnotation))
				g.Expect(hasRestartRequired(ctx)).To(BeFalse())
			}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
		})
	})

	Context("with the Stage rollout strategy", func() {
		BeforeEach(func(ctx SpecContext) {
			startVM(ctx, virtv1.VMRolloutStrategyStage)
		})

		It("should leave template changes for the next start and report that a restart is required", func(ctx SpecContext) {
			patchTemplate(ctx,
				patch.WithReplace(templateLabel(metadataSyncLabelKey), "web"),
				patch.WithRemove(templateAnnotation(metadataSyncAnnotationKey)),
			)

			Eventually(ctx, hasRestartRequired, 10*time.Second, 100*time.Millisecond).Should(BeTrue())
			Consistently(ctx, func(g Gomega, ctx context.Context) {
				vmiMeta, podMeta := metadataOf(g, ctx)
				for _, meta := range []metav1.ObjectMeta{vmiMeta, podMeta} {
					g.Expect(meta.Labels).To(HaveKeyWithValue(metadataSyncLabelKey, "db"))
					g.Expect(meta.Annotations).To(HaveKeyWithValue(metadataSyncAnnotationKey, "team-a"))
				}
			}, 2*time.Second, 100*time.Millisecond).Should(Succeed())
		})
	})
})
