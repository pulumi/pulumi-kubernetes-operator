// Copyright 2016-2025, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"errors"
	"fmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	agentclient "github.com/pulumi/pulumi-kubernetes-operator/v2/agent/pkg/client"
	agentpb "github.com/pulumi/pulumi-kubernetes-operator/v2/agent/pkg/proto"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autov1alpha1 "github.com/pulumi/pulumi-kubernetes-operator/v2/operator/api/auto/v1alpha1"
)

const (
	TestFinalizer = "test.pulumi.com/finalizer"
	testRevision  = "test-rev"
)

var (
	TestGitSource = &autov1alpha1.GitSource{
		URL: "https://github.com/pulumi/examples.git",
		Ref: "1e2fc471709448f3c9f7a250f28f1eafcde7017b",
		Dir: "random-yaml",
	}
	TestFluxSource = &autov1alpha1.FluxSource{
		Url:    "http://source-controller.flux-system.svc.cluster.local./gitrepository/default/pulumi-examples/1e2fc471709448f3c9f7a250f28f1eafcde7017b.tar.gz",
		Digest: "sha256:6560311e95689086aa195a82c0310080adc31bea2457936ce528a014d811407a",
		Dir:    "random-yaml",
	}
	TestLocalSource = &autov1alpha1.LocalSource{
		Dir: "/app",
	}
)

