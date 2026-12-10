package framework

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubevirt.io/kubevirt/pkg/libvmi"
	vap "kubevirt.io/kubevirt/pkg/virt-operator/resource/generate/components/validatingadmissionpolicies"
)

// WithLibvirtValidatingAdmissionPolicies enables the default stack policies
// and bindings. They are disabled by default, independently of VM webhooks.
func WithLibvirtValidatingAdmissionPolicies() Option {
	return func(f *Framework) { f.libvirtPoliciesEnabled = true }
}

func (f *Framework) installLibvirtValidatingAdmissionPolicies() {
	GinkgoHelper()
	for _, policy := range vap.NewLibvirtValidatingAdmissionPolicies() {
		_, err := f.k8sClient.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(f.ctx, policy, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}
	for _, binding := range vap.NewLibvirtValidatingAdmissionPolicyBindings() {
		_, err := f.k8sClient.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(f.ctx, binding, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}
	// Creation does not imply admission caches have observed the binding. Probe
	// enforcement before returning, as framework startup does for VM webhooks.
	probe := libvmi.New(libvmi.WithMemoryRequest("128Mi"), libvmi.WithFilesystemContainerPath("share", "/data"))
	probe.Spec.Volumes[0].ContainerPath.ReadOnly = new(false)
	Eventually(func() error {
		_, err := f.virtClient.VirtualMachineInstance(testNamespace).Create(f.ctx, probe, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err
	}).WithTimeout(time.Minute).WithPolling(100 * time.Millisecond).Should(MatchError(ContainSubstring(vap.LibvirtReadOnlyMessage)))
}
