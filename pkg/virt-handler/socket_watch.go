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

package virthandler

import (
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/client-go/util/workqueue"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/safepath"
	cmdclient "kubevirt.io/kubevirt/pkg/virt-handler/cmd-client"
)

// launcherSocketWatch wakes a VMI reconcile when virt-launcher renames its
// command socket into place. markReady renames launcher-init-sock to
// launcher-sock; fsnotify reports that rename as a Create on the new name.
// All watcher calls run on one goroutine so Add and Remove cannot block the
// inotify read against this loop.
type launcherSocketWatch struct {
	queue  workqueue.TypedRateLimitingInterface[string]
	logger *log.FilteredLogger

	mu      sync.Mutex
	watcher *fsnotify.Watcher
	closed  bool

	requests chan *socketWatchRequest
	forgets  chan *socketForgetRequest
	stop     chan struct{}

	keysByDir map[string]map[string]struct{}
	dirsByKey map[string]map[string]struct{}
}

type socketWatchRequest struct {
	key   string
	dirs  []string
	armed bool
	done  chan struct{}
}

type socketForgetRequest struct {
	key  string
	done chan struct{}
}

func newLauncherSocketWatch(queue workqueue.TypedRateLimitingInterface[string], logger *log.FilteredLogger) *launcherSocketWatch {
	return &launcherSocketWatch{
		queue:     queue,
		logger:    logger,
		requests:  make(chan *socketWatchRequest),
		forgets:   make(chan *socketForgetRequest),
		stop:      make(chan struct{}),
		keysByDir: map[string]map[string]struct{}{},
		dirsByKey: map[string]map[string]struct{}{},
	}
}

func launcherSocketDirs(vmi *v1.VirtualMachineInstance) []string {
	if vmi == nil {
		return nil
	}
	var dirs []string
	for podUID := range vmi.Status.ActivePods {
		dir := cmdclient.SocketDirectoryOnHost(string(podUID))
		if _, err := safepath.NewPathNoFollow(dir); err != nil {
			continue
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

// arm watches dirs for launcher-sock and returns true when the caller should
// not also poll. An empty dir list means the pod volume is not on this node yet.
func (w *launcherSocketWatch) arm(key string, dirs []string) bool {
	if w == nil || key == "" || len(dirs) == 0 {
		return false
	}
	if err := w.ensureStarted(); err != nil {
		w.logErr(err, "failed to watch launcher socket")
		return false
	}

	req := &socketWatchRequest{key: key, dirs: dirs, done: make(chan struct{})}
	select {
	case <-w.stop:
		return false
	case w.requests <- req:
	}
	select {
	case <-w.stop:
		return false
	case <-req.done:
		return req.armed
	}
}

func (w *launcherSocketWatch) forget(key string) {
	if w == nil || key == "" {
		return
	}
	w.mu.Lock()
	started := w.watcher != nil && !w.closed
	w.mu.Unlock()
	if !started {
		return
	}

	req := &socketForgetRequest{key: key, done: make(chan struct{})}
	select {
	case <-w.stop:
		return
	case w.forgets <- req:
	}
	select {
	case <-w.stop:
	case <-req.done:
	}
}

func (w *launcherSocketWatch) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()
	close(w.stop)
}

func (w *launcherSocketWatch) ensureStarted() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("launcher socket watch is closed")
	}
	if w.watcher != nil {
		return nil
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	w.watcher = watcher
	go w.loop()
	return nil
}

func (w *launcherSocketWatch) loop() {
	w.mu.Lock()
	watcher := w.watcher
	w.mu.Unlock()
	if watcher == nil {
		return
	}
	defer watcher.Close()

	for {
		select {
		case <-w.stop:
			w.drain()
			return
		case req := <-w.requests:
			w.apply(req)
		case req := <-w.forgets:
			w.untrack(req.key)
			close(req.done)
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			w.onEvent(event)
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			w.logErr(err, "launcher socket watch failed")
			w.requeueAll()
		}
	}
}

func (w *launcherSocketWatch) drain() {
	for {
		select {
		case req := <-w.requests:
			close(req.done)
		case req := <-w.forgets:
			close(req.done)
		default:
			return
		}
	}
}

func (w *launcherSocketWatch) apply(req *socketWatchRequest) {
	defer close(req.done)
	for _, dir := range req.dirs {
		if err := w.watcher.Add(dir); err != nil {
			w.logErrf(err, "failed to watch launcher socket directory %s", dir)
			continue
		}
		w.track(req.key, dir)
		req.armed = true
	}
	if !req.armed {
		return
	}
	for _, dir := range req.dirs {
		if launcherSocketExists(dir) {
			w.queue.Add(req.key)
			w.untrack(req.key)
			return
		}
	}
}

func (w *launcherSocketWatch) onEvent(event fsnotify.Event) {
	dir := filepath.Dir(event.Name)
	if filepath.Base(event.Name) == cmdclient.StandardLauncherSocketFileName &&
		(event.Has(fsnotify.Create) || event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove)) {
		w.wake(dir)
		return
	}
	if event.Has(fsnotify.Remove) {
		w.wake(event.Name)
	}
}