var _ = Describe("Workspace Controller", func() {
	var r *WorkspaceReconciler
	var objName types.NamespacedName
	var obj *autov1alpha1.Workspace
	var ready *metav1.Condition
	var ss *appsv1.StatefulSet
	var svc *corev1.Service

	BeforeEach(func(ctx context.Context) {
		objName = types.NamespacedName{
			Name:      fmt.Sprintf("workspace-%s", utilrand.String(8)),
			Namespace: "default",
		}
		obj = &autov1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{
				Name:      objName.Name,
				Namespace: objName.Namespace,
			},
		}
		ready = nil
		ss = &appsv1.StatefulSet{}
		svc = &corev1.Service{}
	})

	JustBeforeEach(func(ctx context.Context) {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			_ = k8sClient.Delete(ctx, obj)
		})
		r = &WorkspaceReconciler{
			Client:   k8sClient,
			Scheme:   k8sClient.Scheme(),
			Recorder: record.NewFakeRecorder(10),
		}
	})

	reconcileF := func(ctx context.Context) (result reconcile.Result, err error) {
		result, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})

		// refresh the object and find its status condition(s)
		obj = &autov1alpha1.Workspace{}
		Expect(k8sClient.Get(ctx, objName, obj)).To(Succeed())
		ready = meta.FindStatusCondition(obj.Status.Conditions, autov1alpha1.WorkspaceReady)

		// refresh the dependent objects
		ss = &appsv1.StatefulSet{}
		_ = k8sClient.Get(ctx, types.NamespacedName{
			Name:      fmt.Sprintf("%s-workspace", objName.Name),
			Namespace: objName.Namespace,
		}, ss)
		svc = &corev1.Service{}
		_ = k8sClient.Get(ctx, types.NamespacedName{
			Name:      fmt.Sprintf("%s-workspace", objName.Name),
			Namespace: objName.Namespace,
		}, svc)

		return
	}

	When("the resource does not exist", func() {
		JustBeforeEach(func(ctx context.Context) {
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
		})
		It("should not return an error", func(ctx context.Context) {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("Spec", func() {
		It("creates a service", func(ctx context.Context) {
			_, err := reconcileF(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(svc.UID).NotTo(BeEmpty())
			Expect(svc.OwnerReferences).To(ConsistOf(metav1.OwnerReference{
				APIVersion:         "auto.pulumi.com/v1alpha1",
				Kind:               "Workspace",
				Name:               obj.Name,
				UID:                obj.UID,
				BlockOwnerDeletion: ptr.To(true),
				Controller:         ptr.To(true),
			}))
		})

		It("creates a statefulset", func(ctx context.Context) {
			_, err := reconcileF(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(ss.UID).NotTo(BeEmpty())
			Expect(ss.OwnerReferences).To(ConsistOf(metav1.OwnerReference{
				APIVersion:         "auto.pulumi.com/v1alpha1",
				Kind:               "Workspace",
				Name:               obj.Name,
				UID:                obj.UID,
				BlockOwnerDeletion: ptr.To(true),
				Controller:         ptr.To(true),
			}))
		})

		Describe("spec.image", func() {
			It("uses pulumi/pulumi:latest-nonroot by default", func(ctx context.Context) {
				_, err := reconcileF(ctx)
				Expect(err).NotTo(HaveOccurred())
				container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
				Expect(container).NotTo(BeNil())
				Expect(container.Image).To(Equal("pulumi/pulumi:latest-nonroot"))
			})
			When("image is set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.Image = "test/pulumi:v3.42.0"
				})
				It("uses the specified image for the pulumi container", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(container).NotTo(BeNil())
					Expect(container.Image).To(Equal("test/pulumi:v3.42.0"))
				})
			})
		})

		Describe("spec.serviceAccountName", func() {
			When("serviceAccountName is set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.ServiceAccountName = "test"
				})
				It("uses the specified service account on the pod", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ss.Spec.Template.Spec.ServiceAccountName).To(Equal("test"))
				})
			})
		})

		Describe("spec.env", func() {
			When("environment variables are set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.Env = []corev1.EnvVar{
						{Name: "FOO", Value: "BAR"},
					}
				})
				It("applies the environment variables to the pulumi container", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(container.Env).To(ContainElements(obj.Spec.Env))
				})
			})
		})

		Describe("spec.envFrom", func() {
			When("environment variable sources are set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.EnvFrom = []corev1.EnvFromSource{
						{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "test"}}},
					}
				})
				It("applies the sources to the pulumi container", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(container.EnvFrom).To(ContainElements(obj.Spec.EnvFrom))
				})
			})
		})

		Describe("spec.resources", func() {
			When("requests are not set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.Resources = corev1.ResourceRequirements{}
				})
				It("configures the resources of the pulumi container", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(container.Resources).To(Equal(corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("64Mi"),
							corev1.ResourceCPU:    resource.MustParse("100m"),
						},
					}))
				})
			})

			When("requests are set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.Resources = corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("1Gi"),
						},
					}
				})
				It("configures the resources of the pulumi container", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(container.Resources).To(Equal(obj.Spec.Resources))
				})
			})
		})

		Describe("spec.securityProfile", func() {
			BeforeEach(func(ctx context.Context) {
				// the security profile affects the fetch container too, so add a git source accordingly.
				obj.Spec.Git = TestGitSource
			})
			Describe("Baseline", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.SecurityProfile = autov1alpha1.SecurityProfileBaseline
				})
				It("applies the baseline security profile", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					sc := ss.Spec.Template.Spec.SecurityContext
					Expect(sc.RunAsNonRoot).To(BeNil())
				})
				It("uses the default 'pulumi/pulumi:latest` image", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(container).NotTo(BeNil())
					Expect(container.Image).To(Equal("pulumi/pulumi:latest"))
				})
				When("a custom image is set", func() {
					BeforeEach(func(ctx context.Context) {
						obj.Spec.Image = "test/pulumi:v3.42.0"
					})
					It("uses the specified image for the pulumi container", func(ctx context.Context) {
						_, err := reconcileF(ctx)
						Expect(err).NotTo(HaveOccurred())
						container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
						Expect(container).NotTo(BeNil())
						Expect(container.Image).To(Equal("test/pulumi:v3.42.0"))
					})
				})
			})
			Describe("Restricted", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.SecurityProfile = autov1alpha1.SecurityProfileRestricted
				})
				It("applies the restricted security profile", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					sc := ss.Spec.Template.Spec.SecurityContext
					Expect(sc.RunAsNonRoot).To(PointTo(BeTrue()))
					pulumi := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(pulumi.SecurityContext.AllowPrivilegeEscalation).To(PointTo(BeFalse()))
					fetch := findContainer(ss.Spec.Template.Spec.InitContainers, "fetch")
					Expect(fetch.SecurityContext.AllowPrivilegeEscalation).To(PointTo(BeFalse()))
				})
				It("uses the default 'pulumi/pulumi:latest-nonroot` image", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
					Expect(container).NotTo(BeNil())
					Expect(container.Image).To(Equal("pulumi/pulumi:latest-nonroot"))
				})
				When("a custom image is set", func() {
					BeforeEach(func(ctx context.Context) {
						obj.Spec.Image = "test/pulumi:v3.42.0"
					})
					It("uses the specified image for the pulumi container", func(ctx context.Context) {
						_, err := reconcileF(ctx)
						Expect(err).NotTo(HaveOccurred())
						container := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
						Expect(container).NotTo(BeNil())
						Expect(container.Image).To(Equal("test/pulumi:v3.42.0"))
					})
				})
			})
		})

		Describe("spec.git", func() {
			When("a repository is set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.Git = TestGitSource
				})
				It("clones the git repository to the shared volume", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					fetch := findContainer(ss.Spec.Template.Spec.InitContainers, "fetch")
					Expect(fetch).NotTo(BeNil())
					Expect(fetch.Env).To(ContainElements(
						corev1.EnvVar{Name: "GIT_URL", Value: TestGitSource.URL},
						corev1.EnvVar{Name: "GIT_REVISION", Value: TestGitSource.Ref},
						corev1.EnvVar{Name: "GIT_DIR", Value: TestGitSource.Dir},
					))
				})
			})
		})

		Describe("spec.flux", func() {
			When("an artifact is set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.Flux = TestFluxSource
				})
				It("downloads the Flux artifact to the shared volume", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					fetch := findContainer(ss.Spec.Template.Spec.InitContainers, "fetch")
					Expect(fetch).NotTo(BeNil())
					Expect(fetch.Env).To(ContainElements(
						corev1.EnvVar{Name: "FLUX_URL", Value: TestFluxSource.Url},
						corev1.EnvVar{Name: "FLUX_DIGEST", Value: TestFluxSource.Digest},
						corev1.EnvVar{Name: "FLUX_DIR", Value: TestFluxSource.Dir},
					))
				})
			})
		})

		Describe("spec.local", func() {
			When("a local dir is set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.Local = TestLocalSource
				})
				It("links the source to the shared volume", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					fetch := findContainer(ss.Spec.Template.Spec.InitContainers, "fetch")
					Expect(fetch).NotTo(BeNil())
					Expect(fetch.Args).ToNot(BeEmpty())
					Expect(fetch.Env).To(ContainElements(
						corev1.EnvVar{Name: "LOCAL_DIR", Value: TestLocalSource.Dir},
					))
				})
			})
		})

		Describe("spec.podTemplate", func() {
			BeforeEach(func(ctx context.Context) {
				obj.Spec.PodTemplate = &autov1alpha1.EmbeddedPodTemplateSpec{
					Spec: &corev1.PodSpec{
						InitContainers: []corev1.Container{
							{Name: "test", Image: "test/extra:latest"},
						},
						Containers: []corev1.Container{
							{
								Name:         "pulumi",
								VolumeMounts: []corev1.VolumeMount{{Name: "test", MountPath: "/test"}},
							},
						},
						Volumes: []corev1.Volume{
							{Name: "test", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "test"}}},
						},
					},
				}
			})
			It("merges the pod template into the statefulset", func(ctx context.Context) {
				_, err := reconcileF(ctx)
				Expect(err).NotTo(HaveOccurred())
				Expect(ss.Spec.Template.Spec.InitContainers).To(ConsistOf(HaveField("Name", "bootstrap"), HaveField("Name", "test")))
				Expect(ss.Spec.Template.Spec.Volumes).To(ConsistOf(HaveField("Name", "share"), HaveField("Name", "test")))
				Expect(ss.Spec.Template.Spec.Containers).To(ConsistOf(HaveField("Name", "pulumi")))
				pulumi := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
				Expect(pulumi.VolumeMounts).To(ConsistOf(HaveField("Name", "share"), HaveField("Name", "test")))
			})
		})

		Describe("spec.pulumiLogVerbosity", func() {
			When("pulumiLogVerbosity is set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.PulumiLogVerbosity = 11
				})

				It("spins up the workspace pod with verbose logging for Pulumi CLI operations", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ss.Spec.Template.Spec.Containers).
						To(
							ConsistOf(
								HaveField("Command", ContainElement("--pulumi-log-level")),
							))
				})
			})

			When("pulumiLogVerbosity is not set", func() {
				BeforeEach(func(ctx context.Context) {
					obj.Spec.PulumiLogVerbosity = 0 // Set to default value
				})

				It("spins up the workspace pod without verbose logging for Pulumi CLI operations", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ss.Spec.Template.Spec.Containers).
						ToNot(
							ConsistOf(
								HaveField("Command", ContainElement("--pulumi-log-level")),
							))
				})
			})
		})
	})

	Describe("Agent Injection", func() {
		It("should inject the agent into the pod", func(ctx context.Context) {
			_, err := reconcileF(ctx)
			Expect(err).NotTo(HaveOccurred())
			bootstrap := findContainer(ss.Spec.Template.Spec.InitContainers, "bootstrap")
			Expect(bootstrap).NotTo(BeNil())
		})
	})

	Describe("Status", func() {
		BeforeEach(func(ctx context.Context) {
			//  create a pre-existing statefulset to be observed by the reconciliation loop,
			// to test how the workspace status varies based on the statefulset status.
			var err error
			ss, err = newStatefulSet(ctx, obj, &sourceSpec{})
			Expect(err).NotTo(HaveOccurred())
		})

		JustBeforeEach(func(ctx context.Context) {
			Expect(controllerutil.SetControllerReference(obj, ss, k8sClient.Scheme())).To(Succeed())
			Expect(k8sClient.Patch(ctx, ss, client.Apply, client.FieldOwner(FieldManager))).To(Succeed())
		})

		Describe("Ready Condition", func() {
			When("the workspace is being deleted", func() {
				JustBeforeEach(func(ctx context.Context) {
					controllerutil.AddFinalizer(obj, TestFinalizer)
					Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
				})
				It("is False", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ready).NotTo(BeNil())
					Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					Expect(ready.Reason).To(Equal("Deleting"))
					Expect(ready.Message).NotTo(BeEmpty())
				})
			})
			When("ss.Status.ObservedGeneration != ss.Generation", func() {
				JustBeforeEach(func(ctx context.Context) {
					ss.Status.ObservedGeneration = 0
					Expect(k8sClient.Status().Update(ctx, ss)).To(Succeed())
				})
				It("is False", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ready).NotTo(BeNil())
					Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					Expect(ready.Reason).To(Equal("RollingUpdate"))
					Expect(ready.Message).NotTo(BeEmpty())
				})
			})
			When("ss.Status.UpdateRevision != ss.Status.CurrentRevision", func() {
				JustBeforeEach(func(ctx context.Context) {
					ss.Status.ObservedGeneration = 2
					ss.Status.Replicas = 1
					ss.Status.ReadyReplicas = 1
					ss.Status.AvailableReplicas = 1
					ss.Status.CurrentRevision = "a"
					ss.Status.CurrentReplicas = 1
					ss.Status.UpdateRevision = "b"
					ss.Status.UpdatedReplicas = 0
					Expect(k8sClient.Status().Update(ctx, ss)).To(Succeed())
				})
				It("is False", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ready).NotTo(BeNil())
					Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					Expect(ready.Reason).To(Equal("RollingUpdate"))
					Expect(ready.Message).NotTo(BeEmpty())
				})
			})
			When("ss.Status.AvailableReplicas < 1", func() {
				JustBeforeEach(func(ctx context.Context) {
					ss.Status.ObservedGeneration = 2
					ss.Status.Replicas = 1
					ss.Status.ReadyReplicas = 0
					ss.Status.AvailableReplicas = 0
					ss.Status.CurrentRevision = "b"
					ss.Status.CurrentReplicas = 1
					ss.Status.UpdateRevision = "b"
					ss.Status.UpdatedReplicas = 1
					Expect(k8sClient.Status().Update(ctx, ss)).To(Succeed())
				})
				It("is False", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ready).NotTo(BeNil())
					Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					Expect(ready.Reason).To(Equal("WaitingForReplicas"))
					Expect(ready.Message).NotTo(BeEmpty())
				})
			})
			When("all conditions met", func() {
				JustBeforeEach(func(ctx context.Context) {
					ss.Status.ObservedGeneration = 2
					ss.Status.Replicas = 1
					ss.Status.ReadyReplicas = 1
					ss.Status.AvailableReplicas = 1
					ss.Status.CurrentRevision = "b"
					ss.Status.CurrentReplicas = 1
					ss.Status.UpdateRevision = "b"
					ss.Status.UpdatedReplicas = 1
					Expect(k8sClient.Status().Update(ctx, ss)).To(Succeed())
				})
				XIt("is True", func(ctx context.Context) {
					_, err := reconcileF(ctx)
					Expect(err).NotTo(HaveOccurred())
					Expect(ready).NotTo(BeNil())
					Expect(ready.Status).To(Equal(metav1.ConditionTrue))
					Expect(ready.Reason).To(Equal("Succeeded"))
					Expect(ready.Message).To(BeEmpty())
				})
			})
		})
	})

	// Initialization stall tests are in TestWorkspaceInitializationStalled below.
})

