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

package isolation

//go:generate mockgen -source $GOFILE -package=$GOPACKAGE -destination=generated_mock_$GOFILE

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ps "github.com/mitchellh/go-ps"
	"golang.org/x/sync/singleflight"
	"k8s.io/apimachinery/pkg/types"

	v1 "kubevirt.io/api/core/v1"

	"kubevirt.io/kubevirt/pkg/safepath"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
)

// PodIsolationDetector helps detecting cgroups, namespaces and PIDs of Pods from outside of them.
// Different strategies may be applied to do that.
type PodIsolationDetector interface {
	// Detect takes a vm, looks up a socket based the VM and detects pid, cgroups and namespaces of the owner of that socket.
	// It returns an IsolationResult containing all isolation information
	Detect(vm *v1.VirtualMachineInstance) (IsolationResult, error)

	DetectForSocket(socket string) (IsolationResult, error)

	Teardown(vm *v1.VirtualMachineInstance)
}

const isolationDialTimeout = 5

type cachedIsolationResult struct {
	result     IsolationResult
	generation uint64
	startTime  string
}

type socketBasedIsolationDetector struct {
	cache          sync.Map
	generations    sync.Map
	detectGroup    singleflight.Group
	detectCallback func()
}

// NewSocketBasedIsolationDetector takes socketDir and creates a socket based IsolationDetector
// It returns a PodIsolationDetector which detects pid, cgroups and namespaces of the socket owner.
func NewSocketBasedIsolationDetector() PodIsolationDetector {
	return &socketBasedIsolationDetector{}
}

func (s *socketBasedIsolationDetector) getGeneration(uid types.UID) uint64 {
	val, ok := s.generations.Load(uid)
	if !ok {
		return 0
	}
	return val.(*atomic.Uint64).Load()
}

func (s *socketBasedIsolationDetector) incrementGeneration(uid types.UID) uint64 {
	val, _ := s.generations.LoadOrStore(uid, &atomic.Uint64{})
	return val.(*atomic.Uint64).Add(1)
}

func readProcessStat(pid int) (state byte, startTime string, err error) {
	dataBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, "", err
	}
	data := string(dataBytes)
	// Process comm can contain spaces or ')', so locate the last ')' delimiter.
	commEnd := strings.LastIndexByte(data, ')')
	if commEnd == -1 || commEnd+2 >= len(data) {
		return 0, "", fmt.Errorf("unexpected /proc/%d/stat format", pid)
	}
	fields := strings.Fields(data[commEnd+2:])
	// Field 3 (state) is fields[0]; Field 22 (starttime) is fields[19].
	if len(fields) <= 19 || len(fields[0]) == 0 {
		return 0, "", fmt.Errorf("incomplete /proc/%d/stat fields", pid)
	}
	return fields[0][0], fields[19], nil
}

func isDeadProcessState(state byte) bool {
	return state == 'Z' || state == 'X' || state == 'x'
}

func (s *socketBasedIsolationDetector) isCachedResultValid(cached cachedIsolationResult, currentGen uint64) bool {
	if cached.generation != currentGen {
		return false
	}
	pid := cached.result.Pid()
	state, startTime, err := readProcessStat(pid)
	if err != nil || isDeadProcessState(state) || startTime != cached.startTime {
		return false
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d/root", pid)); err != nil {
		return false
	}
	return true
}

func (s *socketBasedIsolationDetector) Detect(vm *v1.VirtualMachineInstance) (IsolationResult, error) {
	if vm == nil || vm.UID == "" {
		socket, err := cmdclient.FindSocket(vm)
		if err != nil {
			return nil, err
		}
		return s.DetectForSocket(socket)
	}

	gen := s.getGeneration(vm.UID)
	if val, ok := s.cache.Load(vm.UID); ok {
		cached := val.(cachedIsolationResult)
		if s.isCachedResultValid(cached, gen) {
			return cached.result, nil
		}
		s.cache.CompareAndDelete(vm.UID, val)
	}

	flightKey := fmt.Sprintf("%s:%d", vm.UID, gen)
	result, err, _ := s.detectGroup.Do(flightKey, func() (any, error) {
		if val, ok := s.cache.Load(vm.UID); ok {
			cached := val.(cachedIsolationResult)
			if s.isCachedResultValid(cached, gen) {
				return cached.result, nil
			}
			s.cache.CompareAndDelete(vm.UID, val)
		}

		socket, err := cmdclient.FindSocket(vm)
		if err != nil {
			return nil, err
		}

		res, err := s.DetectForSocket(socket)
		if err != nil {
			return nil, err
		}

		state, startTime, err := readProcessStat(res.Pid())
		if err != nil || isDeadProcessState(state) {
			return nil, fmt.Errorf("detected process %d is no longer alive", res.Pid())
		}

		if s.detectCallback != nil {
			s.detectCallback()
		}

		if s.getGeneration(vm.UID) != gen {
			return nil, fmt.Errorf("isolation detection invalidated by teardown for VMI %s", vm.UID)
		}

		s.cache.Store(vm.UID, cachedIsolationResult{
			result:     res,
			generation: gen,
			startTime:  startTime,
		})
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	return result.(IsolationResult), nil
}

func (s *socketBasedIsolationDetector) Teardown(vm *v1.VirtualMachineInstance) {
	if vm == nil || vm.UID == "" {
		return
	}
	s.incrementGeneration(vm.UID)
	s.cache.Delete(vm.UID)
}

func (s *socketBasedIsolationDetector) DetectForSocket(socket string) (IsolationResult, error) {
	pid, err := s.getPid(socket)
	if err != nil {
		return nil, fmt.Errorf("Could not get owner Pid of socket %s: %w", socket, err)
	}

	ppid, err := getPPid(pid)
	if err != nil {
		return nil, fmt.Errorf("Could not get owner PPid of socket %s: %w", socket, err)
	}

	return NewIsolationResult(pid, ppid), nil
}

func (s *socketBasedIsolationDetector) getPid(socket string) (int, error) {
	safeSocket, err := safepath.NewFileNoFollow(socket)
	if err != nil {
		return -1, err
	}
	defer safeSocket.Close()

	sock, err := net.DialTimeout("unix", safeSocket.SafePath(), time.Duration(isolationDialTimeout)*time.Second)
	if err != nil {
		return -1, err
	}
	defer sock.Close()

	ufile, err := sock.(*net.UnixConn).File()
	if err != nil {
		return -1, err
	}
	defer ufile.Close()

	// This is the tricky part, which will give us the PID of the owning socket
	ucreds, err := syscall.GetsockoptUcred(int(ufile.Fd()), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	if err != nil {
		return -1, err
	}

	if int(ucreds.Pid) == 0 {
		return -1, fmt.Errorf("the detected PID is 0. Is the isolation detector running in the host PID namespace?")
	}

	return int(ucreds.Pid), nil
}

func getPPid(pid int) (int, error) {
	process, err := ps.FindProcess(pid)
	if err != nil {
		return -1, err
	}
	if process == nil {
		return -1, fmt.Errorf("failed to find process with pid: %d", pid)
	}
	return process.PPid(), nil
}
