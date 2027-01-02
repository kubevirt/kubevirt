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

package compute

import (
	"errors"
	"fmt"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

type WatchdogDomainConfigurator struct {
	model string
}

func NewWatchdogDomainConfigurator(model string) WatchdogDomainConfigurator {
	return WatchdogDomainConfigurator{
		model: model,
	}
}

func (w WatchdogDomainConfigurator) Configure(vmi *v1.VirtualMachineInstance, domain *api.Domain) error {
	vmiWatchdog := vmi.Spec.Domain.Devices.Watchdog
	if vmiWatchdog == nil {
		return nil
	}
	if w.model == "" {
		return errors.New("watchdog is not supported on this architecture")
	}

	var action v1.WatchdogAction
	switch {
	case w.model == "i6300esb" && vmiWatchdog.I6300ESB != nil:
		action = vmiWatchdog.I6300ESB.Action
	case w.model == "diag288" && vmiWatchdog.Diag288 != nil:
		action = vmiWatchdog.Diag288.Action
	default:
		return fmt.Errorf("watchdog %q requires type %q", vmiWatchdog.Name, w.model)
	}

	domain.Spec.Devices.Watchdogs = append(domain.Spec.Devices.Watchdogs, api.Watchdog{
		Alias:  api.NewUserDefinedAlias(vmiWatchdog.Name),
		Model:  w.model,
		Action: string(action),
	})

	return nil
}