func findContainer(containers []corev1.Container, name string) *corev1.Container {
	for _, c := range containers {
		if c.Name == name {
			return &c
		}
	}
	return nil
}

// mockTokenSource implements agentclient.TokenSource for testing.
type mockTokenSource struct{}

func (m *mockTokenSource) Token(_ context.Context) (*oauth2.Token, error) {
	return &oauth2.Token{
		AccessToken: "test-token",
		TokenType:   "Bearer",
		Expiry:      time.Now().Add(1 * time.Hour),
	}, nil
}

// mockTokenSourceFactory implements agentclient.TokenSourceFactory for testing.
type mockTokenSourceFactory struct{}

func (m *mockTokenSourceFactory) TokenSource(_ string) agentclient.TokenSource {
	return &mockTokenSource{}
}

func (m *mockTokenSourceFactory) Prune(_ time.Time) int {
	return 0
}

// mockAutomationServer implements a minimal AutomationServiceServer for testing.
type mockAutomationServer struct {
	agentpb.UnimplementedAutomationServiceServer
	pulumiVersion  string
	selectStackErr error
	installErr     error
	installCalls   atomic.Int32
	installHook    func()
}

func (s *mockAutomationServer) PulumiVersion(_ context.Context, _ *agentpb.PulumiVersionRequest) (*agentpb.PulumiVersionResult, error) {
	return &agentpb.PulumiVersionResult{Version: s.pulumiVersion}, nil
}

func (s *mockAutomationServer) Install(_ context.Context, _ *agentpb.InstallRequest) (*agentpb.InstallResult, error) {
	s.installCalls.Add(1)
	if s.installHook != nil {
		s.installHook()
	}
	if s.installErr != nil {
		return nil, s.installErr
	}
	return &agentpb.InstallResult{}, nil
}

func (s *mockAutomationServer) SelectStack(_ context.Context, _ *agentpb.SelectStackRequest) (*agentpb.SelectStackResult, error) {
	if s.selectStackErr != nil {
		return nil, s.selectStackErr
	}
	return &agentpb.SelectStackResult{}, nil
}

