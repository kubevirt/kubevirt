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

package cmdclient

import (
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	k8serrors "k8s.io/apimachinery/pkg/util/errors"

	com "kubevirt.io/kubevirt/pkg/handler-launcher-com"
	cmdv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/cmd/v1"
)

var _ = Describe("handleError", func() {
	It("should reconstruct the VSOCK hotplug sentinel from the error reason", func() {
		response := &cmdv1.Response{
			Success:     false,
			Message:     "attaching VSOCK device failed",
			ErrorReason: com.VSOCKHotplugFailedReason,
		}

		err := handleError(nil, "SyncVMI", response)
		Expect(err).To(MatchError(ContainSubstring("attaching VSOCK device failed")))
		Expect(errors.Is(err, com.ErrVSOCKHotplugFailed)).To(BeTrue())
	})

	It("should preserve the sentinel through the tolerated-features aggregate", func() {
		response := &cmdv1.Response{
			Success:     false,
			Message:     "attaching VSOCK device failed",
			ErrorReason: com.VSOCKHotplugFailedReason,
		}

		err := handleError(nil, "SyncVMI", response)
		aggregate := k8serrors.NewAggregate([]error{err, fmt.Errorf("unrelated")})
		Expect(errors.Is(aggregate, com.ErrVSOCKHotplugFailed)).To(BeTrue())
	})

	It("should retain the generic handling for unknown or absent reasons", func() {
		known := handleError(nil, "SyncVMI", &cmdv1.Response{
			Success:     false,
			Message:     "some failure",
			ErrorReason: "SomethingElse",
		})
		Expect(known).To(MatchError(ContainSubstring("server error. command SyncVMI failed")))

		absent := handleError(nil, "SyncVMI", &cmdv1.Response{
			Success: false,
			Message: "some failure",
		})
		Expect(absent).To(MatchError(ContainSubstring("server error. command SyncVMI failed")))

		Expect(handleError(nil, "SyncVMI", &cmdv1.Response{Success: true})).To(Succeed())
	})

	It("should prefer gRPC errors over in-band responses", func() {
		response := &cmdv1.Response{
			Success:     false,
			Message:     "attaching VSOCK device failed",
			ErrorReason: com.VSOCKHotplugFailedReason,
		}

		// A non-OK gRPC status takes precedence over the response body.
		err := handleError(status.Error(codes.Internal, "boom"), "SyncVMI", response)
		Expect(err).To(MatchError(ContainSubstring("boom")))
	})
})
