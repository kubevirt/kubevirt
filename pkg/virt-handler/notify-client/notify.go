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
package notifyclient

import (
	"context"

	"google.golang.org/grpc"

	v2 "kubevirt.io/kubevirt/pkg/handler-launcher-com/notify/v2"
	grpcUtil "kubevirt.io/kubevirt/pkg/util/net/grpc"
)

type NotifyClient interface {
	Ping(context.Context) error
	DomainEvents(context.Context) (DomainEventsStream, error)
	KubernetesEvents(context.Context) (KubernetesEventsStream, error)
	Close()
}

type DomainEventsStream interface {
	Recv() (*v2.DomainEvent, error)
}

type KubernetesEventsStream interface {
	Recv() (*v2.KubernetesEvent, error)
}

func NewClient(socketPath string) (NotifyClient, error) {
	conn, err := grpcUtil.DialSocket(socketPath)
	if err != nil {
		return nil, err
	}

	return &notifyClient{
		v2.NewNotifyClient(conn),
		conn,
	}, nil
}

type notifyClient struct {
	v2Client v2.NotifyClient
	conn     *grpc.ClientConn
}

func (c *notifyClient) Ping(context.Context) error {
	_, err := c.v2Client.Ping(context.Background(), &v2.EmptyRequest{})
	return err
}

var _ NotifyClient = &notifyClient{}

func (c *notifyClient) DomainEvents(ctx context.Context) (DomainEventsStream, error) {
	response, err := c.v2Client.DomainEvents(ctx, &v2.EmptyRequest{})
	if err != nil {
		return nil, err
	}

	return response, nil
}

func (c *notifyClient) KubernetesEvents(ctx context.Context) (KubernetesEventsStream, error) {
	response, err := c.v2Client.KubernetesEvents(ctx, &v2.EmptyRequest{})
	if err != nil {
		return nil, err
	}

	return response, nil
}

func (c *notifyClient) Close() {
	c.conn.Close()
}