// TestWorkspaceInitializationStalled is a regression test for
// https://github.com/pulumi/pulumi-kubernetes-operator/issues/1073
// When workspace initialization fails (e.g., backend bucket not found), the workspace
// should be marked as Stalled instead of endlessly retrying or deleting the pod.
func TestWorkspaceInitializationStalled(t *testing.T) {
	// Start a dedicated envtest environment for these tests.
	testScheme := scheme.Scheme

	require.NoError(t, autov1alpha1.AddToScheme(testScheme))

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	k8sclient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)

	tests := []struct {
		name                string
		selectStackErr      error
		installErr          error
		stacks              []autov1alpha1.WorkspaceStack
		wantStalledReason   string
		wantMessageContains string
	}{
		{
			name:                "SelectStack failure marks workspace as stalled",
			selectStackErr:      grpcstatus.Error(codes.Unknown, "backend bucket not found"),
			stacks:              []autov1alpha1.WorkspaceStack{{Name: "dev", Create: ptr.To(true)}},
			wantStalledReason:   "InitializationFailed",
			wantMessageContains: "backend bucket not found",
		},
		{
			name:                "Install failure marks workspace as stalled",
			installErr:          grpcstatus.Error(codes.Aborted, "install failed: could not install dependencies"),
			wantStalledReason:   "InstallationFailed",
			wantMessageContains: "could not install dependencies",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			// Start a mock gRPC server
			lis, err := net.Listen("tcp", "localhost:0")
			if err != nil {
				t.Fatalf("failed to listen: %v", err)
			}
			mockSrv := &mockAutomationServer{
				pulumiVersion:  "3.100.0",
				selectStackErr: tt.selectStackErr,
				installErr:     tt.installErr,
			}
			grpcSrv := grpc.NewServer()
			agentpb.RegisterAutomationServiceServer(grpcSrv, mockSrv)
			go func() { _ = grpcSrv.Serve(lis) }()
			t.Cleanup(func() {
				grpcSrv.Stop()
				_ = lis.Close()
			})

			t.Setenv("WORKSPACE_LOCALHOST", lis.Addr().String())

			// Create the workspace
			workspaceName := fmt.Sprintf("ws-%s", utilrand.String(8))
			workspace := &autov1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{
					Name:      workspaceName,
					Namespace: "default",
				},
				Spec: autov1alpha1.WorkspaceSpec{
					Image:  "pulumi/pulumi:latest-nonroot",
					Stacks: tt.stacks,
				},
			}
			require.NoError(t, k8sclient.Create(ctx, workspace))

			t.Cleanup(func() { _ = k8sclient.Delete(ctx, workspace) })

			objName := types.NamespacedName{Name: workspaceName, Namespace: "default"}
			r := &WorkspaceReconciler{
				Client:   k8sclient,
				Scheme:   k8sclient.Scheme(),
				Recorder: record.NewFakeRecorder(10),
				ConnectionManager: &ConnectionManager{
					factory: &mockTokenSourceFactory{},
				},
			}

			// First reconciliation: creates StatefulSet and Service.
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
			require.NoError(t, err)

			require.NoError(t, k8sclient.Get(ctx, objName, workspace))

			// Mark the StatefulSet as ready.
			stsName := types.NamespacedName{Name: workspaceName + "-workspace", Namespace: "default"}
			sts := &appsv1.StatefulSet{}
			require.NoError(t, k8sclient.Get(ctx, stsName, sts))
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 1
			sts.Status.AvailableReplicas = 1
			sts.Status.CurrentRevision = testRevision
			sts.Status.CurrentReplicas = 1
			sts.Status.UpdateRevision = testRevision
			sts.Status.UpdatedReplicas = 1
			require.NoError(t, k8sclient.Status().Update(ctx, sts))

			// Create the Pod with a matching controller-revision-hash.
			podName := fmt.Sprintf("%s-workspace-0", workspaceName)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      podName,
					Namespace: "default",
					Labels:    map[string]string{"controller-revision-hash": testRevision},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "pulumi", Image: "pulumi/pulumi:latest-nonroot"},
					},
				},
			}
			require.NoError(t, k8sclient.Create(ctx, pod))

			// Second reconciliation: proceeds to gRPC initialization, which should stall.
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
			require.NoError(t, err)

			require.NoError(t, k8sclient.Get(ctx, objName, workspace))

			// Verify the workspace has a Stalled condition.
			stalled := meta.FindStatusCondition(workspace.Status.Conditions, autov1alpha1.WorkspaceStalled)
			require.NotNil(t, stalled, "expected Stalled condition on workspace")
			assert.Equal(t, metav1.ConditionTrue, stalled.Status)
			assert.Equal(t, tt.wantStalledReason, stalled.Reason)
			assert.Contains(t, stalled.Message, tt.wantMessageContains)

			// Verify Ready is False with the same reason.
			readyCond := meta.FindStatusCondition(workspace.Status.Conditions, autov1alpha1.WorkspaceReady)
			require.NotNil(t, readyCond, "expected Ready condition on workspace")
			assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
			assert.Equal(t, tt.wantStalledReason, readyCond.Reason)

			// Verify the pod still exists (not deleted).
			podCheck := &corev1.Pod{}
			require.NoError(t, k8sclient.Get(ctx, types.NamespacedName{Name: podName, Namespace: "default"}, podCheck))
			assert.Nil(t, podCheck.DeletionTimestamp, "pod should not be marked for deletion")
		})
	}
}

