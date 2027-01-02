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

package eventsserver

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	k8sv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	v1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/controller"
	"kubevirt.io/kubevirt/pkg/filewatcher"
	notifyv1 "kubevirt.io/kubevirt/pkg/handler-launcher-com/notify/v1"
	grpcutil "kubevirt.io/kubevirt/pkg/util/net/grpc"
	"kubevirt.io/kubevirt/pkg/virt-handler/notify-server/auth"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

const socketCheckInterval = 5 * time.Second

type Notify struct {
	eventChan chan watch.Event
	recorder  record.EventRecorder
	vmiStore  cache.Store
}

// NewNotify creates a notification server with the provided dependencies.
func NewNotify(eventChan chan watch.Event, recorder record.EventRecorder, vmiStore cache.Store) *Notify {
	return &Notify{
		eventChan: eventChan,
		recorder:  recorder,
		vmiStore:  vmiStore,
	}
}

func (n *Notify) HandleDomainEvent(ctx context.Context, request *notifyv1.DomainEventRequest) (*notifyv1.Response, error) {
	identity, err := auth.IdentityFromContext(ctx)
	if err != nil {
		return nil, grpcstatus.Error(codes.Unauthenticated, err.Error())
	}

	domain := &api.Domain{}
	status := &metav1.Status{}

	if len(request.DomainJSON) > 0 {
		if err := json.Unmarshal(request.DomainJSON, domain); err != nil {
			log.Log.Errorf("Failed to unmarshal domain json object")
			return nil, grpcstatus.Errorf(codes.InvalidArgument, "failed to unmarshal domain json: %v", err)
		}
	}
	if len(request.StatusJSON) > 0 {
		if err := json.Unmarshal(request.StatusJSON, status); err != nil {
			log.Log.Errorf("Failed to unmarshal status json object")
			return nil, grpcstatus.Errorf(codes.InvalidArgument, "failed to unmarshal status json: %v", err)
		}
	}

	log.Log.Object(domain).V(3).Infof("Received Domain Event of type %s", request.EventType)
	switch request.EventType {
	case string(watch.Added), string(watch.Modified), string(watch.Deleted):
		if err := verifyDomainIdentity(identity, domain); err != nil {
			log.Log.Object(domain).Reason(err).Warningf("Rejected Domain Event of type %s", request.EventType)
			return nil, grpcstatus.Error(codes.PermissionDenied, err.Error())
		}
		n.eventChan <- watch.Event{Type: watch.EventType(request.EventType), Object: domain}
	case string(watch.Error):
		log.Log.Object(domain).Errorf("Domain error event with message: %s", status.Message)
	}
	return &notifyv1.Response{Success: true}, nil
}

// verifyDomainIdentity ensures the client reports only its own domain. Besides namespace/name,
// virt-handler relies on Spec.Metadata.KubeVirt.UID to tell which VMI a domain belongs to.
func verifyDomainIdentity(identity auth.Identity, domain *api.Domain) error {
	if err := identity.Verify(domain.Namespace, domain.Name, domain.UID); err != nil {
		return err
	}
	return identity.Verify(domain.Namespace, domain.Name, domain.Spec.Metadata.KubeVirt.UID)
}

func (n *Notify) HandleK8SEvent(ctx context.Context, request *notifyv1.K8SEventRequest) (*notifyv1.Response, error) {
	identity, err := auth.IdentityFromContext(ctx)
	if err != nil {
		return nil, grpcstatus.Error(codes.Unauthenticated, err.Error())
	}

	var event k8sv1.Event
	if err := json.Unmarshal(request.EventJSON, &event); err != nil {
		return nil, grpcstatus.Errorf(codes.InvalidArgument, "failed to unmarshal k8s event: %v", err)
	}

	involvedObj := event.InvolvedObject
	if err := identity.Verify(involvedObj.Namespace, involvedObj.Name, involvedObj.UID); err != nil {
		log.Log.Reason(err).Warningf("Rejected k8s event with reason %s", event.Reason)
		return nil, grpcstatus.Error(codes.PermissionDenied, err.Error())
	}

	key := controller.NamespacedKey(involvedObj.Namespace, involvedObj.Name)

	obj, exists, err := n.vmiStore.GetByKey(key)
	if err != nil {
		log.Log.Errorf("Failed to get VMI from store for key %q: %v", key, err)
		return nil, grpcstatus.Errorf(codes.Internal, "failed to get VMI: %v", err)
	}
	if !exists || obj.(*v1.VirtualMachineInstance).UID != involvedObj.UID {
		log.Log.Warningf("VMI not found or UID mismatch for key %q (expected UID=%s)", key, involvedObj.UID)
		return nil, grpcstatus.Errorf(codes.NotFound, "VMI not found")
	}
	vmi := obj.(*v1.VirtualMachineInstance)
	n.recorder.Event(vmi, event.Type, event.Reason, event.Message)
	return &notifyv1.Response{Success: true}, nil
}

func RunServer(virtShareDir string, stopChan <-chan struct{}, c chan watch.Event, recorder record.EventRecorder, vmiStore cache.Store, watchInterval ...time.Duration) error {
	interval := socketCheckInterval
	if len(watchInterval) > 0 {
		interval = watchInterval[0]
	}

	// Clients are virt-handler pipes, the credentials expose the identity of the VMI each pipe serves
	grpcServer := grpc.NewServer(grpc.Creds(auth.NewServerCredentials()))
	notifyServer := NewNotify(c, recorder, vmiStore)
	registerInfoServer(grpcServer)

	// register more versions as soon as needed
	// and add them to info.go
	notifyv1.RegisterNotifyServer(grpcServer, notifyServer)

	sockFile := filepath.Join(virtShareDir, "domain-notify.sock")
	sock, err := grpcutil.CreateSocket(sockFile)
	if err != nil {
		return err
	}

	defer sock.Close()

	fw := filewatcher.New(sockFile, interval)
	fw.Run()
	defer fw.Close()

	serveErr := make(chan error, 1)
	go func() {
		defer close(serveErr)
		serveErr <- grpcServer.Serve(sock)
	}()

	select {
	case err := <-serveErr:
		if err != nil {
			log.Log.Reason(err).Error("notify server exited with error")
			return err
		}
		log.Log.Info("notify server done")
		return nil
	case event := <-fw.Events():
		log.Log.Warningf("socket file %s changed (event: %d), stopping notify server", sockFile, event)
		grpcServer.Stop()
		return fmt.Errorf("socket file %s was removed or replaced externally", sockFile)
	case err := <-fw.Errors():
		log.Log.Reason(err).Errorf("error watching socket file %s, stopping notify server", sockFile)
		grpcServer.Stop()
		return fmt.Errorf("error watching socket file %s: %w", sockFile, err)
	case <-stopChan:
		grpcServerStop(grpcServer)
	}
	return nil
}

func grpcServerStop(grpcServer *grpc.Server) {
	gracefulShutdownTimeout := 10

	isStopped := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(isStopped)
	}()

	t := time.NewTimer(time.Second * time.Duration(gracefulShutdownTimeout))
	defer t.Stop()

	select {
	case <-t.C:
		log.Log.Infof("notify server GracefulStop timed out after %d seconds, using Stop", gracefulShutdownTimeout)
		grpcServer.Stop()
	case <-isStopped:
		log.Log.Infof("notify server GracefulStop complete")
	}
}
