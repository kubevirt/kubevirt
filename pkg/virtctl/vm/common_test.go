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

package vm_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/spf13/cobra"

	"kubevirt.io/kubevirt/pkg/virtctl/vm"
)

var _ = Describe("Command usage examples", func() {
	It("should document the bulk arguments only for the commands that accept them", func() {
		bulkCommands := []*cobra.Command{
			vm.NewStartCommand(),
			vm.NewStopCommand(),
			vm.NewRestartCommand(),
		}
		for _, cmd := range bulkCommands {
			Expect(cmd.Example).To(ContainSubstring("{{ProgramName}} "+cmd.Name()+" myvm myvm2"),
				"%s should document several VirtualMachine names", cmd.Name())
			Expect(cmd.Example).To(ContainSubstring("--selector app=myapp"),
				"%s should document --selector", cmd.Name())
			Expect(cmd.Example).To(ContainSubstring("--all"),
				"%s should document --all", cmd.Name())
		}

		singleCommands := []*cobra.Command{
			vm.NewMigrateCommand(),
			vm.NewMigrateCancelCommand(),
			vm.NewGuestOsInfoCommand(),
			vm.NewFSListCommand(),
			vm.NewUserListCommand(),
		}
		for _, cmd := range singleCommands {
			Expect(cmd.Example).NotTo(ContainSubstring("--selector"),
				"%s does not accept --selector and must not document it", cmd.Name())
			Expect(cmd.Example).NotTo(ContainSubstring("--all"),
				"%s does not accept --all and must not document it", cmd.Name())
			Expect(cmd.Example).NotTo(ContainSubstring("myvm2"),
				"%s accepts a single VirtualMachine and must not document several", cmd.Name())
		}
	})
})