func TestWorkspaceSkipInstall(t *testing.T) {
	testScheme := scheme.Scheme
	require.NoError(t, autov1alpha1.AddToScheme(testScheme))

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	k8sclient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)

	tests := []struct {
		name             string
		projectInfo      *autov1alpha1.ProjectInfoSource
		wantInstallCalls int32
	}{
		{
			name:             "a source-backed workspace is installed",
			wantInstallCalls: 1,
		},
		{
			name:             "a project-info workspace is not installed",
			projectInfo:      &autov1alpha1.ProjectInfoSource{Name: "proj", Runtime: "go"},
			wantInstallCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			lis, err := net.Listen("tcp", "localhost:0")
			require.NoError(t, err)
			mockSrv := &mockAutomationServer{pulumiVersion: "3.100.0"}
			grpcSrv := grpc.NewServer()
			agentpb.RegisterAutomationServiceServer(grpcSrv, mockSrv)
			go func() { _ = grpcSrv.Serve(lis) }()
			t.Cleanup(func() {
				grpcSrv.Stop()
				_ = lis.Close()
			})
			t.Setenv("WORKSPACE_LOCALHOST", lis.Addr().String())

			workspaceName := fmt.Sprintf("ws-%s", utilrand.String(8))
			workspace := &autov1alpha1.Workspace{
				ObjectMeta: metav1.ObjectMeta{Name: workspaceName, Namespace: "default"},
				Spec: autov1alpha1.WorkspaceSpec{
					Image:       "pulumi/pulumi:latest-nonroot",
					ProjectInfo: tt.projectInfo,
				},
			}
			require.NoError(t, k8sclient.Create(ctx, workspace))
			t.Cleanup(func() { _ = k8sclient.Delete(ctx, workspace) })

			objName := types.NamespacedName{Name: workspaceName, Namespace: "default"}
			r := &WorkspaceReconciler{
				Client:            k8sclient,
				Scheme:            k8sclient.Scheme(),
				Recorder:          record.NewFakeRecorder(10),
				ConnectionManager: &ConnectionManager{factory: &mockTokenSourceFactory{}},
			}

			// First reconciliation: creates the StatefulSet and Service.
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
			require.NoError(t, err)

			// Mark the StatefulSet ready and create a matching Pod so the next reconcile reaches
			// the install step.
			stsName := types.NamespacedName{Name: workspaceName + "-workspace", Namespace: "default"}
			sts := &appsv1.StatefulSet{}
			require.NoError(t, k8sclient.Get(ctx, stsName, sts))
			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 1
			sts.Status.AvailableReplicas = 1
			sts.Status.CurrentRevision = testRevision
			sts.Status.CurrentReplicas = 1
			sts.Status.UpdateRevision = testRevision
			sts.Status.UpdatedReplicas = 1
			require.NoError(t, k8sclient.Status().Update(ctx, sts))

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-workspace-0", workspaceName),
					Namespace: "default",
					Labels:    map[string]string{"controller-revision-hash": testRevision},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "pulumi", Image: "pulumi/pulumi:latest-nonroot"}},
				},
			}
			require.NoError(t, k8sclient.Create(ctx, pod))

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
			require.NoError(t, err)

			assert.Equal(t, tt.wantInstallCalls, mockSrv.installCalls.Load(),
				"unexpected number of Install RPCs")

			require.NoError(t, k8sclient.Get(ctx, objName, workspace))
			readyCond := meta.FindStatusCondition(workspace.Status.Conditions, autov1alpha1.WorkspaceReady)
			require.NotNil(t, readyCond)
			assert.Equal(t, metav1.ConditionTrue, readyCond.Status, "workspace should become ready")
			assert.Nil(t, meta.FindStatusCondition(workspace.Status.Conditions, autov1alpha1.WorkspaceStalled))

		})
	}
}

// TestWorkspaceStatusConcurrentModification verifies that the Workspace
// controller's SSA-based status writes succeed even when another client
// concurrently modifies metadata (e.g. sets a label), which bumps the
// object's resourceVersion. The old Status().Update() approach would fail with
// a 409 Conflict; SSA ignores resourceVersion.
func TestWorkspaceStatusConcurrentModification(t *testing.T) {
	testScheme := scheme.Scheme
	require.NoError(t, autov1alpha1.AddToScheme(testScheme))

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })

	k8sclient, err := client.New(cfg, client.Options{Scheme: testScheme})
	require.NoError(t, err)

	ctx := t.Context()

	// Step 1: Create a Workspace.
	workspace := &autov1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "workspace-ssa-concurrent-modification",
			Namespace: "default",
		},
		Spec: autov1alpha1.WorkspaceSpec{
			Image: "pulumi/pulumi:latest-nonroot",
		},
	}
	require.NoError(t, k8sclient.Create(ctx, workspace))

	objName := types.NamespacedName{Name: workspace.Name, Namespace: workspace.Namespace}
	reconciler := &WorkspaceReconciler{
		Client:   k8sclient,
		Scheme:   k8sclient.Scheme(),
		Recorder: record.NewFakeRecorder(10),
		ConnectionManager: &ConnectionManager{
			factory: &mockTokenSourceFactory{},
		},
	}

	// Step 2: First reconciliation — creates StatefulSet/Service and writes status.
	_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
	require.NoError(t, err)

	require.NoError(t, k8sclient.Get(ctx, objName, workspace))
	staleVersion := workspace.ResourceVersion

	// Step 3: Simulate a concurrent metadata modification (e.g. another controller sets a label).
	fresh := &autov1alpha1.Workspace{}
	require.NoError(t, k8sclient.Get(ctx, objName, fresh))
	if fresh.Labels == nil {
		fresh.Labels = make(map[string]string)
	}
	fresh.Labels["test.example.com/concurrent-modification"] = "true"
	require.NoError(t, k8sclient.Update(ctx, fresh))

	assert.NotEqual(t, staleVersion, fresh.ResourceVersion,
		"server resourceVersion must have advanced past our local copy")

	// Step 4: Second reconciliation with the now-stale workspace object.
	// With Status().Update() this would 409; SSA must succeed.
	_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
	require.NoError(t, err)

	// Step 5: Verify the concurrent label and the status update are both present.
	var result autov1alpha1.Workspace
	require.NoError(t, k8sclient.Get(ctx, objName, &result))

	assert.Equal(t, "true", result.Labels["test.example.com/concurrent-modification"],
		"label from concurrent metadata write must be preserved")

	readyCond := meta.FindStatusCondition(result.Status.Conditions, autov1alpha1.WorkspaceReady)
	require.NotNil(t, readyCond, "expected Ready condition on workspace")
	assert.Equal(t, result.Generation, result.Status.ObservedGeneration,
		"ObservedGeneration must match the workspace generation")
}

