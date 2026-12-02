package k8sgarden_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"code.cloudfoundry.org/commandrunner/fake_command_runner"
	"code.cloudfoundry.org/garden"
	"code.cloudfoundry.org/guardian/rundmc/users/usersfakes"
	"code.cloudfoundry.org/k8s-garden-client/pkg/containerd"
	"code.cloudfoundry.org/k8s-garden-client/pkg/containerd/containerdfakes"
	"code.cloudfoundry.org/k8s-garden-client/pkg/k8sgarden"
	"code.cloudfoundry.org/k8s-garden-client/pkg/kubelet"
	"code.cloudfoundry.org/k8s-garden-client/pkg/kubelet/kubeletfakes"
	"code.cloudfoundry.org/lager/v3/lagertest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Client", func() {
	var (
		logger                        *lagertest.TestLogger
		k8sClient                     ctrlclient.WithWatch
		fakeContainerdClient          *containerdfakes.FakeClient
		fakeKubeletClient             *kubeletfakes.FakeClient
		fakePodsClient                *kubeletfakes.FakePodsClient
		pods                          map[types.UID]*corev1.Pod
		forceDelete                   bool
		fakeCmdRunner                 *fake_command_runner.FakeCommandRunner
		fakeUserLookupper             *usersfakes.FakeUserLookupper
		sidecarRootfs                 string
		testNode                      *corev1.Node
		scheme                        *runtime.Scheme
		gardenClient                  garden.Client
		err                           error
		tempDir                       string
		trustedSystemCertificatesPath string
		enableUserNamespaces          bool

		workloadsNamespace = "cf-workloads"

		newGardenClient func() (garden.Client, error)
	)

	BeforeEach(func() {
		tempDir = GinkgoT().TempDir()

		logger = lagertest.NewTestLogger("k8sgarden-test")
		fakeContainerdClient = &containerdfakes.FakeClient{}
		fakeKubeletClient = &kubeletfakes.FakeClient{}
		pods = make(map[types.UID]*corev1.Pod)
		forceDelete = false
		fakePodsClient = &kubeletfakes.FakePodsClient{
			WaitForRunningStub: func(_ context.Context, uid types.UID) (*corev1.Pod, error) {
				pod := pods[uid].DeepCopy()
				pod.Status.Phase = corev1.PodRunning
				pod.Status.HostIP = "10.0.0.1"
				pod.Status.PodIP = "10.244.0.1"
				for _, container := range pod.Spec.Containers {
					pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
						Name:        container.Name,
						ContainerID: "containerd://" + container.Name,
						State:       corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					})
				}
				return pod, nil
			},
			WaitForDeletionStub: func(_ context.Context, uid types.UID) error {
				Expect(pods).NotTo(HaveKey(uid))
				return nil
			},
		}
		fakeCmdRunner = fake_command_runner.New()
		fakeUserLookupper = &usersfakes.FakeUserLookupper{}
		sidecarRootfs = "sidecar-rootfs"
		trustedSystemCertificatesPath = filepath.Join(tempDir, "trusted-certs")

		Expect(os.MkdirAll(filepath.Join(tempDir, "instance-identity"), 0755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(tempDir, "container-proxy"), 0755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(tempDir, "volume-mounted-files"), 0755)).To(Succeed())

		scheme = runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())

		testNode = &corev1.Node{
			Name: "test-node",
			Status: corev1.NodeStatus{
				Capacity: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("4"),
					corev1.ResourceMemory:           resource.MustParse("8Gi"),
					corev1.ResourceEphemeralStorage: resource.MustParse("100Gi"),
					corev1.ResourcePods:             resource.MustParse("110"),
				},
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("3800m"),
					corev1.ResourceMemory:           resource.MustParse("7Gi"),
					corev1.ResourceEphemeralStorage: resource.MustParse("95Gi"),
					corev1.ResourcePods:             resource.MustParse("110"),
				},
			},
		}

		k8sClient = fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
					obj.SetUID(types.UID(obj.GetName() + "-uid"))
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
					pods[obj.GetUID()] = obj.(*corev1.Pod).DeepCopy()
					return nil
				},
				Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
					options := (&ctrlclient.DeleteOptions{}).ApplyOptions(opts)
					forceDelete = options.GracePeriodSeconds != nil && *options.GracePeriodSeconds == 0
					if err := c.Delete(ctx, obj, opts...); err != nil {
						return err
					}
					delete(pods, obj.GetUID())
					return nil
				},
			}).
			WithObjects(testNode).
			Build()

		newGardenClient = func() (garden.Client, error) {
			apiClient := interceptor.NewClient(k8sClient, interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						return errors.New("unexpected API Pod GET")
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
					if _, ok := list.(*corev1.PodList); ok {
						return errors.New("unexpected API Pod LIST")
					}
					return c.List(ctx, list, opts...)
				},
			})
			return k8sgarden.NewClient(
				logger,
				apiClient,
				k8sgarden.Config{
					NodeName:                      "test-node",
					WorkloadsNamespace:            workloadsNamespace,
					SidecarRootfs:                 sidecarRootfs,
					TrustedSystemCertificatesPath: trustedSystemCertificatesPath,
					EnableContainerProxy:          true,
					EnableUserNamespaces:          enableUserNamespaces,
				},
				k8sgarden.WithContainerdClient(fakeContainerdClient),
				k8sgarden.WithKubeletClient(fakeKubeletClient),
				k8sgarden.WithPodsClient(fakePodsClient),
				k8sgarden.WithCommandRunner(fakeCmdRunner),
				k8sgarden.WithUserLookupper(fakeUserLookupper),
			)
		}

		gardenClient, err = newGardenClient()
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		if tempDir != "" {
			Expect(os.RemoveAll(tempDir)).To(Succeed())
		}
	})

	Describe("NewClient", func() {
		Context("when all dependencies are healthy", func() {
			It("creates a new garden client successfully", func() {
				gardenClient, err = newGardenClient()

				Expect(err).NotTo(HaveOccurred())
				Expect(gardenClient).NotTo(BeNil())
			})
		})

		Context("when the containerd client is not provided", func() {
			It("fails to create client", func() {
				gardenClient, err = k8sgarden.NewClient(
					logger,
					k8sClient,
					k8sgarden.Config{NodeName: "test-node", WorkloadsNamespace: workloadsNamespace},
					k8sgarden.WithKubeletClient(fakeKubeletClient),
					k8sgarden.WithPodsClient(fakePodsClient),
				)

				Expect(err).To(HaveOccurred())
				Expect(gardenClient).To(BeNil())
			})
		})

		Context("when the kubelet client is not provided", func() {
			It("fails to create client", func() {
				gardenClient, err = k8sgarden.NewClient(
					logger,
					k8sClient,
					k8sgarden.Config{NodeName: "test-node", WorkloadsNamespace: workloadsNamespace},
					k8sgarden.WithContainerdClient(fakeContainerdClient),
					k8sgarden.WithPodsClient(fakePodsClient),
				)

				Expect(err).To(HaveOccurred())
				Expect(gardenClient).To(BeNil())
			})
		})

		Context("when the Pods client is not provided", func() {
			It("fails to create client", func() {
				gardenClient, err = k8sgarden.NewClient(
					logger,
					k8sClient,
					k8sgarden.Config{NodeName: "test-node", WorkloadsNamespace: workloadsNamespace},
					k8sgarden.WithContainerdClient(fakeContainerdClient),
					k8sgarden.WithKubeletClient(fakeKubeletClient),
				)

				Expect(err).To(MatchError("kubelet Pods client is required, use WithPodsClient"))
				Expect(gardenClient).To(BeNil())
			})
		})
	})

	Describe("Capacity", func() {
		It("returns the node's allocatable resources", func() {
			capacity, err := gardenClient.Capacity()
			Expect(err).NotTo(HaveOccurred())

			expectedMemory := uint64(7 * 1024 * 1024 * 1024)
			Expect(capacity.MemoryInBytes).To(Equal(expectedMemory))

			expectedDisk := uint64(100 * 1024 * 1024 * 1024)
			Expect(capacity.DiskInBytes).To(Equal(expectedDisk))

			expectedSchedulableDisk := uint64(95 * 1024 * 1024 * 1024)
			Expect(capacity.SchedulableDiskInBytes).To(Equal(expectedSchedulableDisk))

			Expect(capacity.MaxContainers).To(Equal(uint64(110)))
		})
	})

	Describe("Ping", func() {
		Context("when containerd is serving", func() {
			BeforeEach(func() {
				k8sClient = fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(testNode).
					Build()

				gardenClient, err = newGardenClient()
				Expect(err).NotTo(HaveOccurred())
			})

			It("returns no error when containerd is serving", func() {
				fakeContainerdClient.IsServingReturns(true, nil)

				err := gardenClient.Ping()
				Expect(err).NotTo(HaveOccurred())
			})

			It("returns error when containerd IsServing fails", func() {
				fakeContainerdClient.IsServingReturns(false, errors.New("connection failed"))

				err := gardenClient.Ping()
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to ping containerd"))
			})

			It("returns error when containerd is not serving", func() {
				fakeContainerdClient.IsServingReturns(false, nil)

				err := gardenClient.Ping()
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("containerd is not serving"))
			})
		})
	})

	Describe("Containers and Lookup", func() {
		Context("when no containers exist", func() {
			It("returns an empty list", func() {
				containers, err := gardenClient.Containers(nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(containers).To(BeEmpty())
			})

			It("returns error when looking up non-existent container", func() {
				_, err := gardenClient.Lookup("non-existent-handle")
				Expect(err).To(HaveOccurred())
				Expect(err).To(MatchError(garden.ContainerNotFoundError{Handle: "non-existent-handle"}))
			})
		})

		Context("when containers exist", func() {
			It("Restores the container state on startup", func() {
				orphanedPod := &corev1.Pod{
					Name:      "orphaned-pod-1",
					Namespace: "cf-workloads",
					Labels: map[string]string{
						k8sgarden.AppGUIDLabelKey:   "app",
						k8sgarden.OwnerNameLabelKey: "executor",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "app", Image: "test-image"},
						},
					},
				}
				fakePodsClient.ListReturns([]corev1.Pod{*orphanedPod}, nil)

				gardenClient, err = newGardenClient()

				Expect(err).NotTo(HaveOccurred())

				var containerFilter = garden.Properties{
					k8sgarden.ContainerStateProperty: "all",
					k8sgarden.ContainerOwnerProperty: "executor",
				}

				containers, err := gardenClient.Containers(containerFilter)
				Expect(err).NotTo(HaveOccurred())
				Expect(containers[0].Handle()).To(Equal("orphaned-pod-1"))
				Expect(containers[0].Properties()).To(HaveKeyWithValue(k8sgarden.ContainerOwnerProperty, "executor"))
			})
		})
	})

	Describe("BulkMetrics", func() {
		Context("when kubelet returns metrics successfully", func() {
			It("returns an empty map when no containers match", func() {
				kubeletMetrics := map[string]kubelet.Metrics{
					"test-container": {
						MemoryUsageInBytes: 1024 * 1024 * 100,
						DiskUsageInBytes:   1024 * 1024 * 50,
						TimeSpentInCPU:     1000000000,
					},
				}
				fakeKubeletClient.GetMetricsReturns(kubeletMetrics, nil)

				spec := garden.ContainerSpec{
					Handle: "test-container",
				}
				_, err := gardenClient.Create(spec)
				Expect(err).NotTo(HaveOccurred())

				metrics, err := gardenClient.BulkMetrics([]string{})
				Expect(err).NotTo(HaveOccurred())
				Expect(metrics).To(HaveLen(1))
			})

			It("returns a per-container error when container is not found in local map", func() {
				kubeletMetrics := map[string]kubelet.Metrics{
					"non-existent-container": {
						MemoryUsageInBytes: 1024 * 1024 * 100,
						DiskUsageInBytes:   1024 * 1024 * 50,
						TimeSpentInCPU:     1000000000,
					},
				}
				fakeKubeletClient.GetMetricsReturns(kubeletMetrics, nil)

				metrics, err := gardenClient.BulkMetrics([]string{"non-existent-container"})
				Expect(err).NotTo(HaveOccurred())
				Expect(metrics["non-existent-container"].Err).To(MatchError("unknown handle: non-existent-container"))
			})
		})

		Context("when kubelet fails to return metrics", func() {
			It("returns an error", func() {
				fakeKubeletClient.GetMetricsReturns(nil, errors.New("kubelet connection failed"))

				_, err := gardenClient.BulkMetrics([]string{"some-handle"})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("failed to get metrics from kubelet"))
			})
		})
	})

	Describe("Create", func() {
		var (
			fakeTask *containerdfakes.FakeTask
		)

		BeforeEach(func() {
			fakeTask = &containerdfakes.FakeTask{}
			fakeTask.PidReturns(12345)

			fakeContainerdClient.LoadContainersReturns(map[string]containerd.RunningContainer{
				"app": {Task: fakeTask},
			}, nil)
		})

		It("creates a pod and loads containerd tasks successfully", func() {
			spec := garden.ContainerSpec{
				Handle: "test-container-1",
				Properties: garden.Properties{
					k8sgarden.ContainerWorkloadProperty: "app",
					k8sgarden.AppIDProperty:             "test-app-guid",
				},
				Env: []string{"TEST_ENV=value"},
				Limits: garden.Limits{
					Memory: garden.MemoryLimits{
						LimitInBytes: 256 * 1024 * 1024,
					},
					Disk: garden.DiskLimits{
						ByteHard: 1024 * 1024 * 1024,
					},
				},
				Image: garden.ImageRef{
					URI: "cflinuxfs4",
				},
				NetIn: []garden.NetIn{
					{
						HostPort:      0,
						ContainerPort: 80,
					},
				},
				BindMounts: []garden.BindMount{
					{
						SrcPath: "/host/data",
						DstPath: "/container/data",
						Mode:    garden.BindMountModeRO,
					},
					{
						SrcPath: trustedSystemCertificatesPath,
						DstPath: "/etc/ssl/certs",
						Mode:    garden.BindMountModeRO,
					},
				},
			}

			container, err := gardenClient.Create(spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(container).NotTo(BeNil())
			Expect(container.Handle()).To(Equal("test-container-1"))

			var pod corev1.Pod
			err = k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
				Name:      "test-container-1",
				Namespace: "cf-workloads",
			}, &pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(pod.Labels).To(HaveKeyWithValue(k8sgarden.AppGUIDLabelKey, "test-app-guid"))
			Expect(pod.Spec.Containers).To(HaveLen(2))
			Expect(pod.Spec.Containers[0].Image).To(Equal("cflinuxfs4"))
			Expect(pod.Spec.Containers[1].Ports).To(HaveLen(1))
			Expect(pod.Spec.Containers[1].Ports[0].HostPort).To(Equal(int32(62000)))
			Expect(pod.Spec.Containers[1].Ports[0].ContainerPort).To(Equal(int32(80)))

			Expect(pod.Spec.Volumes).To(HaveLen(5))
			Expect(pod.Spec.Containers[0].VolumeMounts).To(ContainElements(
				MatchFields(IgnoreExtras, Fields{
					"MountPath": Equal("/container/data"),
				}),
				MatchFields(IgnoreExtras, Fields{
					"MountPath": Equal("/etc/ssl/certs"),
					"ReadOnly":  BeTrue(),
				}),
				MatchFields(IgnoreExtras, Fields{
					"Name":      Equal("tar-bin"),
					"MountPath": Equal("/tmp/bin/tar"),
					"ReadOnly":  BeTrue(),
				}),
				MatchFields(IgnoreExtras, Fields{
					"Name":      Equal("untar-bin"),
					"MountPath": Equal("/tmp/bin/untar"),
					"ReadOnly":  BeTrue(),
				}),
			))
			Expect(pod.Spec.Volumes).To(ContainElement(MatchFields(IgnoreExtras, Fields{
				"VolumeSource": MatchFields(IgnoreExtras, Fields{
					"ConfigMap": Not(BeNil()),
				}),
			})))
			Expect(pod.Spec.Volumes).To(ContainElements(
				MatchFields(IgnoreExtras, Fields{
					"Name": Equal("tar-bin"),
					"VolumeSource": MatchFields(IgnoreExtras, Fields{
						"HostPath": PointTo(MatchFields(IgnoreExtras, Fields{
							"Path": Equal("/var/lib/rep/bin/tar"),
						})),
					}),
				}),
				MatchFields(IgnoreExtras, Fields{
					"Name": Equal("untar-bin"),
					"VolumeSource": MatchFields(IgnoreExtras, Fields{
						"HostPath": PointTo(MatchFields(IgnoreExtras, Fields{
							"Path": Equal("/var/lib/rep/bin/untar"),
						})),
					}),
				}),
			))

			containers, err := gardenClient.Containers(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(containers).To(HaveLen(1))
		})

		It("creates a docker app container successfully", func() {
			fakeContainerdClient.PullReturns(&containerdfakes.FakeImage{
				NameStub: func() string {
					return "docker.io/library/busybox:latest"
				},
			}, 9999, nil)

			spec := garden.ContainerSpec{
				Handle: "test-container-2",
				Limits: garden.Limits{
					Memory: garden.MemoryLimits{
						LimitInBytes: 256 * 1024 * 1024,
					},
					Disk: garden.DiskLimits{
						ByteHard: 1024 * 1024 * 1024,
					},
				},
				Image: garden.ImageRef{
					URI: "docker:///busybox:latest",
				},
			}

			container, err := gardenClient.Create(spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(container).NotTo(BeNil())
			Expect(container.Handle()).To(Equal("test-container-2"))

			var pod corev1.Pod
			err = k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
				Name:      "test-container-2",
				Namespace: "cf-workloads",
			}, &pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(pod.Spec.Containers[0].Image).To(Equal("docker.io/library/busybox:latest"))
			Expect(pod.Spec.Containers[0].Resources.Limits.StorageEphemeral().Value()).To(Equal(int64((1024 * 1024 * 1024) - 9999)))
		})

		It("returns an error if the image is larger than the disk limit", func() {
			fakeContainerdClient.PullReturns(&containerdfakes.FakeImage{
				NameStub: func() string {
					return "docker.io/library/busybox:latest"
				},
			}, 20, nil)

			spec := garden.ContainerSpec{
				Handle: "test-container-2",
				Limits: garden.Limits{
					Memory: garden.MemoryLimits{
						LimitInBytes: 256 * 1024 * 1024,
					},
					Disk: garden.DiskLimits{
						ByteHard: 10,
					},
				},
				Image: garden.ImageRef{
					URI: "docker:///busybox:latest",
				},
			}

			container, err := gardenClient.Create(spec)
			Expect(err).To(MatchError("image size 20 exceeds container disk limit 10"))
			Expect(container).To(BeNil())
		})

		It("does not set an ephemeral-storage limit when no disk limit is requested", func() {
			spec := garden.ContainerSpec{
				Handle: "test-container-nodisk",
				Limits: garden.Limits{
					Memory: garden.MemoryLimits{
						LimitInBytes: 256 * 1024 * 1024,
					},
				},
				Image: garden.ImageRef{
					URI: "cflinuxfs4",
				},
			}

			_, err := gardenClient.Create(spec)
			Expect(err).NotTo(HaveOccurred())

			var pod corev1.Pod
			Expect(k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
				Name:      "test-container-nodisk",
				Namespace: workloadsNamespace,
			}, &pod)).To(Succeed())
			_, hasEphemeral := pod.Spec.Containers[0].Resources.Limits[corev1.ResourceEphemeralStorage]
			Expect(hasEphemeral).To(BeFalse())
		})

		It("returns error when creating a container with an existing name", func() {
			spec := garden.ContainerSpec{
				Handle: "test-container-2",
				Limits: garden.Limits{
					Memory: garden.MemoryLimits{
						LimitInBytes: 256 * 1024 * 1024,
					},
					Disk: garden.DiskLimits{
						ByteHard: 1024 * 1024 * 1024,
					},
				},
				Image: garden.ImageRef{
					URI: "cflinuxfs4",
				},
			}

			_, err := gardenClient.Create(spec)
			Expect(err).NotTo(HaveOccurred())

			_, err = gardenClient.Create(spec)
			Expect(err).To(MatchError("Handle 'test-container-2' already in use"))
		})

		It("returns error when pod creation fails", func() {
			spec := garden.ContainerSpec{
				Handle: "test-container-3",
				Limits: garden.Limits{
					Memory: garden.MemoryLimits{
						LimitInBytes: 256 * 1024 * 1024,
					},
					Disk: garden.DiskLimits{
						ByteHard: 1024 * 1024 * 1024,
					},
				},
				Image: garden.ImageRef{
					URI: "cflinuxfs4",
				},
			}

			conflictPod := &corev1.Pod{
				Name:      "test-container-3",
				Namespace: "cf-workloads",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "app", Image: "test"},
					},
				},
			}
			Expect(k8sClient.Create(context.Background(), conflictPod)).To(Succeed())

			_, err := gardenClient.Create(spec)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to create pod"))
		})

		It("returns error when containerd task loading fails", func() {
			fakeContainerdClient.LoadContainersReturns(nil, errors.New("containerd connection failed"))

			spec := garden.ContainerSpec{
				Handle: "test-container-4",
				Limits: garden.Limits{
					Memory: garden.MemoryLimits{
						LimitInBytes: 256 * 1024 * 1024,
					},
					Disk: garden.DiskLimits{
						ByteHard: 1024 * 1024 * 1024,
					},
				},
				Image: garden.ImageRef{
					URI: "cflinuxfs4",
				},
			}

			_, err := gardenClient.Create(spec)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to load containerD container"))
		})

		Context("user namespace", func() {
			var spec garden.ContainerSpec

			BeforeEach(func() {
				spec = garden.ContainerSpec{
					Handle: "test-container-1",
					Properties: garden.Properties{
						k8sgarden.ContainerWorkloadProperty: "app",
						k8sgarden.AppIDProperty:             "test-app-guid",
					},
					Limits: garden.Limits{
						Memory: garden.MemoryLimits{
							LimitInBytes: 256 * 1024 * 1024,
						},
						Disk: garden.DiskLimits{
							ByteHard: 1024 * 1024 * 1024,
						},
					},
					Image: garden.ImageRef{
						URI: "cflinuxfs4",
					},
					NetIn: []garden.NetIn{
						{
							HostPort:      0,
							ContainerPort: 80,
						},
					},
				}
			})

			Context("enabled", func() {
				BeforeEach(func() {
					enableUserNamespaces = true
					gardenClient, err = newGardenClient()
					Expect(err).NotTo(HaveOccurred())
				})

				It("sets hostUsers: true for privileged containers", func() {
					spec.Privileged = true
					container, err := gardenClient.Create(spec)
					Expect(err).NotTo(HaveOccurred())
					Expect(container).NotTo(BeNil())
					Expect(container.Handle()).To(Equal("test-container-1"))

					var pod corev1.Pod
					err = k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
						Name:      "test-container-1",
						Namespace: "cf-workloads",
					}, &pod)
					Expect(err).NotTo(HaveOccurred())
					Expect(pod.Spec.HostUsers).To(PointTo(BeTrue()))
				})

				It("sets hostUsers: false for unprivileged containers", func() {
					spec.Privileged = false
					container, err := gardenClient.Create(spec)
					Expect(err).NotTo(HaveOccurred())
					Expect(container).NotTo(BeNil())
					Expect(container.Handle()).To(Equal("test-container-1"))

					var pod corev1.Pod
					err = k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
						Name:      "test-container-1",
						Namespace: "cf-workloads",
					}, &pod)
					Expect(err).NotTo(HaveOccurred())
					Expect(pod.Spec.HostUsers).To(PointTo(BeFalse()))
				})
			})

			Context("disabled", func() {
				BeforeEach(func() {
					enableUserNamespaces = false
					gardenClient, err = newGardenClient()
					Expect(err).NotTo(HaveOccurred())
				})

				It("sets hostUsers: true for privileged containers", func() {
					spec.Privileged = true
					container, err := gardenClient.Create(spec)
					Expect(err).NotTo(HaveOccurred())
					Expect(container).NotTo(BeNil())
					Expect(container.Handle()).To(Equal("test-container-1"))

					var pod corev1.Pod
					err = k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
						Name:      "test-container-1",
						Namespace: "cf-workloads",
					}, &pod)
					Expect(err).NotTo(HaveOccurred())
					Expect(pod.Spec.HostUsers).To(PointTo(BeTrue()))
				})

				It("sets hostUsers: true for unprivileged containers", func() {
					spec.Privileged = false
					container, err := gardenClient.Create(spec)
					Expect(err).NotTo(HaveOccurred())
					Expect(container).NotTo(BeNil())
					Expect(container.Handle()).To(Equal("test-container-1"))

					var pod corev1.Pod
					err = k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
						Name:      "test-container-1",
						Namespace: "cf-workloads",
					}, &pod)
					Expect(err).NotTo(HaveOccurred())
					Expect(pod.Spec.HostUsers).To(PointTo(BeTrue()))
				})
			})
		})
	})

	Describe("with kubelet Pod events", func() {
		It("creates, inspects and destroys without API Pod reads", func() {
			container, err := gardenClient.Create(garden.ContainerSpec{Handle: "local", Image: garden.ImageRef{URI: "cflinuxfs4"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(container.Handle()).To(Equal("local"))
			info, err := container.Info()
			Expect(err).NotTo(HaveOccurred())
			Expect(info.HostIP).To(Equal("10.0.0.1"))
			Expect(info.ContainerIP).To(Equal("10.244.0.1"))
			Expect(gardenClient.Destroy("local")).To(Succeed())
			Expect(forceDelete).To(BeFalse())
			_, err = gardenClient.Lookup("local")
			Expect(err).To(MatchError(garden.ContainerNotFoundError{Handle: "local"}))
		})

		It("force deletes the created Pod and waits for local deletion when startup fails", func() {
			fakePodsClient.WaitForRunningReturns(nil, context.DeadlineExceeded)
			_, err := gardenClient.Create(garden.ContainerSpec{Handle: "local", Image: garden.ImageRef{URI: "cflinuxfs4"}})
			Expect(err).To(MatchError("waiting for pod local to run: context deadline exceeded"))
			Expect(errors.Is(err, context.DeadlineExceeded)).To(BeTrue())
			Expect(forceDelete).To(BeTrue())
			Expect(pods).To(BeEmpty())
			Expect(fakePodsClient.WaitForDeletionCallCount()).To(Equal(1))
			_, uid := fakePodsClient.WaitForDeletionArgsForCall(0)
			Expect(uid).To(Equal(types.UID("local-uid")))
		})

		It("retains the container when local termination is not confirmed", func() {
			container, err := gardenClient.Create(garden.ContainerSpec{Handle: "local", Image: garden.ImageRef{URI: "cflinuxfs4"}})
			Expect(err).NotTo(HaveOccurred())
			fakePodsClient.WaitForDeletionReturns(context.DeadlineExceeded)
			Expect(gardenClient.Destroy("local")).To(MatchError(ContainSubstring(context.DeadlineExceeded.Error())))
			found, err := gardenClient.Lookup("local")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(Equal(container))
		})

		It("restores only CF Pods from the configured namespace", func() {
			owned := corev1.Pod{
				UID: "owned", Name: "owned", Namespace: workloadsNamespace,
				Labels: map[string]string{k8sgarden.AppGUIDLabelKey: "app", k8sgarden.OwnerNameLabelKey: "executor"},
			}
			otherNamespace := owned.DeepCopy()
			otherNamespace.UID, otherNamespace.Name, otherNamespace.Namespace = "other-namespace", "other-namespace", "other-namespace"
			unlabelled := owned.DeepCopy()
			unlabelled.UID, unlabelled.Name, unlabelled.Labels = "unlabelled", "unlabelled", nil
			fakePodsClient.ListReturns([]corev1.Pod{owned, *otherNamespace, *unlabelled}, nil)
			gardenClient, err = newGardenClient()
			Expect(err).NotTo(HaveOccurred())
			containers, err := gardenClient.Containers(garden.Properties{
				k8sgarden.ContainerStateProperty: "all",
				k8sgarden.ContainerOwnerProperty: "executor",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(containers).To(HaveLen(1))
			Expect(containers[0].Handle()).To(Equal("owned"))
		})

		It("returns the error when local inventory is unavailable", func() {
			fakePodsClient.ListReturns(nil, context.DeadlineExceeded)
			_, err = newGardenClient()
			Expect(err).To(MatchError(ContainSubstring("failed to list existing pods")))
		})
	})

	Describe("Destroy", func() {
		Context("when container does not exist", func() {
			It("returns an error", func() {
				err := gardenClient.Destroy("non-existent-handle")
				Expect(err).To(HaveOccurred())
				Expect(err).To(MatchError(garden.ContainerNotFoundError{Handle: "non-existent-handle"}))
			})
		})

		Context("when container exists", func() {
			var fakeTask *containerdfakes.FakeTask

			BeforeEach(func() {
				fakeTask = &containerdfakes.FakeTask{}
				fakeTask.PidReturns(12345)

				spec := garden.ContainerSpec{
					Handle: "container-to-destroy",
					Limits: garden.Limits{
						Memory: garden.MemoryLimits{
							LimitInBytes: 256 * 1024 * 1024,
						},
						Disk: garden.DiskLimits{
							ByteHard: 1024 * 1024 * 1024,
						},
					},
					Image: garden.ImageRef{
						URI: "cflinuxfs4",
					},
				}

				_, err := gardenClient.Create(spec)
				Expect(err).NotTo(HaveOccurred())
			})

			It("deletes the pod and removes container from tracking", func() {
				containers, err := gardenClient.Containers(nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(containers).To(HaveLen(1))

				err = gardenClient.Destroy("container-to-destroy")
				Expect(err).NotTo(HaveOccurred())
				_, err = containers[0].Info()
				Expect(err).To(Equal(garden.ContainerNotFoundError{Handle: "container-to-destroy"}))

				var pod corev1.Pod
				err = k8sClient.Get(context.Background(), ctrlclient.ObjectKey{
					Name:      "container-to-destroy",
					Namespace: "cf-workloads",
				}, &pod)
				Expect(err).To(HaveOccurred())

				containers, err = gardenClient.Containers(nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(containers).To(BeEmpty())
			})

			It("can be looked up before destroy", func() {
				container, err := gardenClient.Lookup("container-to-destroy")
				Expect(err).NotTo(HaveOccurred())
				Expect(container.Handle()).To(Equal("container-to-destroy"))
			})

			It("cannot be looked up after destroy", func() {
				err := gardenClient.Destroy("container-to-destroy")
				Expect(err).NotTo(HaveOccurred())

				_, err = gardenClient.Lookup("container-to-destroy")
				Expect(err).To(HaveOccurred())
				Expect(err).To(MatchError(garden.ContainerNotFoundError{Handle: "container-to-destroy"}))
			})
		})
	})
})
