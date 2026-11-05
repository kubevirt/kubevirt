/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package rest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/emicklei/go-restful/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	k8sv1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"

	"kubevirt.io/kubevirt/pkg/apimachinery/patch"
	"kubevirt.io/kubevirt/pkg/hibernation"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
)

var _ = Describe("Hibernation subresources", func() {
	const vmName = "testvm"

	var (
		request       *restful.Request
		recorder      *httptest.ResponseRecorder
		response      *restful.Response
		vmClient      *kubecli.MockVirtualMachineInterface
		vmiClient     *kubecli.MockVirtualMachineInstanceInterface
		app           *SubresourceAPIApp
		vm            *v1.VirtualMachine
		vmi           *v1.VirtualMachineInstance
		statusOps     []patch.PatchOperation
		statusPatches [][]patch.PatchOperation
		specPatch     []byte
		specPatchErr  error
		// onStatusPatch is called once a status patch was applied, e.g. to change the VM behind the handler.
		onStatusPatch func()
		// onGet is called once the VM was read.
		onGet func()

		kv = &v1.KubeVirt{
			ObjectMeta: metav1.ObjectMeta{Name: "kubevirt", Namespace: "kubevirt"},
			Spec: v1.KubeVirtSpec{Configuration: v1.KubeVirtConfiguration{
				DeveloperConfiguration: &v1.DeveloperConfiguration{},
			}},
		}
	)

	config, _, kvStore := testutils.NewFakeClusterConfigUsingKV(kv)

	enableGate := func() {
		kvConfig := kv.DeepCopy()
		kvConfig.Spec.Configuration.DeveloperConfiguration.FeatureGates = []string{featuregate.VMHibernation, featuregate.UtilityVolumesGate}
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kvConfig)
	}

	BeforeEach(func() {
		request = restful.NewRequest(&http.Request{})
		request.PathParameters()["name"] = vmName
		request.PathParameters()["namespace"] = metav1.NamespaceDefault
		recorder = httptest.NewRecorder()
		response = restful.NewResponse(recorder)

		ctrl := gomock.NewController(GinkgoT())
		virtClient := kubecli.NewMockKubevirtClient(ctrl)
		vmClient = kubecli.NewMockVirtualMachineInterface(ctrl)
		vmiClient = kubecli.NewMockVirtualMachineInstanceInterface(ctrl)
		virtClient.EXPECT().VirtualMachine(metav1.NamespaceDefault).Return(vmClient).AnyTimes()
		virtClient.EXPECT().VirtualMachineInstance(metav1.NamespaceDefault).Return(vmiClient).AnyTimes()
		app = NewSubresourceAPIApp(virtClient, nil, nil, 0, nil, config)

		vm = &v1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: vmName, Namespace: metav1.NamespaceDefault, UID: "vm-uid"},
			Spec: v1.VirtualMachineSpec{
				RunStrategy: new(v1.RunStrategyAlways),
				Template:    &v1.VirtualMachineInstanceTemplateSpec{},
			},
			Status: v1.VirtualMachineStatus{Created: true},
		}
		vmi = &v1.VirtualMachineInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name: vmName, Namespace: metav1.NamespaceDefault, UID: "vmi-uid",
				OwnerReferences: []metav1.OwnerReference{{UID: vm.UID}},
			},
			Status: v1.VirtualMachineInstanceStatus{Phase: v1.Running},
		}
		statusOps = nil
		statusPatches = nil
		specPatch = nil
		specPatchErr = nil
		onStatusPatch = func() {}
		onGet = func() {}

		// apply applies a patch to vm like the API server.
		apply := func(body []byte, options metav1.PatchOptions) (*v1.VirtualMachine, error) {
			decoded, err := jsonpatch.DecodePatch(body)
			Expect(err).ToNot(HaveOccurred())
			current, err := json.Marshal(vm)
			Expect(err).ToNot(HaveOccurred())
			patched, err := decoded.Apply(current)
			if err != nil {
				return nil, k8serrors.NewGenericServerResponse(http.StatusUnprocessableEntity, "", schema.GroupResource{}, "", err.Error(), 0, false)
			}
			updated := &v1.VirtualMachine{}
			Expect(json.Unmarshal(patched, updated)).To(Succeed())
			if len(options.DryRun) == 0 {
				vm = updated
			}
			return updated, nil
		}

		vmClient.EXPECT().Get(context.Background(), vmName, gomock.Any()).DoAndReturn(
			func(context.Context, string, metav1.GetOptions) (*v1.VirtualMachine, error) {
				defer onGet()
				return vm.DeepCopy(), nil
			}).AnyTimes()
		vmiClient.EXPECT().Get(context.Background(), vmName, gomock.Any()).DoAndReturn(
			func(context.Context, string, metav1.GetOptions) (*v1.VirtualMachineInstance, error) { return vmi, nil }).AnyTimes()
		vmClient.EXPECT().PatchStatus(context.Background(), vmName, types.JSONPatchType, gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, _ types.PatchType, body []byte, options metav1.PatchOptions) (*v1.VirtualMachine, error) {
				statusOps = nil
				Expect(json.Unmarshal(body, &statusOps)).To(Succeed())
				statusPatches = append(statusPatches, statusOps)
				updated, err := apply(body, options)
				onStatusPatch()
				return updated, err
			}).AnyTimes()
		vmClient.EXPECT().Patch(context.Background(), vmName, types.JSONPatchType, gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ string, _ types.PatchType, body []byte, options metav1.PatchOptions, _ ...string) (*v1.VirtualMachine, error) {
				specPatch = body
				if specPatchErr != nil {
					return nil, specPatchErr
				}
				return apply(body, options)
			}).AnyTimes()
	})

	AfterEach(func() {
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, kv)
	})

	opPaths := func() []string {
		var paths []string
		for _, op := range statusOps {
			paths = append(paths, op.Op+" "+op.Path)
		}
		return paths
	}

	It("should be rejected without the feature gate", func() {
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})

	It("should request the hibernation and halt a VM that always runs", func() {
		enableGate()
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusAccepted))
		Expect(opPaths()).To(Equal([]string{"test /status/savedState", "add /status/savedState", "test /status/stateChangeRequests"}))
		state, ok := statusOps[1].Value.(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(state).To(HaveKeyWithValue("phase", string(v1.HibernationPending)))
		Expect(state).To(HaveKeyWithValue("sourceUID", "vmi-uid"))
		Expect(state).To(HaveKeyWithValue("runStrategy", string(v1.RunStrategyAlways)), "a cancel restores it")
		Expect(state).To(HaveKeyWithValue("claimName", HavePrefix(hibernation.ClaimName(vmName, "vmi-uid", "")+"-")))
		Expect(string(specPatch)).To(ContainSubstring(`"value":"Halted"`))
	})

	It("should request the hibernation together with a stop for a manually run VM", func() {
		enableGate()
		vm.Spec.RunStrategy = new(v1.RunStrategyManual)
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusAccepted))
		Expect(opPaths()).To(Equal([]string{
			"test /status/savedState", "add /status/savedState",
			"test /status/stateChangeRequests", "add /status/stateChangeRequests",
		}))
		Expect(specPatch).To(BeNil())
	})

	DescribeTable("should stop the VM the way its run strategy asks for", func(runStrategy v1.VirtualMachineRunStrategy, specHalted bool) {
		enableGate()
		vm.Spec.RunStrategy = new(runStrategy)
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusAccepted))
		state, ok := statusOps[1].Value.(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(state).To(HaveKeyWithValue("runStrategy", string(runStrategy)))
		Expect(state).To(HaveKey("requestTimestamp"))
		if specHalted {
			Expect(string(specPatch)).To(ContainSubstring(`"value":"Halted"`))
			return
		}
		Expect(specPatch).To(BeNil())
		Expect(statusOps).To(HaveLen(4))
		requests, err := json.Marshal(statusOps[3].Value)
		Expect(err).ToNot(HaveOccurred())
		Expect(string(requests)).To(ContainSubstring(`"kubevirt.io/hibernation":"`+state["claimName"].(string)+`"`), "the stop request of the hibernation is marked")
	},
		Entry("Always", v1.RunStrategyAlways, true),
		Entry("Once", v1.RunStrategyOnce, true),
		Entry("Manual", v1.RunStrategyManual, false),
		Entry("RerunOnFailure", v1.RunStrategyRerunOnFailure, false),
	)

	It("should withdraw a request whose stop failed, without testing what the controller added", func() {
		enableGate()
		specPatchErr = fmt.Errorf("admission webhook timed out")
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusInternalServerError))
		Expect(statusPatches).To(HaveLen(2))
		var paths []string
		for _, op := range statusPatches[1] {
			paths = append(paths, op.Op+" "+op.Path)
		}
		Expect(paths).To(Equal([]string{
			"test /status/savedState/phase", "test /status/savedState/claimName", "test /status/savedState/sourceUID",
			"add /status/savedState/discard",
		}))
	})

	DescribeTable("should not stop a VM whose hibernation did not stay requested", func(change func(), useRunning bool) {
		enableGate()
		if useRunning {
			vm.Spec.RunStrategy, vm.Spec.Running = nil, new(true)
		}
		onStatusPatch = func() {
			onStatusPatch = func() {}
			change()
		}
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusConflict), recorder.Body.String())
		Expect(vm.RunStrategy()).To(Equal(v1.RunStrategyAlways))
	},
		Entry("after a start cancelled it", func() { vm.Status.SavedState.Discard = true }, false),
		Entry("after a start cancelled it, with spec.running", func() { vm.Status.SavedState.Discard = true }, true),
		Entry("after the VM controller failed it", func() { vm.Status.SavedState.Phase = v1.HibernationFailed }, false),
		Entry("after the VM controller forgot it", func() { vm.Status.SavedState = nil }, false),
		Entry("after another request replaced it", func() { vm.Status.SavedState.ClaimName = "other" }, false),
	)

	It("should change nothing with a dry run", func() {
		enableGate()
		request.Request.Body = io.NopCloser(strings.NewReader(`{"dryRun":["All"]}`))
		before := vm.DeepCopy()
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusAccepted), recorder.Body.String())
		Expect(specPatch).ToNot(BeNil())
		Expect(vm).To(Equal(before))
	})

	It("should reject a VM that is not running", func() {
		enableGate()
		vmi.Status.Phase = v1.Scheduled
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(statusOps).To(BeEmpty())
	})

	DescribeTable("should not replace a pending restart", func(runStrategy v1.VirtualMachineRunStrategy, late bool) {
		enableGate()
		vm.Spec.RunStrategy = new(runStrategy)
		restart := []v1.VirtualMachineStateChangeRequest{{Action: v1.StopRequest, UID: new(vmi.UID)}, {Action: v1.StartRequest}}
		if late {
			onGet = func() { vm.Status.StateChangeRequests = restart }
		} else {
			vm.Status.StateChangeRequests = restart
		}
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusConflict), recorder.Body.String())
		Expect(vm.Status.StateChangeRequests).To(Equal(restart))
		Expect(vm.Status.SavedState).To(BeNil())
		Expect(specPatch).To(BeNil())
	},
		Entry("of a Manual VM", v1.RunStrategyManual, false),
		Entry("of a VM that always runs", v1.RunStrategyAlways, false),
		Entry("of a Manual VM, accepted after it was read", v1.RunStrategyManual, true),
		Entry("of a VM that always runs, accepted after it was read", v1.RunStrategyAlways, true),
	)

	It("should reject a halted VM", func() {
		enableGate()
		vm.Spec.RunStrategy = new(v1.RunStrategyHalted)
		app.HibernateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
	})

	It("should discard a saved state", func() {
		vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved, ClaimName: "state"}
		app.DiscardSavedStateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusAccepted))
		Expect(opPaths()).To(Equal([]string{
			"test /status/savedState/phase", "test /status/savedState/claimName", "add /status/savedState/discard",
		}))
	})

	It("should cancel a pending hibernation", func() {
		vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationPending, ClaimName: "state"}
		app.DiscardSavedStateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusAccepted))
		Expect(opPaths()).To(Equal([]string{
			"test /status/savedState/phase", "test /status/savedState/claimName", "add /status/savedState/discard",
		}))
	})

	It("should not cancel a hibernation whose state is being saved", func() {
		vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationSaving, ClaimName: "state"}
		app.DiscardSavedStateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(recorder.Body.String()).To(ContainSubstring("cannot be cancelled anymore"))
	})

	DescribeTable("should discard a saved state", func(phase v1.VirtualMachineSavedStatePhase) {
		vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: phase, ClaimName: "state"}
		app.DiscardSavedStateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusAccepted))
		Expect(opPaths()).To(ContainElement("add /status/savedState/discard"))
	},
		Entry("whose restore failed, to boot the VM", v1.HibernationRestoreFailed),
		Entry("while a VMI waits to resume from it", v1.HibernationRestoring),
	)

	Context("starting a hibernating VM", func() {
		BeforeEach(func() {
			enableGate()
			vm.Spec.RunStrategy = new(v1.RunStrategyHalted)
		})

		It("should cancel a pending hibernation", func() {
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationPending, ClaimName: "state", SourceUID: vmi.UID}
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted))
			Expect(opPaths()).To(Equal([]string{
				"test /status/savedState/phase", "test /status/savedState/claimName", "add /status/savedState/discard",
			}))
			Expect(specPatch).To(BeNil(), "the controller restores the run strategy")
		})

		It("should refuse while the state is being saved", func() {
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationSaving, ClaimName: "state", SourceUID: vmi.UID}
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			Expect(recorder.Body.String()).To(ContainSubstring("start it once it is hibernated"))
			Expect(statusOps).To(BeEmpty())
		})

		It("should retry to resume a halted VM whose resume failed", func() {
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "corrupt"}
			vmi.Status.Phase = v1.Failed
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted))
			Expect(opPaths()).To(Equal([]string{
				"test /status/savedState/phase", "test /status/savedState/claimName",
				"replace /status/savedState/phase", "add /status/savedState/message",
			}))
			Expect(statusOps[2].Value).To(Equal(string(v1.HibernationSaved)))
			Expect(string(specPatch)).To(ContainSubstring(`"value":"Always"`))
		})

		It("should retry to resume a VM that always runs without touching its spec", func() {
			vm.Spec.RunStrategy = new(v1.RunStrategyAlways)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "corrupt"}
			vmi.Status.Phase = v1.Failed
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted))
			Expect(opPaths()).To(ContainElement("replace /status/savedState/phase"))
			Expect(specPatch).To(BeNil())
		})

		DescribeTable("should retry to resume a VM whose run strategy starts it on its own", func(runStrategy v1.VirtualMachineRunStrategy) {
			vm.Spec.RunStrategy = new(runStrategy)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{
				Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "corrupt", RunStrategy: new(runStrategy), RestoreUID: vmi.UID,
			}
			vmi.Status.Phase = v1.Failed
			vmi.Spec.SavedStateSource = &v1.SavedStateSource{ClaimName: "state"}
			vmi.Status.SavedState = &v1.VirtualMachineInstanceSavedStateStatus{Phase: v1.SavedStateRestoreFailed}
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted), recorder.Body.String())
			Expect(opPaths()).To(Equal([]string{
				"test /status/savedState/phase", "test /status/savedState/claimName",
				"replace /status/savedState/phase", "add /status/savedState/message",
				"test /status/savedState/restoreUID", "remove /status/savedState/restoreUID",
				"add /status/savedState/supersededUID",
				"test /status/stateChangeRequests", "add /status/stateChangeRequests",
			}))
			Expect(statusOps[2].Value).To(Equal(string(v1.HibernationSaved)))
			Expect(statusOps[4].Value).To(Equal(string(vmi.UID)))
			Expect(statusOps[6].Value).To(Equal(string(vmi.UID)), "the VM controller replaces only the VMI the retry superseded")
			Expect(specPatch).To(BeNil(), "the VM controller replaces the failed VMI and resumes")
		},
			Entry("Always", v1.RunStrategyAlways),
			Entry("RerunOnFailure", v1.RunStrategyRerunOnFailure),
			Entry("Once", v1.RunStrategyOnce),
		)

		DescribeTable("should start a VM whose resume is retried with the options of the start", func(runStrategy v1.VirtualMachineRunStrategy, pending ...v1.VirtualMachineStateChangeRequest) {
			vm.Spec.RunStrategy = new(runStrategy)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "timed out"}
			if len(pending) > 0 {
				vm.Status.StateChangeRequests = pending
			}
			vmi = &v1.VirtualMachineInstance{}
			request.Request.Body = io.NopCloser(strings.NewReader(`{"paused":true}`))
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted), recorder.Body.String())
			Expect(vm.Status.SavedState.Phase).To(Equal(v1.HibernationSaved))
			Expect(vm.Status.StateChangeRequests).To(Equal([]v1.VirtualMachineStateChangeRequest{{
				Action: v1.StartRequest, Data: map[string]string{v1.StartRequestDataPausedKey: v1.StartRequestDataPausedTrue},
			}}))
		},
			Entry("Always", v1.RunStrategyAlways),
			Entry("RerunOnFailure", v1.RunStrategyRerunOnFailure),
			Entry("RerunOnFailure, with the start request of the VM controller", v1.RunStrategyRerunOnFailure, v1.VirtualMachineStateChangeRequest{Action: v1.StartRequest}),
			Entry("Once", v1.RunStrategyOnce),
		)

		DescribeTable("should change nothing when it refuses the start", func(change func()) {
			vm.Spec.RunStrategy = new(v1.RunStrategyAlways)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "timed out"}
			change()
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			Expect(statusPatches).To(BeEmpty())
		},
			Entry("of a VM that runs", func() { vmi.Status.Phase = v1.Running }),
			Entry("of a VM that needs a manual recovery", func() {
				vmi.Status.Phase = v1.Failed
				vm.Status.Conditions = []v1.VirtualMachineCondition{{Type: v1.VirtualMachineManualRecoveryRequired, Status: k8sv1.ConditionTrue}}
			}),
		)

		It("should supersede no VMI that did not fail to resume from the saved state", func() {
			vm.Spec.RunStrategy = new(v1.RunStrategyOnce)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "corrupt", RestoreUID: "earlier-uid"}
			vmi.Status.Phase = v1.Failed
			vm.Status.SavedState.RestoreUID = ""
			vmi.Spec.SavedStateSource = &v1.SavedStateSource{ClaimName: "earlier-state"}
			vmi.Status.SavedState = &v1.VirtualMachineInstanceSavedStateStatus{Phase: v1.SavedStateRestoreFailed}
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted), recorder.Body.String())
			Expect(opPaths()).ToNot(ContainElement("add /status/savedState/supersededUID"))
		})

		It("should supersede the VMI that failed to resume while it terminates", func() {
			vm.Spec.RunStrategy = new(v1.RunStrategyOnce)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "corrupt", RestoreUID: vmi.UID}
			vmi.Status.Phase = v1.Failed
			vmi.DeletionTimestamp = new(metav1.Now())
			vmi.Spec.SavedStateSource = &v1.SavedStateSource{ClaimName: "state"}
			vmi.Status.SavedState = &v1.VirtualMachineInstanceSavedStateStatus{Phase: v1.SavedStateRestoreFailed}
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted), recorder.Body.String())
			Expect(vm.Status.SavedState.SupersededUID).To(Equal(vmi.UID), "the VM controller must not record its failure again")
		})

		It("should retry to resume a manually run VM with a start request", func() {
			vm.Spec.RunStrategy = new(v1.RunStrategyManual)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "corrupt"}
			vmi.Status.Phase = v1.Failed
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted), recorder.Body.String())
			Expect(statusPatches).To(HaveLen(1), "the retry and the start are one patch")
			Expect(vm.Status.SavedState.Phase).To(Equal(v1.HibernationSaved))
			Expect(vm.Status.StateChangeRequests).To(ConsistOf(HaveField("Action", v1.StartRequest)))
		})

		DescribeTable("should not retry to resume while the VM is being stopped", func(runStrategy v1.VirtualMachineRunStrategy) {
			vm.Spec.RunStrategy = new(runStrategy)
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationRestoreFailed, ClaimName: "state", Message: "corrupt"}
			vm.Status.StateChangeRequests = []v1.VirtualMachineStateChangeRequest{{Action: v1.StopRequest, UID: new(vmi.UID)}}
			vmi.Status.Phase = v1.Failed
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusConflict), recorder.Body.String())
			Expect(statusPatches).To(BeEmpty())
		},
			Entry("Manual", v1.RunStrategyManual),
			Entry("RerunOnFailure", v1.RunStrategyRerunOnFailure),
		)

		It("should resume a hibernated VM with its run strategy Once", func() {
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved, ClaimName: "state", SourceUID: vmi.UID, RunStrategy: new(v1.RunStrategyOnce)}
			vmi.Status.Phase = v1.Succeeded
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted))
			Expect(string(specPatch)).To(ContainSubstring(`"value":"Once"`), "a resumed Once VM must not become Always")
		})

		It("should resume a hibernated VM as usual", func() {
			vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: v1.HibernationSaved, ClaimName: "state", SourceUID: vmi.UID}
			vmi.Status.Phase = v1.Succeeded
			app.StartVMRequestHandler(request, response)
			Expect(recorder.Code).To(Equal(http.StatusAccepted))
			Expect(string(specPatch)).To(ContainSubstring(`"value":"Always"`))
		})
	})

	DescribeTable("should refuse to stop a hibernating VM", func(phase v1.VirtualMachineSavedStatePhase) {
		enableGate()
		vm.Spec.RunStrategy = new(v1.RunStrategyManual)
		vm.Status.SavedState = &v1.VirtualMachineSavedState{Phase: phase, ClaimName: "state", SourceUID: vmi.UID}
		app.StopVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(recorder.Body.String()).To(ContainSubstring("is hibernating"))
	},
		Entry("Pending", v1.HibernationPending),
		Entry("Saving", v1.HibernationSaving),
	)

	It("should not discard a missing saved state", func() {
		app.DiscardSavedStateVMRequestHandler(request, response)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
	})
})