// TestToSourceSpec covers the translation from Workspace.Spec source fields
// into the internal sourceSpec used for StatefulSet generation. The ProjectInfo
// variant (#1222) must round-trip from Workspace.Spec.ProjectInfo → sourceSpec.ProjectInfo.
func TestToSourceSpec(t *testing.T) {
	tests := []struct {
		name      string
		workspace *autov1alpha1.Workspace
		check     func(t *testing.T, got *sourceSpec)
	}{
		{
			name: "Git source",
			workspace: &autov1alpha1.Workspace{
				Spec: autov1alpha1.WorkspaceSpec{
					Git: &autov1alpha1.GitSource{URL: "https://example.com/repo.git", Ref: "main"},
				},
			},
			check: func(t *testing.T, got *sourceSpec) {
				require.NotNil(t, got.Git)
				assert.Equal(t, "https://example.com/repo.git", got.Git.URL)
				assert.Equal(t, "main", got.Git.Ref)
				assert.Nil(t, got.Flux)
				assert.Nil(t, got.Local)
				assert.Nil(t, got.ProjectInfo)
			},
		},
		{
			name: "Flux source",
			workspace: &autov1alpha1.Workspace{
				Spec: autov1alpha1.WorkspaceSpec{
					Flux: &autov1alpha1.FluxSource{Url: "http://flux/artifact.tgz", Digest: "sha256:abc"},
				},
			},
			check: func(t *testing.T, got *sourceSpec) {
				require.NotNil(t, got.Flux)
				assert.Equal(t, "http://flux/artifact.tgz", got.Flux.Url)
				assert.Nil(t, got.ProjectInfo)
			},
		},
		{
			name: "Local source",
			workspace: &autov1alpha1.Workspace{
				Spec: autov1alpha1.WorkspaceSpec{
					Local: &autov1alpha1.LocalSource{Dir: "/workspace/project"},
				},
			},
			check: func(t *testing.T, got *sourceSpec) {
				require.NotNil(t, got.Local)
				assert.Equal(t, "/workspace/project", got.Local.Dir)
				assert.Nil(t, got.ProjectInfo)
			},
		},
		{
			name: "ProjectInfo source (#1222)",
			workspace: &autov1alpha1.Workspace{
				Spec: autov1alpha1.WorkspaceSpec{
					ProjectInfo: &autov1alpha1.ProjectInfoSource{Name: "myproject", Runtime: "yaml"},
				},
			},
			check: func(t *testing.T, got *sourceSpec) {
				require.NotNil(t, got.ProjectInfo, "Workspace.Spec.ProjectInfo must be translated to sourceSpec.ProjectInfo")
				assert.Equal(t, "myproject", got.ProjectInfo.Name)
				assert.Equal(t, "yaml", got.ProjectInfo.Runtime)
				assert.Nil(t, got.Git)
				assert.Nil(t, got.Flux)
				assert.Nil(t, got.Local)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := newSourceSpec(tt.workspace)
			require.NotNil(t, got)
			tt.check(t, got)
		})
	}
}

// TestNewStatefulSet_ProjectInfoSource covers the destroy-from-state path (#1222):
// when sourceSpec has a ProjectInfo set, the generated StatefulSet must include a
// `fetch` init container that runs `agent init` with the projectInfo fields (so the
// agent writes a minimal Pulumi.yaml), exactly like the git/flux/local sources.
// The `bootstrap` init container stays copy-only.
func TestNewStatefulSet_ProjectInfoSource(t *testing.T) {
	w := &autov1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-project-info",
			Namespace: "default",
		},
		Spec: autov1alpha1.WorkspaceSpec{
			Image: "pulumi/pulumi:latest-nonroot",
		},
	}
	src := &sourceSpec{
		ProjectInfo: &projectInfoSource{
			Name:    "myproject",
			Runtime: "yaml",
		},
	}

	ss, err := newStatefulSet(context.Background(), w, src)
	require.NoError(t, err)

	initContainers := ss.Spec.Template.Spec.InitContainers

	t.Run("fetch init container runs agent init with projectInfo fields", func(t *testing.T) {
		var fetch *corev1.Container
		for i := range initContainers {
			if initContainers[i].Name == "fetch" {
				fetch = &initContainers[i]
				break
			}
		}
		require.NotNil(t, fetch, "expected a fetch init container for the projectInfo source")

		argsJoined := strings.Join(fetch.Args, " ")
		assert.Contains(t, argsJoined, "agent init", "fetch must invoke 'agent init'")
		assert.Contains(t, argsJoined, "--project-name", "fetch must pass the projectInfo name flag")
		assert.Contains(t, argsJoined, "--project-runtime", "fetch must pass the projectInfo runtime flag")

		envByName := map[string]string{}
		for _, e := range fetch.Env {
			envByName[e.Name] = e.Value
		}
		assert.Equal(t, "myproject", envByName["PROJECT_NAME"], "projectInfo project name must be passed via env")
		assert.Equal(t, "yaml", envByName["PROJECT_RUNTIME"], "projectInfo runtime must be passed via env")
	})

	t.Run("bootstrap init container only copies the agent binary", func(t *testing.T) {
		var bootstrap *corev1.Container
		for i := range initContainers {
			if initContainers[i].Name == "bootstrap" {
				bootstrap = &initContainers[i]
				break
			}
		}
		require.NotNil(t, bootstrap, "expected a bootstrap init container")
		argsJoined := strings.Join(bootstrap.Args, " ")
		assert.NotContains(t, argsJoined, "Pulumi.yaml",
			"bootstrap must not write Pulumi.yaml; that is the fetch container's job")
	})
}

func TestNewStatefulSet_AgentLogFormat(t *testing.T) {
	t.Setenv("AGENT_LOG_FORMAT", "json")
	src := &sourceSpec{ProjectInfo: &projectInfoSource{Name: "myproject", Runtime: "yaml"}}
	newWorkspace := func(env ...corev1.EnvVar) *autov1alpha1.Workspace {
		return &autov1alpha1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: "ws-log-format", Namespace: "default"},
			Spec:       autov1alpha1.WorkspaceSpec{Image: "pulumi/pulumi:latest-nonroot", Env: env},
		}
	}
	logFormat := func(c corev1.Container) []string {
		var values []string
		for _, e := range c.Env {
			if e.Name == "AGENT_LOG_FORMAT" {
				values = append(values, e.Value)
			}
		}
		return values
	}

	t.Run("the operator's format reaches every container", func(t *testing.T) {
		ss, err := newStatefulSet(context.Background(), newWorkspace(), src)
		require.NoError(t, err)
		spec := ss.Spec.Template.Spec
		for _, c := range append(spec.InitContainers, spec.Containers...) {
			assert.Equal(t, []string{"json"}, logFormat(c), c.Name)
		}
	})

	t.Run("a Workspace's own format overrides it", func(t *testing.T) {
		ss, err := newStatefulSet(context.Background(),
			newWorkspace(corev1.EnvVar{Name: "AGENT_LOG_FORMAT", Value: "console"}), src)
		require.NoError(t, err)
		pulumi := findContainer(ss.Spec.Template.Spec.Containers, "pulumi")
		require.NotNil(t, pulumi)
		assert.Equal(t, []string{"console"}, logFormat(*pulumi))
	})
}

