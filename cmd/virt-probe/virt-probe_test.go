// This file is part of the KubeVirt project
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// Copyright The KubeVirt Authors.

package main

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type fakeProbeClient struct {
	exitCode      int
	stdOut        string
	stdErr        string
	execErr       error
	guestAgentErr error
}

func (f fakeProbeClient) Exec(string, string, []string, int32) (int, string, string, error) {
	return f.exitCode, f.stdOut, f.stdErr, f.execErr
}

func (f fakeProbeClient) GuestPing(string, int32) error {
	return f.guestAgentErr
}

var _ = Describe("virt-probe", func() {
	DescribeTable("returns the guest agent ping result",
		func(pingErr error, expectedExitCode int) {
			p := probe{
				client:         fakeProbeClient{guestAgentErr: pingErr},
				domainName:     "domain",
				timeoutSeconds: 1,
			}

			Expect(p.guestAgentPing()).To(Equal(expectedExitCode))
		},
		Entry("failure on a ping error", errors.New("guest agent is unavailable"), 1),
		Entry("success", nil, 0),
	)

	DescribeTable("returns the exec result",
		func(guestExitCode int, execErr error, expectedExitCode int) {
			p := probe{
				client: fakeProbeClient{
					exitCode: guestExitCode,
					execErr:  execErr,
				},
				domainName:     "domain",
				timeoutSeconds: 1,
			}

			Expect(p.exec("command", nil)).To(Equal(expectedExitCode))
		},
		Entry("failure on an execution error", -1, errors.New("guest agent is unavailable"), 1),
		Entry("the guest exit code", 42, nil, 42),
	)
})
