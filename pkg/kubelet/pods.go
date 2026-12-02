package kubelet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"code.cloudfoundry.org/lager/v3"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	podsapi "k8s.io/kubelet/pkg/apis/pods/v1alpha1"
)

//counterfeiter:generate . PodsClient
type PodsClient interface {
	Start(context.Context) error
	List(context.Context) ([]corev1.Pod, error)
	WaitForRunning(context.Context, types.UID) (*corev1.Pod, error)
	WaitForDeletion(context.Context, types.UID) error
}

type podsClient struct {
	client podsapi.PodsClient
	logger lager.Logger
	ready  chan struct{}
	done   chan struct{}

	mu      sync.RWMutex
	pods    map[types.UID]*corev1.Pod
	waiters map[types.UID][]chan struct{}
}

func NewPodsClient(logger lager.Logger, client podsapi.PodsClient) PodsClient {
	return &podsClient{
		client:  client,
		logger:  logger,
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		waiters: make(map[types.UID][]chan struct{}),
	}
}

func (c *podsClient) Start(ctx context.Context) error {
	defer close(c.done)
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		err := c.watch(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, io.EOF) {
			c.logger.Info("watch-pods-closed")
			return
		}
		c.logger.Error("watch-pods", err)
	}, time.Second)
	return nil
}

func (c *podsClient) watch(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.client.WatchPods(ctx, &podsapi.WatchPodsRequest{}, grpc.WaitForReady(true))
	if err != nil {
		return err
	}

	initialPods := make(map[types.UID]*corev1.Pod)
	for {
		event, err := stream.Recv()
		if err != nil {
			return err
		}
		switch event.Type {
		case podsapi.EventType_INITIAL_SYNC_COMPLETE:
			c.replacePods(initialPods)
			initialPods = nil
		case podsapi.EventType_ADDED, podsapi.EventType_MODIFIED, podsapi.EventType_DELETED:
			pod := &corev1.Pod{}
			if err := pod.Unmarshal(event.Pod); err != nil {
				return fmt.Errorf("decode pod watch event: %w", err)
			}
			if initialPods != nil {
				initialPods[pod.UID] = pod
			} else if event.Type == podsapi.EventType_DELETED {
				c.deletePod(pod.UID)
			} else {
				c.updatePod(pod)
			}
		}
	}
}

func (c *podsClient) replacePods(pods map[types.UID]*corev1.Pod) {
	c.mu.Lock()
	defer c.mu.Unlock()
	initial := c.pods == nil
	c.pods = pods
	if initial {
		close(c.ready)
	}
	for uid := range c.waiters {
		c.notify(uid)
	}
}

func (c *podsClient) updatePod(pod *corev1.Pod) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pods[pod.UID] = pod
	c.notify(pod.UID)
}

func (c *podsClient) deletePod(uid types.UID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pods, uid)
	for _, changed := range c.waiters[uid] {
		close(changed)
	}
	delete(c.waiters, uid)
}

func (c *podsClient) awaitReady(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return context.Canceled
	case <-c.ready:
		return nil
	}
}

func (c *podsClient) List(ctx context.Context) ([]corev1.Pod, error) {
	if err := c.awaitReady(ctx); err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	pods := make([]corev1.Pod, 0, len(c.pods))
	for _, pod := range c.pods {
		pods = append(pods, *pod.DeepCopy())
	}
	return pods, nil
}

func (c *podsClient) WaitForRunning(ctx context.Context, uid types.UID) (*corev1.Pod, error) {
	pod, err := c.wait(ctx, uid, func(pod *corev1.Pod) (bool, error) {
		if pod == nil {
			return false, nil
		}
		for _, status := range pod.Status.ContainerStatuses {
			if terminated := status.State.Terminated; terminated != nil {
				return false, fmt.Errorf("pod %s container %s terminated before running: %s: %s", pod.Name, status.Name, terminated.Reason, terminated.Message)
			}
		}
		if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			return false, fmt.Errorf("pod %s reached phase %s before running: %s: %s", pod.Name, pod.Status.Phase, pod.Status.Reason, pod.Status.Message)
		}
		return pod.Status.Phase == corev1.PodRunning, nil
	})
	if err == nil && pod == nil {
		return nil, fmt.Errorf("pod %s was deleted", uid)
	}
	return pod, err
}

func (c *podsClient) WaitForDeletion(ctx context.Context, uid types.UID) error {
	_, err := c.wait(ctx, uid, func(pod *corev1.Pod) (bool, error) {
		return pod == nil, nil
	})
	return err
}

func (c *podsClient) wait(ctx context.Context, uid types.UID, condition func(*corev1.Pod) (bool, error)) (*corev1.Pod, error) {
	if err := c.awaitReady(ctx); err != nil {
		return nil, err
	}
	changed := make(chan struct{}, 1)
	c.mu.Lock()
	c.waiters[uid] = append(c.waiters[uid], changed)
	c.mu.Unlock()
	defer c.unsubscribe(uid, changed)

	for {
		c.mu.RLock()
		pod := c.pods[uid]
		c.mu.RUnlock()
		if done, err := condition(pod); err != nil || done {
			return pod.DeepCopy(), err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
			return nil, context.Canceled
		case _, open := <-changed:
			if !open {
				return nil, nil
			}
		}
	}
}

func (c *podsClient) unsubscribe(uid types.UID, changed chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	remaining := slices.DeleteFunc(c.waiters[uid], func(ch chan struct{}) bool { return ch == changed })
	if len(remaining) == 0 {
		delete(c.waiters, uid)
	} else {
		c.waiters[uid] = remaining
	}
}

func (c *podsClient) notify(uid types.UID) {
	for _, changed := range c.waiters[uid] {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
}