func TestNewService(t *testing.T) {
	w := &autov1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ws-service",
			Namespace: "default",
		},
	}
	systemLabels := labelsForStatefulSet(w)

	t.Run("without a service template only system labels are set", func(t *testing.T) {
		svc := newService(w)
		assert.Equal(t, systemLabels, svc.Labels)
		assert.Nil(t, svc.Annotations)
		assert.Equal(t, systemLabels, svc.Spec.Selector)
	})

	t.Run("template annotations and labels are merged", func(t *testing.T) {
		wt := w.DeepCopy()
		wt.Spec.ServiceTemplate = &autov1alpha1.EmbeddedServiceTemplateSpec{
			Metadata: autov1alpha1.EmbeddedObjectMeta{
				Annotations: map[string]string{"prometheus.io/scrape": "true"},
				Labels:      map[string]string{"team": "platform"},
			},
		}

		svc := newService(wt)

		assert.Equal(t, map[string]string{"prometheus.io/scrape": "true"}, svc.Annotations)

		expectedLabels := map[string]string{"team": "platform"}
		for k, v := range systemLabels {
			expectedLabels[k] = v
		}
		assert.Equal(t, expectedLabels, svc.Labels)

		// The selector must remain the system labels only so pod routing is unaffected.
		assert.Equal(t, systemLabels, svc.Spec.Selector)
	})

	t.Run("system labels win over conflicting template labels", func(t *testing.T) {
		wt := w.DeepCopy()
		var conflictKey string
		for k := range systemLabels {
			conflictKey = k
			break
		}
		require.NotEmpty(t, conflictKey, "expected at least one system label")
		wt.Spec.ServiceTemplate = &autov1alpha1.EmbeddedServiceTemplateSpec{
			Metadata: autov1alpha1.EmbeddedObjectMeta{
				Labels: map[string]string{conflictKey: "hijacked"},
			},
		}

		svc := newService(wt)
		assert.Equal(t, systemLabels[conflictKey], svc.Labels[conflictKey],
			"system label value must not be overridden by the template")
	})
}

func TestMergePodTemplateSpec(t *testing.T) {

	tests := []struct {
		name     string
		base     *corev1.PodTemplateSpec
		overlay  *autov1alpha1.EmbeddedPodTemplateSpec
		expected *corev1.PodTemplateSpec
	}{
		{
			name: "merges the pulumi container",
			base: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "pulumi", Env: []corev1.EnvVar{{Name: "FOO", Value: "FOO"}}},
					},
				},
			},
			overlay: &autov1alpha1.EmbeddedPodTemplateSpec{
				Spec: &corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "pulumi", Env: []corev1.EnvVar{{Name: "BAR", Value: "BAR"}}},
					},
				},
			},
			expected: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "pulumi", Env: []corev1.EnvVar{{Name: "BAR", Value: "BAR"}, {Name: "FOO", Value: "FOO"}}},
					},
				},
			},
		},
		{
			name: "adds extra container(s)",
			base: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "pulumi"},
					},
				},
			},
			overlay: &autov1alpha1.EmbeddedPodTemplateSpec{
				Spec: &corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "extra"},
					},
				},
			},
			expected: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "extra"},
						{Name: "pulumi"},
					},
				},
			},
		},
		{
			name: "orders the initContainers",
			base: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "bootstrap", Image: "bootstrap"},
						{Name: "fetch", Image: "fetch"},
					},
				},
			},
			overlay: &autov1alpha1.EmbeddedPodTemplateSpec{
				Spec: &corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "overlay", Image: "overlay"},
						{Name: "another", Image: "another"},
					},
				},
			},
			expected: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "bootstrap", Image: "bootstrap"},
						{Name: "fetch", Image: "fetch"},
						{Name: "overlay", Image: "overlay"},
						{Name: "another", Image: "another"},
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)
			merged, err := mergePodTemplateSpec(t.Context(), tc.base, tc.overlay)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(merged).To(Equal(tc.expected))
		})
	}
}

func TestWorkspaceInitializedAnnotationSurvivesConcurrentPodStatusWrite(t *testing.T) {
	testScheme := scheme.Scheme
	require.NoError(t, autov1alpha1.AddToScheme(testScheme))

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	k8sclient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)

	ctx := t.Context()

	workspaceName := fmt.Sprintf("ws-%s", utilrand.String(8))
	podName := workspaceName + "-workspace-0"
	podKey := types.NamespacedName{Name: podName, Namespace: "default"}

	lis, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	mockSrv := &mockAutomationServer{pulumiVersion: "3.202.0"}
	grpcSrv := grpc.NewServer()
	agentpb.RegisterAutomationServiceServer(grpcSrv, mockSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})
	t.Setenv("WORKSPACE_LOCALHOST", lis.Addr().String())

	// The kubelet writes pod status while the operator runs initialization. This
	// advances the pod's resourceVersion past the copy the reconciler holds.
	mockSrv.installHook = func() {
		fresh := &corev1.Pod{}
		require.NoError(t, k8sclient.Get(ctx, podKey, fresh))
		fresh.Status.Phase = corev1.PodRunning
		fresh.Status.Message = "concurrent kubelet status write"
		require.NoError(t, k8sclient.Status().Update(ctx, fresh))
	}

	workspace := &autov1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workspaceName,
			Namespace: "default",
		},
		Spec: autov1alpha1.WorkspaceSpec{
			Image:  "pulumi/pulumi:latest-nonroot",
			Stacks: []autov1alpha1.WorkspaceStack{{Name: "dev", Create: ptr.To(true)}},
		},
	}
	require.NoError(t, k8sclient.Create(ctx, workspace))
	t.Cleanup(func() { _ = k8sclient.Delete(ctx, workspace) })

	objName := types.NamespacedName{Name: workspaceName, Namespace: "default"}
	r := &WorkspaceReconciler{
		Client:   k8sclient,
		Scheme:   k8sclient.Scheme(),
		Recorder: record.NewFakeRecorder(10),
		ConnectionManager: &ConnectionManager{
			factory: &mockTokenSourceFactory{},
		},
	}

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
	require.NoError(t, err)

	stsName := types.NamespacedName{Name: workspaceName + "-workspace", Namespace: "default"}
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sclient.Get(ctx, stsName, sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.AvailableReplicas = 1
	sts.Status.CurrentRevision = testRevision
	sts.Status.CurrentReplicas = 1
	sts.Status.UpdateRevision = testRevision
	sts.Status.UpdatedReplicas = 1
	require.NoError(t, k8sclient.Status().Update(ctx, sts))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: "default",
			Labels:    map[string]string{"controller-revision-hash": testRevision},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "pulumi", Image: "pulumi/pulumi:latest-nonroot"},
			},
		},
	}
	require.NoError(t, k8sclient.Create(ctx, pod))
	staleVersion := pod.ResourceVersion

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
	require.NoError(t, err)

	got := &corev1.Pod{}
	require.NoError(t, k8sclient.Get(ctx, podKey, got), "the pod must not be deleted")
	assert.Nil(t, got.DeletionTimestamp, "the pod must not be marked for deletion")
	assert.NotEqual(t, staleVersion, got.ResourceVersion,
		"the pod's resourceVersion must have advanced past the reconciler's copy")
	assert.Equal(t, "true", got.Annotations[PodAnnotationInitialized])

	require.NoError(t, k8sclient.Get(ctx, objName, workspace))
	ready := meta.FindStatusCondition(workspace.Status.Conditions, autov1alpha1.WorkspaceReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, "Succeeded", ready.Reason)
}

