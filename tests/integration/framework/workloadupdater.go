package framework

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/controller"
	virtconfig "kubevirt.io/kubevirt/pkg/virt-config"
	workloadupdater "kubevirt.io/kubevirt/pkg/virt-controller/watch/workload-updater"
)

// WithWorkloadUpdater enables the real workload updater and seeds a deployed
// KubeVirt resource with live migration enabled. The migration controller is
// not started, so migrations remain pending until a test advances their status.
func WithWorkloadUpdater() Option {
	return func(f *Framework) {
		f.workloadUpdates = true
	}
}

func (f *Framework) createWorkloadUpdateKubeVirt(ctx context.Context) {
	GinkgoHelper()
	kv, err := f.virtClient.KubeVirt(testNamespace).Create(ctx, &v1.KubeVirt{
		Name: "kubevirt", Namespace: testNamespace,
		Spec: v1.KubeVirtSpec{
			Configuration: *f.kvConfig.DeepCopy(),
			WorkloadUpdateStrategy: v1.KubeVirtWorkloadUpdateStrategy{
				WorkloadUpdateMethods: []v1.WorkloadUpdateMethod{v1.WorkloadUpdateMethodLiveMigrate},
			},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to create KubeVirt resource")
	payload, err := patch.New(patch.WithAdd("/status", v1.KubeVirtStatus{
		Phase: v1.KubeVirtPhaseDeployed,
	})).GeneratePayload()
	Expect(err).NotTo(HaveOccurred())
	_, err = f.virtClient.KubeVirt(kv.Namespace).PatchStatus(ctx, kv.Name, types.JSONPatchType, payload, metav1.PatchOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to mark KubeVirt deployed")
}

func (f *Framework) startWorkloadUpdater(
	factory controller.KubeInformerFactory, clusterConfig *virtconfig.ClusterConfig, recorder record.EventRecorder,
) {
	GinkgoHelper()
	var err error
	f.workloadUpdater, err = workloadupdater.NewWorkloadUpdateController(
		launcherImage, factory.VMI(), factory.KubeVirtPod(), factory.VirtualMachineInstanceMigration(),
		factory.KubeVirt(), recorder, f.virtClient, clusterConfig,
	)
	Expect(err).NotTo(HaveOccurred(), "failed to create workload updater")
	// Register handlers before informers start. Run waits for their caches to sync.
	f.wg.Go(func() { f.workloadUpdater.Run(f.ctx.Done()) })
}
