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
	"bytes"
	"io"

	"libvirt.org/go/libvirt"

	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/cli"
)

// memStream collects the bytes of one libvirt stream, such as a screenshot,
// so the caller can read them after the RPC returns.
type memStream struct {
	buf bytes.Buffer
	off int
}

func (c *Connection) NewStream(libvirt.StreamFlags) (cli.Stream, error) {
	return &memStream{}, nil
}

func (s *memStream) Read(p []byte) (int, error) {
	if s.off >= s.buf.Len() {
		return 0, io.EOF
	}
	n := copy(p, s.buf.Bytes()[s.off:])
	s.off += n
	return n, nil
}

func (s *memStream) Write(p []byte) (int, error) {
	return s.buf.Write(p)
}

func (s *memStream) Close() error {
	return nil
}

func (s *memStream) UnderlyingStream() *libvirt.Stream {
	return nil
}
