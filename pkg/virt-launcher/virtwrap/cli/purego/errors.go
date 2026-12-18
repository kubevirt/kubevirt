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

package purego

import (
	"errors"
	"fmt"

	golibvirt "github.com/digitalocean/go-libvirt"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli/lv"
)

// unsupportedError is returned for libvirt APIs the pure-Go client does not
// implement yet. Callers see the method name in the error text.
type unsupportedError string

func (e unsupportedError) Error() string {
	return fmt.Sprintf("pure-go libvirt client: %s is not implemented", string(e))
}

func unsupported(method string) error {
	return unsupportedError(method)
}

// asLibvirtError converts a go-libvirt RPC error into the lv.Error value
// virtwrap already type-asserts. Error numbers match the libvirt headers both
// clients are generated from, so ERR_NO_DOMAIN and the other codes compare equal.
func asLibvirtError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr golibvirt.Error
	if errors.As(err, &rpcErr) {
		return lv.Error{
			Code:    lv.ErrorNumber(rpcErr.Code),
			Message: rpcErr.Message,
		}
	}
	return err
}