func TestWorkspacePodRetainedWhenInitializedAnnotationCannotBeApplied(t *testing.T) {
	testScheme := scheme.Scheme
	require.NoError(t, autov1alpha1.AddToScheme(testScheme))

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	k8sclient, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)

	ctx := t.Context()

	workspaceName := fmt.Sprintf("ws-%s", utilrand.String(8))
	podName := workspaceName + "-workspace-0"
	podKey := types.NamespacedName{Name: podName, Namespace: "default"}

	lis, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	mockSrv := &mockAutomationServer{pulumiVersion: "3.202.0"}
	grpcSrv := grpc.NewServer()
	agentpb.RegisterAutomationServiceServer(grpcSrv, mockSrv)
	go func() { _ = grpcSrv.Serve(lis) }()
	t.Cleanup(func() {
		grpcSrv.Stop()
		_ = lis.Close()
	})
	t.Setenv("WORKSPACE_LOCALHOST", lis.Addr().String())

	applyErr := apierrors.NewConflict(
		schema.GroupResource{Resource: "pods"}, podName, errors.New("simulated field ownership conflict"))
	failingClient := interceptor.NewClient(k8sclient, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, isPod := obj.(*corev1.Pod); isPod {
				return applyErr
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	workspace := &autov1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workspaceName,
			Namespace: "default",
		},
		Spec: autov1alpha1.WorkspaceSpec{
			Image:  "pulumi/pulumi:latest-nonroot",
			Stacks: []autov1alpha1.WorkspaceStack{{Name: "dev", Create: ptr.To(true)}},
		},
	}
	require.NoError(t, k8sclient.Create(ctx, workspace))
	t.Cleanup(func() { _ = k8sclient.Delete(ctx, workspace) })

	objName := types.NamespacedName{Name: workspaceName, Namespace: "default"}
	r := &WorkspaceReconciler{
		Client:   failingClient,
		Scheme:   k8sclient.Scheme(),
		Recorder: record.NewFakeRecorder(10),
		ConnectionManager: &ConnectionManager{
			factory: &mockTokenSourceFactory{},
		},
	}

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
	require.NoError(t, err)

	stsName := types.NamespacedName{Name: workspaceName + "-workspace", Namespace: "default"}
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sclient.Get(ctx, stsName, sts))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.Replicas = 1
	sts.Status.ReadyReplicas = 1
	sts.Status.AvailableReplicas = 1
	sts.Status.CurrentRevision = testRevision
	sts.Status.CurrentReplicas = 1
	sts.Status.UpdateRevision = testRevision
	sts.Status.UpdatedReplicas = 1
	require.NoError(t, k8sclient.Status().Update(ctx, sts))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: "default",
			Labels:    map[string]string{"controller-revision-hash": testRevision},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "pulumi", Image: "pulumi/pulumi:latest-nonroot"},
			},
		},
	}
	require.NoError(t, k8sclient.Create(ctx, pod))

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
	require.Error(t, err, "a failed apply must surface as a reconcile error so the request is requeued")
	assert.Contains(t, err.Error(), "failed to mark the pod as initialized")

	got := &corev1.Pod{}
	require.NoError(t, k8sclient.Get(ctx, podKey, got), "the pod must be retained, not deleted")
	assert.Nil(t, got.DeletionTimestamp, "the pod must not be marked for deletion")
	assert.NotContains(t, got.Annotations, PodAnnotationInitialized)
}

func TestStatefulSetReadyPredicate_FiresOnEitherReadinessTransition(t *testing.T) {
	ready := func() *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 1,
				CurrentRevision:    testRevision,
				UpdateRevision:     testRevision,
				AvailableReplicas:  1,
			},
		}
	}
	notReady := func() *appsv1.StatefulSet {
		ss := ready()
		ss.Status.AvailableReplicas = 0
		return ss
	}

	var p statefulSetReadyPredicate

	tests := []struct {
		name string
		old  *appsv1.StatefulSet
		new  *appsv1.StatefulSet
		want bool
	}{
		{"gains readiness", notReady(), ready(), true},
		{"loses readiness", ready(), notReady(), true},
		{"stays ready", ready(), ready(), false},
		{"stays not ready", notReady(), notReady(), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new})
			assert.Equal(t, tt.want, got)
		})
	}

	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: nil, ObjectNew: ready()}))
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: ready(), ObjectNew: nil}))
}

func TestWorkspaceReportsMissingServiceAccount(t *testing.T) {
	ctx := context.Background()

	testScheme := scheme.Scheme
	require.NoError(t, autov1alpha1.AddToScheme(testScheme))

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "crd", "bases"),
		},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	k8sclient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	require.NoError(t, err)

	saName := fmt.Sprintf("absent-sa-%s", utilrand.String(8))
	workspaceName := fmt.Sprintf("ws-%s", utilrand.String(8))
	workspace := &autov1alpha1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name:      workspaceName,
			Namespace: "default",
		},
		Spec: autov1alpha1.WorkspaceSpec{
			Image:              "pulumi/pulumi:latest-nonroot",
			ServiceAccountName: saName,
		},
	}
	require.NoError(t, k8sclient.Create(ctx, workspace))
	t.Cleanup(func() { _ = k8sclient.Delete(ctx, workspace) })

	objName := types.NamespacedName{Name: workspaceName, Namespace: "default"}
	r := &WorkspaceReconciler{
		Client:   k8sclient,
		Scheme:   k8sclient.Scheme(),
		Recorder: record.NewFakeRecorder(10),
	}

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: objName})
	require.NoError(t, err)
	require.NoError(t, k8sclient.Get(ctx, objName, workspace))

	ready := meta.FindStatusCondition(workspace.Status.Conditions, autov1alpha1.WorkspaceReady)
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, ConditionReasonServiceAccountNotFound, ready.Reason)
	assert.Contains(t, ready.Message, saName)
	assert.Contains(t, ready.Message, "default")

	t.Run("the statefulset is still created so the pod starts once the account exists", func(t *testing.T) {
		sts := &appsv1.StatefulSet{}
		stsName := types.NamespacedName{Name: workspaceName + "-workspace", Namespace: "default"}
		require.NoError(t, k8sclient.Get(ctx, stsName, sts))
	})

}