func (w *launcherSocketWatch) wake(dir string) {
	keys := w.keysByDir[dir]
	if len(keys) == 0 {
		return
	}
	pending := make([]string, 0, len(keys))
	for key := range keys {
		pending = append(pending, key)
	}
	for _, key := range pending {
		w.queue.Add(key)
		w.untrack(key)
	}
}

func (w *launcherSocketWatch) requeueAll() {
	for key := range w.dirsByKey {
		w.queue.Add(key)
	}
}

func (w *launcherSocketWatch) track(key, dir string) {
	if w.dirsByKey[key] == nil {
		w.dirsByKey[key] = map[string]struct{}{}
	}
	w.dirsByKey[key][dir] = struct{}{}
	if w.keysByDir[dir] == nil {
		w.keysByDir[dir] = map[string]struct{}{}
	}
	w.keysByDir[dir][key] = struct{}{}
}

func (w *launcherSocketWatch) untrack(key string) {
	dirs := w.dirsByKey[key]
	delete(w.dirsByKey, key)
	for dir := range dirs {
		delete(w.keysByDir[dir], key)
		if len(w.keysByDir[dir]) == 0 {
			delete(w.keysByDir, dir)
			if err := w.watcher.Remove(dir); err != nil && !errors.Is(err, fsnotify.ErrNonExistentWatch) {
				w.logErrf(err, "failed to stop watching launcher socket directory %s", dir)
			}
		}
	}
}

func launcherSocketExists(dir string) bool {
	_, err := safepath.NewPathNoFollow(filepath.Join(dir, cmdclient.StandardLauncherSocketFileName))
	return err == nil
}

func (w *launcherSocketWatch) logErr(err error, msg string) {
	if w.logger == nil || err == nil {
		return
	}
	w.logger.Reason(err).Error(msg)
}

func (w *launcherSocketWatch) logErrf(err error, format string, args ...any) {
	if w.logger == nil || err == nil {
		return
	}
	w.logger.Reason(err).Errorf(format, args...)
}

// waitForLauncherSocket requeues key as soon as the VMI's launcher socket
// appears. Until the socket directory exists on this node, it keeps the 1s poll.
func (c *BaseController) waitForLauncherSocket(vmi *v1.VirtualMachineInstance, key string) {
	if c.socketWatch != nil && c.socketWatch.arm(key, launcherSocketDirs(vmi)) {
		c.logger.Object(vmi).V(4).Info("waiting for launcher socket")
		return
	}
	c.logger.Object(vmi).V(4).Info("launcher client is not initialized")
	c.queue.AddAfter(key, time.Second)
}

func (c *BaseController) closeLauncherClient(vmi *v1.VirtualMachineInstance) {
	if c.socketWatch != nil {
		c.socketWatch.forget(controller.VirtualMachineInstanceKey(vmi))
	}
	c.launcherClients.CloseLauncherClient(vmi)
}
