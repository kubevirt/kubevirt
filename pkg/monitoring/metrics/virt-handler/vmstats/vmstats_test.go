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

package vmstats_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/emicklei/go-restful/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomock "go.uber.org/mock/gomock"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	v1 "kubevirt.io/api/core/v1"

	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/collector"
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler/vmstats"
	"kubevirt.io/kubevirt/pkg/testutils"
	"kubevirt.io/kubevirt/pkg/virt-config/featuregate"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/stats"
)

var _ = Describe("VMStats handler", func() {
	var (
		vmiStore cache.Store
		kvStore  cache.Store
		handler  *vmstats.VMStatsHandler
	)

	makeRequest := func(body string) *httptest.ResponseRecorder {
		httpReq, _ := http.NewRequest("POST", "/v1/vmstats", strings.NewReader(body))
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json")

		recorder := httptest.NewRecorder()

		ws := new(restful.WebService)
		ws.Route(ws.POST("/v1/vmstats").To(handler.GetVMStats).
			Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON))

		container := restful.NewContainer()
		container.Add(ws)
		container.ServeHTTP(recorder, httpReq)
		return recorder
	}

	enableFeatureGate := func() {
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
			Spec: v1.KubeVirtSpec{
				Configuration: v1.KubeVirtConfiguration{
					DeveloperConfiguration: &v1.DeveloperConfiguration{
						FeatureGates: []string{featuregate.VMStatsCollector},
					},
				},
			},
		})
	}

	disableFeatureGate := func() {
		testutils.UpdateFakeKubeVirtClusterConfig(kvStore, &v1.KubeVirt{
			Spec: v1.KubeVirtSpec{
				Configuration: v1.KubeVirtConfiguration{
					DeveloperConfiguration: &v1.DeveloperConfiguration{
						FeatureGates: []string{},
					},
				},
			},
		})
	}

	BeforeEach(func() {
		vmiStore = cache.NewStore(cache.DeletionHandlingMetaNamespaceKeyFunc)

		kv := &v1.KubeVirt{
			Name:      "kubevirt",
			Namespace: "kubevirt",
		}
		clusterConfig, _, store := testutils.NewFakeClusterConfigUsingKV(kv)
		kvStore = store

		handler = vmstats.NewVMStatsHandler(vmiStore, clusterConfig, collector.NewConcurrentCollector(1))
	})

	It("should return 403 when feature gate is disabled", func() {
		disableFeatureGate()
		recorder := makeRequest(`{"vmis":{"default/test-vm":{"domainStats":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusForbidden))
	})

	It("should return 400 when the body selects no VMIs", func() {
		enableFeatureGate()
		recorder := makeRequest(`{}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})

	It("should return 400 when a VMI requests no stats categories", func() {
		enableFeatureGate()
		recorder := makeRequest(`{"vmis":{"default/test-vm":{}}}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})

	It("should return 400 when allVMIs requests no stats categories", func() {
		enableFeatureGate()
		recorder := makeRequest(`{"allVMIs":{}}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})

	It("should report VMI not found on node for keys absent from the store", func() {
		enableFeatureGate()
		recorder := makeRequest(`{"vmis":{"default/missing-vm":{"domainStats":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/missing-vm":{"error":"VMI not found on node"}}`,
		))
	})

	It("should report stats not available for an on-node VMI with no socket", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "test-vm"))).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/test-vm":{"domainStats":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/test-vm":{"error":"stats not available: VMI socket not found or busy"}}`,
		))
	})

	It("should only report the VMI named in vmis when others are in the store", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "vm1"))).To(Succeed())
		Expect(vmiStore.Add(runningVMI("default", "vm2"))).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/vm1":{"domainStats":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/vm1":{"error":"stats not available: VMI socket not found or busy"}}`,
		))
	})

	It("should report per-VMI results when one requested VMI is on-node and another is not", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "on-node-vm"))).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/on-node-vm":{"domainStats":{}},"default/missing-vm":{"domainStats":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(`{"default/on-node-vm":{` +
			`"error":"stats not available: VMI socket not found or busy"},` +
			`"default/missing-vm":{"error":"VMI not found on node"}}`))
	})

	It("should report a result for every VMI in the store when allVMIs is set", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "vm1"))).To(Succeed())
		Expect(vmiStore.Add(runningVMI("tenant-a", "vm2"))).To(Succeed())

		recorder := makeRequest(`{"allVMIs":{"domainStats":{}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(`{"default/vm1":{` +
			`"error":"stats not available: VMI socket not found or busy"},"tenant-a/vm2":{` +
			`"error":"stats not available: VMI socket not found or busy"}}`))
	})

	It("should report an empty result set when allVMIs is set and the store is empty", func() {
		enableFeatureGate()
		recorder := makeRequest(`{"allVMIs":{"domainStats":{}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(`{}`))
	})

	It("should report both the allVMIs selection and a vmis key that is not on node", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "on-node-vm"))).To(Succeed())

		recorder := makeRequest(`{"allVMIs":{"domainStats":{}},"vmis":{"default/missing-vm":{"dirtyRate":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(`{"default/on-node-vm":{` +
			`"error":"stats not available: VMI socket not found or busy"},` +
			`"default/missing-vm":{"error":"VMI not found on node"}}`))
	})

	It("should refuse stats collection for a VMI that is not running", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(&v1.VirtualMachineInstance{
			Namespace: "default", Name: "scheduled-vm",
			Status: v1.VirtualMachineInstanceStatus{Phase: v1.Scheduled},
		})).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/scheduled-vm":{"dirtyRate":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/scheduled-vm":{"error":"VMI is not running"}}`,
		))
	})

	It("should refuse dirty rate collection for a VMI with an active migration", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(dirtyRateOptedIn(migratingVMI("default", "migrating-vm")))).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/migrating-vm":{"dirtyRate":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/migrating-vm":{"error":"dirty rate calculation conflicts with an active migration"}}`,
		))
	})

	It("should refuse dirty rate collection for a VMI that has not opted in", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "opted-out-vm"))).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/opted-out-vm":{"dirtyRate":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			fmt.Sprintf(`{"default/opted-out-vm":{"error":%q}}`, dirtyRateNotEnabledReason),
		))
	})

	It("should still collect other commands for a VMI that has not opted into dirty rate", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "opted-out-vm"))).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/opted-out-vm":{"domainStats":{},"dirtyRate":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/opted-out-vm":{"error":"stats not available: VMI socket not found or busy"}}`,
		))
	})

	It("should still collect other commands for a VMI with an active migration", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(migratingVMI("default", "migrating-vm"))).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/migrating-vm":{"domainStats":{},"guestGetLoad":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/migrating-vm":{"error":"stats not available: VMI socket not found or busy"}}`,
		))
	})

	It("should skip VMIs that are not running and still collect other commands from a migrating VMI", func() {
		enableFeatureGate()
		Expect(vmiStore.Add(runningVMI("default", "running-vm"))).To(Succeed())
		Expect(vmiStore.Add(&v1.VirtualMachineInstance{
			Namespace: "default", Name: "scheduled-vm",
			Status: v1.VirtualMachineInstanceStatus{Phase: v1.Scheduled},
		})).To(Succeed())
		Expect(vmiStore.Add(migratingVMI("default", "migrating-vm"))).To(Succeed())

		recorder := makeRequest(`{"allVMIs":{"domainStats":{},"dirtyRate":{}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(`{"default/running-vm":{` +
			`"error":"stats not available: VMI socket not found or busy"},"default/scheduled-vm":{` +
			`"error":"VMI is not running"},"default/migrating-vm":{` +
			`"error":"stats not available: VMI socket not found or busy"}}`))
	})

	It("should collect from a VMI whose migration already finished", func() {
		enableFeatureGate()
		now := metav1.Now()
		Expect(vmiStore.Add(&v1.VirtualMachineInstance{
			Namespace: "default", Name: "migrated-vm",
			Status: v1.VirtualMachineInstanceStatus{
				Phase: v1.Running,
				MigrationState: &v1.VirtualMachineInstanceMigrationState{
					StartTimestamp: &now,
					Completed:      true,
				},
			},
		})).To(Succeed())

		recorder := makeRequest(`{"vmis":{"default/migrated-vm":{"domainStats":{}}}}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(MatchJSON(
			`{"default/migrated-vm":{"error":"stats not available: VMI socket not found or busy"}}`,
		))
	})
})

var _ = Describe("PrepareVMStatsCollection", func() {
	migratingVMI := func() *v1.VirtualMachineInstance {
		now := metav1.Now()
		return dirtyRateOptedIn(&v1.VirtualMachineInstance{
			Status: v1.VirtualMachineInstanceStatus{
				Phase: v1.Running,
				MigrationState: &v1.VirtualMachineInstanceMigrationState{
					StartTimestamp: &now,
				},
			},
		})
	}

	optedOutVMI := func() *v1.VirtualMachineInstance {
		return &v1.VirtualMachineInstance{
			Status: v1.VirtualMachineInstanceStatus{Phase: v1.Running},
		}
	}

	It("drops only dirty rate when the VMI has not opted in and keeps the other commands", func() {
		req := &cmdv1.VMStatsRequest{
			DomainStats: &cmdv1.DomainStatsRequest{},
			DirtyRate:   &cmdv1.DirtyRateRequest{},
		}

		collect, skipped, vmiErr := vmstats.PrepareVMStatsCollection(optedOutVMI(), req)

		Expect(vmiErr).To(BeEmpty())
		Expect(skipped).To(Equal(map[string]string{stats.DirtyRateKey: dirtyRateNotEnabledReason}))
		Expect(collect.DirtyRate).To(BeNil())
		Expect(collect.DomainStats).ToNot(BeNil())
	})

	It("reports a VMI error when dirty rate is the only requested command and the VMI has not opted in", func() {
		req := &cmdv1.VMStatsRequest{DirtyRate: &cmdv1.DirtyRateRequest{}}

		collect, skipped, vmiErr := vmstats.PrepareVMStatsCollection(optedOutVMI(), req)

		Expect(collect).To(BeNil())
		Expect(skipped).To(BeEmpty())
		Expect(vmiErr).To(Equal(dirtyRateNotEnabledReason))
	})

	It("keeps dirty rate for an opted-in VMI that is not migrating", func() {
		req := &cmdv1.VMStatsRequest{DirtyRate: &cmdv1.DirtyRateRequest{}}

		collect, skipped, vmiErr := vmstats.PrepareVMStatsCollection(
			dirtyRateOptedIn(optedOutVMI()), req,
		)

		Expect(vmiErr).To(BeEmpty())
		Expect(skipped).To(BeEmpty())
		Expect(collect.DirtyRate).ToNot(BeNil())
	})

	It("does not require the opt-in for commands other than dirty rate", func() {
		req := &cmdv1.VMStatsRequest{DomainStats: &cmdv1.DomainStatsRequest{}}

		collect, skipped, vmiErr := vmstats.PrepareVMStatsCollection(optedOutVMI(), req)

		Expect(vmiErr).To(BeEmpty())
		Expect(skipped).To(BeEmpty())
		Expect(collect.DomainStats).ToNot(BeNil())
	})

	It("drops only dirty rate during an active migration and keeps the other commands", func() {
		req := &cmdv1.VMStatsRequest{
			DomainStats:  &cmdv1.DomainStatsRequest{},
			DirtyRate:    &cmdv1.DirtyRateRequest{},
			GuestGetLoad: &cmdv1.AgentLoadRequest{},
		}

		collect, skipped, vmiErr := vmstats.PrepareVMStatsCollection(migratingVMI(), req)

		Expect(vmiErr).To(BeEmpty())
		Expect(skipped).To(Equal(map[string]string{
			stats.DirtyRateKey: "dirty rate calculation conflicts with an active migration",
		}))
		Expect(collect.DirtyRate).To(BeNil())
		Expect(collect.DomainStats).ToNot(BeNil())
		Expect(collect.GuestGetLoad).ToNot(BeNil())
		Expect(req.DirtyRate).ToNot(BeNil())
	})

	It("reports a VMI error when dirty rate is the only requested command during migration", func() {
		req := &cmdv1.VMStatsRequest{DirtyRate: &cmdv1.DirtyRateRequest{}}

		collect, skipped, vmiErr := vmstats.PrepareVMStatsCollection(migratingVMI(), req)

		Expect(collect).To(BeNil())
		Expect(skipped).To(BeEmpty())
		Expect(vmiErr).To(Equal("dirty rate calculation conflicts with an active migration"))
	})

	It("records the skipped dirty rate command on the collected stats", func() {
		results := map[string]*vmstats.VMStatsResult{
			"default/migrating-vm": {
				Stats: &stats.VMStats{
					DomainStats: stats.DomainStats{Name: "default_migrating-vm"},
					Errors:      map[string]string{"guest-get-load": "agent not responding"},
				},
			},
		}
		vmstats.ApplySkippedCommands(results, map[string]map[string]string{
			"default/migrating-vm": {stats.DirtyRateKey: "dirty rate calculation conflicts with an active migration"},
		})

		Expect(results["default/migrating-vm"].Stats.DomainStats.Name).To(Equal("default_migrating-vm"))
		Expect(results["default/migrating-vm"].Stats.Errors).To(Equal(map[string]string{
			"guest-get-load":   "agent not responding",
			stats.DirtyRateKey: "dirty rate calculation conflicts with an active migration",
		}))
	})
})

func runningVMI(namespace, name string) *v1.VirtualMachineInstance {
	return &v1.VirtualMachineInstance{
		Namespace: namespace, Name: name,
		Status: v1.VirtualMachineInstanceStatus{Phase: v1.Running},
	}
}

func migratingVMI(namespace, name string) *v1.VirtualMachineInstance {
	now := metav1.Now()
	return &v1.VirtualMachineInstance{
		Namespace: namespace, Name: name,
		Status: v1.VirtualMachineInstanceStatus{
			Phase: v1.Running,
			MigrationState: &v1.VirtualMachineInstanceMigrationState{
				StartTimestamp: &now,
			},
		},
	}
}

// dirtyRateOptedIn marks vmi as having opted into dirty rate measurement, which
// is a precondition for any dirty rate collection.
func dirtyRateOptedIn(vmi *v1.VirtualMachineInstance) *v1.VirtualMachineInstance {
	if vmi.Annotations == nil {
		vmi.Annotations = map[string]string{}
	}
	vmi.Annotations[v1.ContinuousDirtyRateMetricAnnotation] = "true"
	return vmi
}

const dirtyRateNotEnabledReason = "dirty rate calculation is not enabled for this VMI, " +
	"set the kubevirt.io/continuous-dirty-rate-metric annotation to \"true\" to enable it"

var _ = Describe("ParseVMStatsRequestBody", func() {
	parse := func(body string) (*vmstats.VMStatsRequestBody, error) {
		httpReq, _ := http.NewRequest("POST", "/v1/vmstats", strings.NewReader(body))
		httpReq.Header.Set("Content-Type", "application/json")
		return vmstats.ParseVMStatsRequestBody(restful.NewRequest(httpReq))
	}

	It("should decode a per-VMI request map", func() {
		body, err := parse(`{"vmis":{"default/vm1":{"domainStats":{}},"default/vm2":{"dirtyRate":{}}}}`)
		Expect(err).ToNot(HaveOccurred())
		Expect(body.AllVMIs).To(BeNil())
		Expect(body.VMIs).To(HaveLen(2))
		Expect(body.VMIs["default/vm1"].DomainStats).ToNot(BeNil())
		Expect(body.VMIs["default/vm1"].DirtyRate).To(BeNil())
		Expect(body.VMIs["default/vm2"].DirtyRate).ToNot(BeNil())
		Expect(body.VMIs["default/vm2"].DomainStats).To(BeNil())
	})

	It("should decode the allVMIs selector", func() {
		body, err := parse(`{"allVMIs":{"domainStats":{}}}`)
		Expect(err).ToNot(HaveOccurred())
		Expect(body.AllVMIs).ToNot(BeNil())
		Expect(body.AllVMIs.DomainStats).ToNot(BeNil())
		Expect(body.VMIs).To(BeEmpty())
	})

	It("should return an error for malformed JSON", func() {
		_, err := parse(`{"vmis":`)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("VMStatsRequestBody validation", func() {
	It("should reject a body that selects neither allVMIs nor vmis", func() {
		Expect((&vmstats.VMStatsRequestBody{}).Validate()).ToNot(Succeed())
	})

	It("should reject an empty allVMIs request", func() {
		body := &vmstats.VMStatsRequestBody{AllVMIs: &cmdv1.VMStatsRequest{}}
		Expect(body.Validate()).ToNot(Succeed())
	})

	It("should reject an empty per-VMI request", func() {
		body := &vmstats.VMStatsRequestBody{VMIs: map[string]*cmdv1.VMStatsRequest{
			"default/vm1": {},
		}}
		Expect(body.Validate()).ToNot(Succeed())
	})

	It("should reject a nil per-VMI request", func() {
		body := &vmstats.VMStatsRequestBody{VMIs: map[string]*cmdv1.VMStatsRequest{
			"default/vm1": nil,
		}}
		Expect(body.Validate()).ToNot(Succeed())
	})

	It("should accept allVMIs on its own", func() {
		body := &vmstats.VMStatsRequestBody{AllVMIs: &cmdv1.VMStatsRequest{DomainStats: &cmdv1.DomainStatsRequest{}}}
		Expect(body.Validate()).To(Succeed())
	})

	It("should accept vmis on its own", func() {
		body := &vmstats.VMStatsRequestBody{VMIs: map[string]*cmdv1.VMStatsRequest{
			"default/vm1": {DomainStats: &cmdv1.DomainStatsRequest{}},
		}}
		Expect(body.Validate()).To(Succeed())
	})
})

var _ = Describe("VMStatsRequestBody resolution", func() {
	onNode := map[string]*v1.VirtualMachineInstance{
		"default/vm1":  {ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vm1"}},
		"tenant-a/vm2": {ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "vm2"}},
	}

	It("should request allVMIs stats for every VMI in the snapshot", func() {
		allVMIs := &cmdv1.VMStatsRequest{DomainStats: &cmdv1.DomainStatsRequest{}}
		requests := (&vmstats.VMStatsRequestBody{AllVMIs: allVMIs}).Resolve(onNode)

		Expect(requests).To(HaveLen(2))
		Expect(requests["default/vm1"]).To(Equal(allVMIs))
		Expect(requests["tenant-a/vm2"]).To(Equal(allVMIs))
	})

	It("should let an explicit vmis entry override the allVMIs request", func() {
		override := &cmdv1.VMStatsRequest{DirtyRate: &cmdv1.DirtyRateRequest{}}
		requests := (&vmstats.VMStatsRequestBody{
			AllVMIs: &cmdv1.VMStatsRequest{DomainStats: &cmdv1.DomainStatsRequest{}},
			VMIs:    map[string]*cmdv1.VMStatsRequest{"default/vm1": override},
		}).Resolve(onNode)

		Expect(requests).To(HaveLen(2))
		Expect(requests["default/vm1"]).To(Equal(override))
		Expect(requests["tenant-a/vm2"].DomainStats).ToNot(BeNil())
	})

	It("should keep a vmis key that is absent from the snapshot", func() {
		requests := (&vmstats.VMStatsRequestBody{VMIs: map[string]*cmdv1.VMStatsRequest{
			"default/missing-vm": {DomainStats: &cmdv1.DomainStatsRequest{}},
		}}).Resolve(onNode)

		Expect(requests).To(HaveLen(1))
		Expect(requests).To(HaveKey("default/missing-vm"))
	})

	It("should only resolve the VMIs named in vmis when allVMIs is unset", func() {
		requests := (&vmstats.VMStatsRequestBody{VMIs: map[string]*cmdv1.VMStatsRequest{
			"default/vm1": {DomainStats: &cmdv1.DomainStatsRequest{}},
		}}).Resolve(onNode)

		Expect(requests).To(HaveLen(1))
		Expect(requests).To(HaveKey("default/vm1"))
	})
})

var _ = Describe("VMStatsScraper", func() {
	var (
		ctrl       *gomock.Controller
		mockClient *cmdclient.MockLauncherClient
	)

	newVMI := func(namespace, name string) *v1.VirtualMachineInstance {
		return &v1.VirtualMachineInstance{
			Namespace: namespace,
			Name:      name,
			UID:       types.UID(fmt.Sprintf("uid-%s-%s", namespace, name)),
		}
	}

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockClient = cmdclient.NewMockLauncherClient(ctrl)
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("should collect stats using the request configured for the VMI", func() {
		expectedStats := &stats.VMStats{
			DomainStats: stats.DomainStats{
				Name: "default_test-vm",
				UUID: "test-uuid",
			},
		}

		mockClient.EXPECT().GetVMStats(gomock.Any()).DoAndReturn(
			func(req *cmdv1.VMStatsRequest) (*stats.VMStats, error) {
				Expect(req.DomainStats).ToNot(BeNil())
				Expect(req.DirtyRate).To(BeNil())
				Expect(req.GuestGetLoad).To(BeNil())
				return expectedStats, nil
			},
		)
		mockClient.EXPECT().Close()

		requests := map[string]*cmdv1.VMStatsRequest{
			"default/test-vm": {DomainStats: &cmdv1.DomainStatsRequest{}},
		}
		scraper := vmstats.NewVMStatsScraper(1, func(socketFile string) (cmdclient.LauncherClient, error) {
			return mockClient, nil
		}, requests)

		scraper.Scrape("/some/socket", newVMI("default", "test-vm"))
		scraper.Complete()

		results := scraper.GetValues()
		Expect(results).To(HaveLen(1))
		Expect(results).To(HaveKey("default/test-vm"))
		Expect(results["default/test-vm"].Stats.DomainStats.Name).To(Equal("default_test-vm"))
		Expect(results["default/test-vm"].Error).To(BeEmpty())
	})

	It("should send each VMI its own request", func() {
		ctrl2 := gomock.NewController(GinkgoT())
		mockClient2 := cmdclient.NewMockLauncherClient(ctrl2)

		mockClient.EXPECT().GetVMStats(gomock.Any()).DoAndReturn(
			func(req *cmdv1.VMStatsRequest) (*stats.VMStats, error) {
				Expect(req.DomainStats).ToNot(BeNil())
				Expect(req.DirtyRate).To(BeNil())
				return &stats.VMStats{DomainStats: stats.DomainStats{Name: "default_vm1"}}, nil
			},
		)
		mockClient.EXPECT().Close()
		mockClient2.EXPECT().GetVMStats(gomock.Any()).DoAndReturn(
			func(req *cmdv1.VMStatsRequest) (*stats.VMStats, error) {
				Expect(req.DirtyRate).ToNot(BeNil())
				Expect(req.DomainStats).To(BeNil())
				return &stats.VMStats{DomainStats: stats.DomainStats{Name: "default_vm2"}}, nil
			},
		)
		mockClient2.EXPECT().Close()

		requests := map[string]*cmdv1.VMStatsRequest{
			"default/vm1": {DomainStats: &cmdv1.DomainStatsRequest{}},
			"default/vm2": {DirtyRate: &cmdv1.DirtyRateRequest{}},
		}
		callCount := 0
		scraper := vmstats.NewVMStatsScraper(2, func(socketFile string) (cmdclient.LauncherClient, error) {
			callCount++
			if socketFile == "/socket/1" {
				return mockClient, nil
			}
			return mockClient2, nil
		}, requests)

		scraper.Scrape("/socket/1", newVMI("default", "vm1"))
		scraper.Scrape("/socket/2", newVMI("default", "vm2"))
		scraper.Complete()

		results := scraper.GetValues()
		Expect(results).To(HaveLen(2))
		Expect(results["default/vm1"].Error).To(BeEmpty())
		Expect(results["default/vm2"].Error).To(BeEmpty())

		ctrl2.Finish()
	})

	It("should report an error when no request is configured for the VMI", func() {
		scraper := vmstats.NewVMStatsScraper(1, func(socketFile string) (cmdclient.LauncherClient, error) {
			Fail("newClient should not be called when no request is configured")
			return nil, nil
		}, map[string]*cmdv1.VMStatsRequest{})

		scraper.Scrape("/some/socket", newVMI("default", "test-vm"))
		scraper.Complete()

		results := scraper.GetValues()
		Expect(results).To(HaveLen(1))
		Expect(results["default/test-vm"].Stats).To(BeNil())
		Expect(results["default/test-vm"].Error).To(Equal("no stats request configured for VMI"))
	})

	It("should keep the collected stats when only some commands failed", func() {
		partialStats := &stats.VMStats{
			DomainStats:  stats.DomainStats{Name: "default_test-vm"},
			GuestGetLoad: "load-data",
			Errors:       map[string]string{"guest-get-devices": "guest agent command failed"},
		}

		mockClient.EXPECT().GetVMStats(gomock.Any()).Return(partialStats, nil)
		mockClient.EXPECT().Close()

		requests := map[string]*cmdv1.VMStatsRequest{
			"default/test-vm": {DomainStats: &cmdv1.DomainStatsRequest{}},
		}
		scraper := vmstats.NewVMStatsScraper(1, func(socketFile string) (cmdclient.LauncherClient, error) {
			return mockClient, nil
		}, requests)

		scraper.Scrape("/some/socket", newVMI("default", "test-vm"))
		scraper.Complete()

		result := scraper.GetValues()["default/test-vm"]
		Expect(result.Error).To(BeEmpty())
		Expect(result.Stats.DomainStats.Name).To(Equal("default_test-vm"))
		Expect(result.Stats.GuestGetLoad).To(Equal("load-data"))
		Expect(result.Stats.Errors).To(HaveKey("guest-get-devices"))
	})

	It("should report error when gRPC call fails", func() {
		mockClient.EXPECT().GetVMStats(gomock.Any()).Return(nil, fmt.Errorf("gRPC connection failed"))
		mockClient.EXPECT().Close()

		requests := map[string]*cmdv1.VMStatsRequest{
			"default/test-vm": {DomainStats: &cmdv1.DomainStatsRequest{}},
		}
		scraper := vmstats.NewVMStatsScraper(1, func(socketFile string) (cmdclient.LauncherClient, error) {
			return mockClient, nil
		}, requests)

		scraper.Scrape("/some/socket", newVMI("default", "test-vm"))
		scraper.Complete()

		results := scraper.GetValues()
		Expect(results).To(HaveLen(1))
		Expect(results["default/test-vm"].Stats).To(BeNil())
		Expect(results["default/test-vm"].Error).To(Equal("gRPC connection failed"))
	})

	It("should report error when client creation fails", func() {
		requests := map[string]*cmdv1.VMStatsRequest{
			"default/test-vm": {DomainStats: &cmdv1.DomainStatsRequest{}},
		}
		scraper := vmstats.NewVMStatsScraper(1, func(socketFile string) (cmdclient.LauncherClient, error) {
			return nil, fmt.Errorf("socket not found")
		}, requests)

		scraper.Scrape("/some/socket", newVMI("default", "test-vm"))
		scraper.Complete()

		results := scraper.GetValues()
		Expect(results).To(HaveLen(1))
		Expect(results["default/test-vm"].Stats).To(BeNil())
		Expect(results["default/test-vm"].Error).To(Equal("socket not found"))
	})
})
