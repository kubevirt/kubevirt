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

package vm

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"kubevirt.io/client-go/kubecli"
)

const (
	volumeNameArg         = "volume-name"
	diskNameArg           = "disk-name"
	notDefinedGracePeriod = -1
	dryRunCommandUsage    = "--dry-run=false: Flag used to set whether to perform a dry run or not. If true the command will be executed without performing any changes."
	allUsage              = "--all=false: Act on every VirtualMachine in the namespace. Mutually exclusive with providing VirtualMachine names and with --selector."
	selectorUsage         = "--selector='': Label selector to select the VirtualMachines to act on. Mutually exclusive with providing VirtualMachine names and with --all."

	dryRunArg        = "dry-run"
	forceArg         = "force"
	gracePeriodArg   = "grace-period"
	persistArg       = "persist"
	allArg           = "all"
	selectorArg      = "selector"
	selectorArgShort = "l"

	YAML = "yaml"
	JSON = "json"
)

var (
	forceRestart bool
	gracePeriod  int64
	volumeName   string
	persist      bool
	dryRun       bool
	allVMs       bool
	selector     string
)

type Command struct {
	command string
}

func usage(cmd string) string {
	if cmd == COMMAND_USERLIST || cmd == COMMAND_FSLIST || cmd == COMMAND_GUESTOSINFO {
		return fmt.Sprintf("  # %s a virtual machine instance called 'myvm':\n  {{ProgramName}} %s myvm", strings.Title(cmd), cmd)
	}

	return fmt.Sprintf("  # %s a virtual machine called 'myvm':\n  {{ProgramName}} %s myvm", strings.Title(cmd), cmd)
}

// bulkUsage is the usage() text for the commands that accept several
// VirtualMachine names, --selector and --all. Commands that still act on a
// single VirtualMachine must keep using usage(), otherwise their help text
// advertises arguments and flags they do not have.
func bulkUsage(cmd string) string {
	return fmt.Sprintf(`  # %s a virtual machine called 'myvm':
  {{ProgramName}} %s myvm

  # %s several virtual machines called 'myvm' and 'myvm2':
  {{ProgramName}} %s myvm myvm2

  # %s every virtual machine matching the label selector 'app=myapp':
  {{ProgramName}} %s --selector app=myapp

  # %s every virtual machine in the namespace:
  {{ProgramName}} %s --all`,
		strings.Title(cmd), cmd, strings.Title(cmd), cmd, strings.Title(cmd), cmd, strings.Title(cmd), cmd)
}

func setDryRunOption(dryRun bool) []string {
	if dryRun {
		fmt.Printf("Dry Run execution\n")
		return []string{metav1.DryRunAll}
	}

	return nil
}

func addSelectorFlag(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&selector, selectorArg, selectorArgShort, "", selectorUsage)
}

func addAllFlag(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&allVMs, allArg, false, allUsage)
}

// vmArgs validates the positional arguments of the start, stop and restart
// commands. Either one or more VirtualMachine names are provided, or every
// VirtualMachine in the namespace is selected with --all, or a label selector is
// used with --selector. The three forms are mutually exclusive.
func vmArgs() cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		selectorSet := cmd.Flags().Changed(selectorArg)

		if allVMs && selectorSet {
			return fmt.Errorf("cannot use --%s together with --%s", allArg, selectorArg)
		}
		if allVMs && len(args) > 0 {
			return fmt.Errorf("cannot use --%s together with VirtualMachine names", allArg)
		}
		if selectorSet && len(args) > 0 {
			return fmt.Errorf("cannot use --%s together with VirtualMachine names", selectorArg)
		}
		// An explicitly empty --selector matches every VirtualMachine in the
		// namespace, so an unset shell variable would silently turn a targeted
		// operation into a bulk one. --all is the explicit way to ask for that.
		if selectorSet && selector == "" {
			return fmt.Errorf("--%s must not be empty; use --%s to act on every VirtualMachine in the namespace", selectorArg, allArg)
		}
		if !allVMs && !selectorSet && len(args) == 0 {
			return fmt.Errorf("expected at least one VirtualMachine name, --%s or --%s", selectorArg, allArg)
		}

		return nil
	}
}

// vmNamesToOperateOn resolves the VirtualMachines a command should act on.
// Without --selector or --all the positional arguments are returned unchanged
// and keep the order they were given in. With --all every VirtualMachine in the
// namespace is listed, with --selector the matching ones; both of those keep the
// order returned by the list call.
func vmNamesToOperateOn(cmd *cobra.Command, vmClient kubecli.VirtualMachineInterface, namespace string, args []string) ([]string, error) {
	selectorSet := cmd.Flags().Changed(selectorArg)
	if !allVMs && !selectorSet {
		return args, nil
	}

	listOptions := metav1.ListOptions{}
	if selectorSet {
		listOptions.LabelSelector = selector
	}

	vmList, err := vmClient.List(context.Background(), listOptions)
	if err != nil {
		if selectorSet {
			return nil, fmt.Errorf("error listing VirtualMachines with selector %q: %w", selector, err)
		}
		return nil, fmt.Errorf("error listing VirtualMachines: %w", err)
	}
	if len(vmList.Items) == 0 {
		if selectorSet {
			return nil, fmt.Errorf("no VirtualMachine in namespace %q matches selector %q", namespace, selector)
		}
		return nil, fmt.Errorf("found no VirtualMachine in namespace %q", namespace)
	}

	names := make([]string, 0, len(vmList.Items))
	for i := range vmList.Items {
		names = append(names, vmList.Items[i].Name)
	}

	return names, nil
}

// runOnVirtualMachines calls action for every VirtualMachine name and keeps
// going when an individual VirtualMachine fails, so that one unusable
// VirtualMachine cannot stop the remaining ones from being acted on. Each
// failure is printed on its own line with the name it belongs to, and a summary
// error is returned as soon as at least one VirtualMachine failed.
func runOnVirtualMachines(cmd *cobra.Command, command string, vmNames []string, action func(name string) error) error {
	failed := 0
	for _, name := range vmNames {
		if err := action(name); err != nil {
			cmd.PrintErrf("failed to %s VirtualMachine %s: %v\n", command, name, err)
			failed++
		}
	}

	if failed == 0 {
		return nil
	}

	return fmt.Errorf("%d of %d VirtualMachines failed to %s", failed, len(vmNames), command)
}
