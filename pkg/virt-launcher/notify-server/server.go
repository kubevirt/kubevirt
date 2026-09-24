package notifyserver

import (
	"encoding/json"
	"errors"
	"io"
	"sync"

	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	k8sv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/watch"

	"kubevirt.io/client-go/log"

	v2 "kubevirt.io/kubevirt/pkg/handler-launcher-com/notify/v2"
	client "kubevirt.io/kubevirt/pkg/virt-launcher/notify-client"
	"kubevirt.io/kubevirt/pkg/virt-launcher/virtwrap/api"
)

var _ v2.NotifyServer = &notifyServer{}

type notifyPipe interface {
	DomainEventChan() <-chan client.Invoke[*watch.Event]
	K8SEventChan() <-chan client.Invoke[*k8sv1.Event]
}

func NewNotifyServer(pipe notifyPipe) *notifyServer {
	return &notifyServer{
		pipe:   pipe,
		logger: *log.Log.With("component", "notifyserver"),
	}
}

type notifyServer struct {
	pipe   notifyPipe
	logger log.FilteredLogger

	domainStream activeStream
	k8sStream    activeStream
}

// activeStream ensures that at most one stream consumes a given pipe channel,
// otherwise concurrent streams would split the events between them.
// A newly opened stream takes over: the previous one is cancelled and the new
// one only starts consuming once the previous one has returned. This lets a
// reconnecting client replace a stale stream whose transport is not yet torn down.
type activeStream struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// acquire makes the caller the only active stream. The returned context is
// cancelled when the stream is superseded or the parent is done. release must
// be called once the stream stops consuming the pipe.
func (a *activeStream) acquire(parent context.Context) (ctx context.Context, release func()) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.cancel != nil {
		a.cancel()
		<-a.done
	}

	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	a.cancel, a.done = cancel, done

	return ctx, func() {
		cancel()
		// close before taking the lock, a superseding acquire holds it while waiting on done
		close(done)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.done == done {
			a.cancel, a.done = nil, nil
		}
	}
}

// streamDone returns the status to end the stream with once ctx is done.
func streamDone(stream, ctx context.Context) error {
	if stream.Err() == nil && ctx.Err() != nil {
		return status.Error(codes.Aborted, "superseded by a newer stream")
	}
	return nil
}

func (n *notifyServer) Ping(context.Context, *v2.EmptyRequest) (*v2.EmptyResponse, error) {
	return &v2.EmptyResponse{}, nil
}

func (n *notifyServer) DomainEvents(_ *v2.EmptyRequest, stream v2.Notify_DomainEventsServer) error {
	ctx, release := n.domainStream.acquire(stream.Context())
	defer release()

	n.logger.Info("Starting to stream domain events")
	for {
		select {
		case invoke, ok := <-n.pipe.DomainEventChan():
			if !ok {
				n.logger.Error("Domain events channel is closed")
				return nil
			}
			event := invoke.Event
			domain := event.Object.(*api.Domain)
			data, err := json.Marshal(domain)
			if err != nil {
				n.logger.Reason(err).Error("Failed to marshal domain")
				invoke.ErrorCh <- err
				continue
			}
			response := v2.DomainEvent{
				EventType: string(event.Type),
				Domain:    data,
			}

			// TODO This is blocking unless client terminates, leading to blocking following streams
			if err := stream.Send(&response); err != nil {
				n.logger.Reason(err).Error("Failed to send domain event")
				invoke.ErrorCh <- err
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			invoke.ErrorCh <- nil
			continue
		case <-ctx.Done():
			n.logger.Info("Domain Events stream is done")
			return streamDone(stream.Context(), ctx)
		}
	}
}

func (n *notifyServer) KubernetesEvents(_ *v2.EmptyRequest, stream v2.Notify_KubernetesEventsServer) error {
	ctx, release := n.k8sStream.acquire(stream.Context())
	defer release()

	n.logger.Info("Starting to stream kubernetes events")
	for {
		select {
		case invoke, ok := <-n.pipe.K8SEventChan():
			if !ok {
				n.logger.Error("Kubernetes events channel is closed")
				return nil
			}
			event := invoke.Event
			response := v2.KubernetesEvent{
				Type:    event.Type,
				Reason:  event.Reason,
				Message: event.Message,
			}

			if err := stream.Send(&response); err != nil {
				n.logger.Reason(err).Error("Failed to send kubernetes event")
				invoke.ErrorCh <- err
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			invoke.ErrorCh <- nil
			continue
		case <-ctx.Done():
			n.logger.Info("Kubernetes Events stream is done")
			return streamDone(stream.Context(), ctx)
		}
	}
}
