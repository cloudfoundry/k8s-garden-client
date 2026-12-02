package kubelet_test

import (
	"context"
	"fmt"
	"net"
	"time"

	"code.cloudfoundry.org/k8s-garden-client/pkg/kubelet"
	"code.cloudfoundry.org/lager/v3"
	"code.cloudfoundry.org/lager/v3/lagertest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	podsapi "k8s.io/kubelet/pkg/apis/pods/v1alpha1"
)

type podWatch struct {
	events chan *podsapi.WatchPodsEvent
	fail   chan error
}

type testPodsServer struct {
	podsapi.UnimplementedPodsServer
	watches chan *podWatch
}

func (s *testPodsServer) WatchPods(_ *podsapi.WatchPodsRequest, stream podsapi.Pods_WatchPodsServer) error {
	w := &podWatch{events: make(chan *podsapi.WatchPodsEvent), fail: make(chan error)}
	select {
	case s.watches <- w:
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
	for {
		select {
		case event := <-w.events:
			if err := stream.Send(event); err != nil {
				return err
			}
		case err := <-w.fail:
			return err
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

func sendPod(w *podWatch, eventType podsapi.EventType, pod *corev1.Pod) {
	data, err := pod.Marshal()
	Expect(err).NotTo(HaveOccurred())
	w.events <- &podsapi.WatchPodsEvent{Type: eventType, Pod: data}
}

func syncPods(w *podWatch) {
	w.events <- &podsapi.WatchPodsEvent{Type: podsapi.EventType_INITIAL_SYNC_COMPLETE}
}

var _ = Describe("PodsClient", func() {
	var (
		client kubelet.PodsClient
		logger *lagertest.TestLogger
		server *testPodsServer
		watch  *podWatch
		ctx    context.Context
		stop   context.CancelFunc
	)

	BeforeEach(func() {
		listener := bufconn.Listen(1 << 20)
		grpcServer := grpc.NewServer()
		server = &testPodsServer{watches: make(chan *podWatch, 1)}
		podsapi.RegisterPodsServer(grpcServer, server)
		go func() { _ = grpcServer.Serve(listener) }()
		conn, err := grpc.NewClient("passthrough:///kubelet",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return listener.DialContext(ctx)
			}))
		Expect(err).NotTo(HaveOccurred())
		logger = lagertest.NewTestLogger("pods")
		client = kubelet.NewPodsClient(logger, podsapi.NewPodsClient(conn))
		watchCtx, cancel := context.WithCancel(context.Background())
		stop = cancel
		done := make(chan error, 1)
		go func() { done <- client.Start(watchCtx) }()
		var cancelCalls context.CancelFunc
		ctx, cancelCalls = context.WithTimeout(context.Background(), 5*time.Second)
		DeferCleanup(func() {
			cancelCalls()
			stop()
			Eventually(done, 5*time.Second).Should(Receive(BeNil()))
			grpcServer.Stop()
			Expect(conn.Close()).To(Succeed())
		})
		Eventually(server.watches, 5*time.Second).Should(Receive(&watch))
	})

	It("waits for the complete initial Pod list", func() {
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "first", Name: "first"})
		result := make(chan []corev1.Pod, 1)
		go func() {
			defer GinkgoRecover()
			pods, err := client.List(ctx)
			Expect(err).NotTo(HaveOccurred())
			result <- pods
		}()
		Consistently(result, 50*time.Millisecond).ShouldNot(Receive())
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "second", Name: "second"})
		syncPods(watch)
		var pods []corev1.Pod
		Eventually(result).Should(Receive(&pods))
		Expect(pods).To(HaveLen(2))
	})

	It("waits for the Pod to appear and reach Running", func() {
		syncPods(watch)
		result := make(chan *corev1.Pod, 1)
		go func() {
			defer GinkgoRecover()
			pod, err := client.WaitForRunning(ctx, "pod")
			Expect(err).NotTo(HaveOccurred())
			result <- pod
		}()
		Consistently(result, 50*time.Millisecond).ShouldNot(Receive())
		pod := &corev1.Pod{UID: "pod", Status: corev1.PodStatus{Phase: corev1.PodPending}}
		sendPod(watch, podsapi.EventType_ADDED, pod)
		Consistently(result, 50*time.Millisecond).ShouldNot(Receive())
		pod.Status.Phase = corev1.PodRunning
		sendPod(watch, podsapi.EventType_MODIFIED, pod)
		Eventually(result).Should(Receive(Equal(pod)))
	})

	It("fails a running wait when the pending Pod is deleted", func() {
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "pod", Status: corev1.PodStatus{Phase: corev1.PodPending}})
		syncPods(watch)
		result := make(chan error, 1)
		go func() {
			_, err := client.WaitForRunning(ctx, "pod")
			result <- err
		}()
		Consistently(result, 50*time.Millisecond).ShouldNot(Receive())
		sendPod(watch, podsapi.EventType_DELETED, &corev1.Pod{UID: "pod"})
		Eventually(result).Should(Receive(MatchError("pod pod was deleted")))
	})

	It("fails when the app terminates while the sidecar is still running", func() {
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{
			UID: "pod", Name: "test-app",
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "app", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1, Reason: "StartError", Message: "exec failed",
					}}},
					{Name: "sidecar", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				},
			},
		})
		syncPods(watch)
		_, err := client.WaitForRunning(ctx, "pod")
		Expect(err).To(MatchError("pod test-app container app terminated before running: StartError: exec failed"))
	})

	It("fails when the Pod reaches a terminal phase before running", func() {
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{
			UID: "pod", Name: "test-app",
			Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted", Message: "node out of disk"},
		})
		syncPods(watch)
		_, err := client.WaitForRunning(ctx, "pod")
		Expect(err).To(MatchError("pod test-app reached phase Failed before running: Evicted: node out of disk"))
	})

	It("serves concurrent waiters for different pods", func() {
		syncPods(watch)
		const count = 128
		results := make(chan types.UID, count)
		for i := range count {
			uid := types.UID(fmt.Sprintf("pod-%d", i))
			go func() {
				defer GinkgoRecover()
				pod, err := client.WaitForRunning(ctx, uid)
				Expect(err).NotTo(HaveOccurred())
				Expect(pod.UID).To(Equal(uid))
				results <- pod.UID
			}()
		}
		Consistently(results, 50*time.Millisecond).ShouldNot(Receive())
		for i := range count {
			sendPod(watch, podsapi.EventType_MODIFIED, &corev1.Pod{
				UID: types.UID(fmt.Sprintf("pod-%d", i)), Status: corev1.PodStatus{Phase: corev1.PodRunning},
			})
		}
		for range count {
			Eventually(results).Should(Receive())
		}
	})

	It("keeps other waiters subscribed when one caller cancels", func() {
		syncPods(watch)
		firstCtx, cancel := context.WithCancel(ctx)
		first := make(chan error, 1)
		second := make(chan error, 1)
		go func() { _, err := client.WaitForRunning(firstCtx, "pod"); first <- err }()
		go func() { _, err := client.WaitForRunning(ctx, "pod"); second <- err }()
		Consistently(first, 50*time.Millisecond).ShouldNot(Receive())
		Consistently(second, 50*time.Millisecond).ShouldNot(Receive())
		cancel()
		Eventually(first).Should(Receive(MatchError(context.Canceled)))
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "pod", Status: corev1.PodStatus{Phase: corev1.PodRunning}})
		Eventually(second).Should(Receive(BeNil()))
	})

	It("handles minimal deletion events by UID", func() {
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "deleted", Name: "deleted", Status: corev1.PodStatus{Phase: corev1.PodFailed}})
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "kept", Name: "kept"})
		syncPods(watch)
		result := make(chan error, 1)
		go func() { result <- client.WaitForDeletion(ctx, "deleted") }()
		Consistently(result, 50*time.Millisecond).ShouldNot(Receive())
		sendPod(watch, podsapi.EventType_DELETED, &corev1.Pod{UID: "deleted", Name: "deleted"})
		Eventually(result).Should(Receive(BeNil()))
		pods, err := client.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pods).To(HaveLen(1))
		Expect(pods[0].UID).To(Equal(types.UID("kept")))
	})

	It("logs a clean stream close at Info and reconnects", func() {
		watch.fail <- nil
		Eventually(server.watches, 3*time.Second).Should(Receive(&watch))
		Expect(logger.Logs()).To(ConsistOf(HaveField("LogLevel", lager.INFO)))
	})

	It("replaces the Pod list after reconnect and initial synchronization", func() {
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "old"})
		syncPods(watch)
		_, err := client.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		watch.fail <- status.Error(codes.Unavailable, "kubelet restarted")
		Eventually(server.watches, 3*time.Second).Should(Receive(&watch))
		Expect(logger.Logs()).To(ConsistOf(HaveField("LogLevel", lager.ERROR)))
		sendPod(watch, podsapi.EventType_ADDED, &corev1.Pod{UID: "new"})
		deleted := make(chan error, 1)
		go func() { deleted <- client.WaitForDeletion(ctx, "old") }()
		Consistently(deleted, 50*time.Millisecond).ShouldNot(Receive())
		syncPods(watch)
		Eventually(deleted).Should(Receive(BeNil()))
		pods, err := client.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(pods).To(HaveLen(1))
		Expect(pods[0].UID).To(Equal(types.UID("new")))
	})

	It("unblocks an active waiter when stopped", func() {
		syncPods(watch)
		result := make(chan error, 1)
		go func() {
			_, err := client.WaitForRunning(ctx, "pod")
			result <- err
		}()
		Consistently(result, 50*time.Millisecond).ShouldNot(Receive())
		stop()
		Eventually(result).Should(Receive(MatchError(context.Canceled)))
	})

	It("unblocks callers waiting before the initial sync when stopped", func() {
		result := make(chan error, 2)
		go func() {
			_, err := client.List(ctx)
			result <- err
		}()
		go func() {
			_, err := client.WaitForRunning(ctx, "pod")
			result <- err
		}()
		Consistently(result, 50*time.Millisecond).ShouldNot(Receive())
		stop()
		for range 2 {
			Eventually(result).Should(Receive(MatchError(context.Canceled)))
		}
	})
})
