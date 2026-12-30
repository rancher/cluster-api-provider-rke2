/*
Copyright 2026 SUSE.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	kubeyaml "sigs.k8s.io/yaml"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/cluster-api/util/conditions"

	bootstrapv1 "github.com/rancher/cluster-api-provider-rke2/bootstrap/api/v1beta2"
	controlplanev1 "github.com/rancher/cluster-api-provider-rke2/controlplane/api/v1beta2"
	"github.com/rancher/cluster-api-provider-rke2/pkg/rke2"
)

func TestJoinWorkerNodeUninitializedTaint(t *testing.T) {
	tests := []struct {
		name       string
		nodeTaints []string
		want       []string
	}{
		{
			name:       "adds the taint after the configured taints",
			nodeTaints: []string{"example.com/dedicated=gpu:NoSchedule"},
			want:       []string{"example.com/dedicated=gpu:NoSchedule", "node.cluster.x-k8s.io/uninitialized:NoSchedule"},
		},
		{
			name:       "keeps a configured taint with the same key and effect",
			nodeTaints: []string{"node.cluster.x-k8s.io/uninitialized=true:NoSchedule"},
			want:       []string{"node.cluster.x-k8s.io/uninitialized=true:NoSchedule"},
		},
		{
			name:       "adds the taint when the same key has another effect",
			nodeTaints: []string{"node.cluster.x-k8s.io/uninitialized:NoExecute"},
			want:       []string{"node.cluster.x-k8s.io/uninitialized:NoExecute", "node.cluster.x-k8s.io/uninitialized:NoSchedule"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			tokenSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-token", Namespace: "default"},
				Data:       map[string][]byte{"value": []byte("test-token")},
			}
			r := &RKE2ConfigReconciler{Client: fake.NewClientBuilder().WithObjects(tokenSecret).Build()}
			scope := &Scope{
				Logger: logr.Discard(),
				Config: &bootstrapv1.RKE2Config{
					ObjectMeta: metav1.ObjectMeta{Name: "test-config", Namespace: "default"},
					Spec: bootstrapv1.RKE2ConfigSpec{
						AgentConfig: bootstrapv1.RKE2AgentConfig{NodeTaints: tt.nodeTaints},
					},
				},
				Machine: &clusterv1.Machine{Spec: clusterv1.MachineSpec{Version: "v1.34.2+rke2r1"}},
				Cluster: &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
				ControlPlane: &controlplanev1.RKE2ControlPlane{
					Status: controlplanev1.RKE2ControlPlaneStatus{AvailableServerIPs: []string{"10.0.0.1"}},
				},
			}

			_, err := r.joinWorker(t.Context(), scope)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(scope.Config.Spec.AgentConfig.NodeTaints).To(Equal(tt.nodeTaints))

			bootstrapSecret := &corev1.Secret{}
			g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(scope.Config), bootstrapSecret)).To(Succeed())

			var userData struct {
				WriteFiles []bootstrapv1.File `json:"write_files"`
			}
			g.Expect(kubeyaml.Unmarshal(bootstrapSecret.Data["value"], &userData)).To(Succeed())

			var config struct {
				NodeTaints []string `json:"node-taint"`
			}
			for _, file := range userData.WriteFiles {
				if file.Path == rke2.DefaultRKE2ConfigLocation {
					g.Expect(kubeyaml.Unmarshal([]byte(file.Content), &config)).To(Succeed())
				}
			}
			g.Expect(config.NodeTaints).To(Equal(tt.want))
		})
	}
}

func TestJoinWorkerRotatesRegistrationAddress(t *testing.T) {
	g := NewWithT(t)

	tokenSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster-token", Namespace: "default"},
		Data:       map[string][]byte{"value": []byte("test-token")},
	}
	r := &RKE2ConfigReconciler{Client: fake.NewClientBuilder().WithObjects(tokenSecret).Build()}
	controlPlane := &controlplanev1.RKE2ControlPlane{
		Status: controlplanev1.RKE2ControlPlaneStatus{AvailableServerIPs: []string{"10.0.0.1", "10.0.0.2"}},
	}

	var servers []string

	for _, name := range []string{"worker-0", "worker-1", "worker-2"} {
		scope := &Scope{
			Logger:       logr.Discard(),
			Config:       &bootstrapv1.RKE2Config{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}},
			Machine:      &clusterv1.Machine{Spec: clusterv1.MachineSpec{Version: "v1.34.2+rke2r1"}},
			Cluster:      &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
			ControlPlane: controlPlane,
		}

		_, err := r.joinWorker(t.Context(), scope)
		g.Expect(err).NotTo(HaveOccurred())

		bootstrapSecret := &corev1.Secret{}
		g.Expect(r.Get(t.Context(), client.ObjectKeyFromObject(scope.Config), bootstrapSecret)).To(Succeed())

		var userData struct {
			WriteFiles []bootstrapv1.File `json:"write_files"`
		}
		g.Expect(kubeyaml.Unmarshal(bootstrapSecret.Data["value"], &userData)).To(Succeed())

		var config struct {
			Server string `json:"server"`
		}
		for _, file := range userData.WriteFiles {
			if file.Path == rke2.DefaultRKE2ConfigLocation {
				g.Expect(kubeyaml.Unmarshal([]byte(file.Content), &config)).To(Succeed())
			}
		}

		servers = append(servers, config.Server)
	}

	g.Expect(servers).To(Equal([]string{"https://10.0.0.1:9345", "https://10.0.0.2:9345", "https://10.0.0.1:9345"}))
}

func TestRoundRobinPick(t *testing.T) {
	servers := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	clusterA := client.ObjectKey{Namespace: "default", Name: "cluster-a"}
	clusterB := client.ObjectKey{Namespace: "default", Name: "cluster-b"}

	t.Run("rotates through the servers", func(t *testing.T) {
		g := NewWithT(t)

		var rr roundRobin

		picked := make([]string, 0, 4)
		for range 4 {
			picked = append(picked, rr.pick(clusterA, servers))
		}

		g.Expect(picked).To(Equal([]string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.1"}))
	})

	t.Run("keeps a separate position per cluster", func(t *testing.T) {
		g := NewWithT(t)

		var rr roundRobin

		g.Expect(rr.pick(clusterA, servers)).To(Equal("10.0.0.1"))
		g.Expect(rr.pick(clusterB, servers)).To(Equal("10.0.0.1"))
		g.Expect(rr.pick(clusterA, servers)).To(Equal("10.0.0.2"))
	})

	t.Run("wraps when the server list shrinks", func(t *testing.T) {
		g := NewWithT(t)

		var rr roundRobin

		rr.pick(clusterA, servers)
		rr.pick(clusterA, servers)

		g.Expect(rr.pick(clusterA, servers[:2])).To(Equal("10.0.0.1"))
	})

	t.Run("spreads concurrent picks evenly", func(t *testing.T) {
		g := NewWithT(t)

		var (
			rr     roundRobin
			mu     sync.Mutex
			wg     sync.WaitGroup
			counts = map[string]int{}
		)

		for range 30 {
			wg.Go(func() {
				server := rr.pick(clusterA, servers)

				mu.Lock()
				counts[server]++
				mu.Unlock()
			})
		}

		wg.Wait()

		g.Expect(counts).To(Equal(map[string]int{"10.0.0.1": 10, "10.0.0.2": 10, "10.0.0.3": 10}))
	})
}

type fakeClusterCache struct {
	clustercache.ClusterCache

	client        client.Client
	err           error
	getClientCall int
	lastCluster   client.ObjectKey
}

func (f *fakeClusterCache) GetClient(_ context.Context, cluster client.ObjectKey) (client.Client, error) {
	f.getClientCall++
	f.lastCluster = cluster

	if f.err != nil {
		return nil, f.err
	}

	return f.client, nil
}

func newNodeAnnotationsTestScheme(g Gomega) *runtime.Scheme {
	s := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(s)).To(Succeed())
	g.Expect(clusterv1.AddToScheme(s)).To(Succeed())
	g.Expect(bootstrapv1.AddToScheme(s)).To(Succeed())
	g.Expect(controlplanev1.AddToScheme(s)).To(Succeed())

	return s
}

func newReadyWorkerFixtures(nodeAnnotations map[string]string, nodeRefName string) (*clusterv1.Cluster, *clusterv1.Machine, *bootstrapv1.RKE2Config) {
	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Status: clusterv1.ClusterStatus{
			Initialization: clusterv1.ClusterInitializationStatus{
				InfrastructureProvisioned: ptr.To(true),
			},
		},
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-0",
			Namespace: "default",
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: cluster.Name,
			Version:     "v1.34.2+rke2r1",
		},
	}
	if nodeRefName != "" {
		machine.Status.NodeRef = clusterv1.MachineNodeReference{Name: nodeRefName}
	}

	secretName := "worker-0-config"
	config := &bootstrapv1.RKE2Config{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: clusterv1.GroupVersion.String(),
					Kind:       "Machine",
					Name:       machine.Name,
					UID:        types.UID("machine-uid"),
					Controller: ptr.To(true),
				},
			},
		},
		Spec: bootstrapv1.RKE2ConfigSpec{
			AgentConfig: bootstrapv1.RKE2AgentConfig{
				NodeAnnotations: nodeAnnotations,
			},
		},
		Status: bootstrapv1.RKE2ConfigStatus{
			Initialization: bootstrapv1.RKE2ConfigInitializationStatus{
				DataSecretCreated: ptr.To(true),
			},
			DataSecretName: ptr.To(secretName),
			Conditions: []metav1.Condition{
				{
					Type:               bootstrapv1.RKE2ConfigDataSecretAvailableCondition,
					Status:             metav1.ConditionTrue,
					Reason:             bootstrapv1.RKE2ConfigDataSecretAvailableReason,
					LastTransitionTime: metav1.Now(),
				},
				{
					Type:               bootstrapv1.RKE2ConfigCertificatesAvailableCondition,
					Status:             metav1.ConditionTrue,
					Reason:             bootstrapv1.RKE2ConfigCertificatesAvailableReason,
					LastTransitionTime: metav1.Now(),
				},
			},
		},
	}

	return cluster, machine, config
}

func newWorkloadFakeClient(s *runtime.Scheme, patchCount *int, objs ...client.Object) client.Client {
	return newWorkloadFakeClientWithErrors(s, patchCount, nil, nil, objs...)
}

func newWorkloadFakeClientWithErrors(s *runtime.Scheme, patchCount *int, getErr, patchErr error, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if getErr != nil {
					return getErr
				}

				return c.Get(ctx, key, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				*patchCount++

				if patchErr != nil {
					return patchErr
				}

				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
}

func assertBootstrapReadyConditions(g Gomega, mgmtClient client.Client, configKey client.ObjectKey) {
	updated := &bootstrapv1.RKE2Config{}
	g.Expect(mgmtClient.Get(context.Background(), configKey, updated)).To(Succeed())
	g.Expect(ptr.Deref(updated.Status.Initialization.DataSecretCreated, false)).To(BeTrue())
	g.Expect(conditions.IsTrue(updated, bootstrapv1.RKE2ConfigDataSecretAvailableCondition)).To(BeTrue())
	g.Expect(conditions.IsTrue(updated, bootstrapv1.RKE2ConfigCertificatesAvailableCondition)).To(BeTrue())
	g.Expect(conditions.IsTrue(updated, bootstrapv1.RKE2ConfigReadyCondition)).To(BeTrue())
}

func TestReconcileWorkerNodeAnnotations(t *testing.T) {
	t.Run("patches configured annotations while preserving unrelated metadata", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		desired := map[string]string{"example.com/role": "gpu", "test": "true"}
		cluster, machine, config := newReadyWorkerFixtures(desired, "node-0")
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   "node-0",
				Labels: map[string]string{"existing-label": "keep"},
				Annotations: map[string]string{
					clusterv1.MachineAnnotation: "worker-0",
					"unrelated.io/annotation":   "keep",
				},
			},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount, node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(cache.getClientCall).To(Equal(1))
		g.Expect(cache.lastCluster).To(Equal(client.ObjectKeyFromObject(cluster)))
		g.Expect(patchCount).To(Equal(1))

		updatedNode := &corev1.Node{}
		g.Expect(workloadClient.Get(t.Context(), client.ObjectKey{Name: "node-0"}, updatedNode)).To(Succeed())
		g.Expect(updatedNode.Labels).To(Equal(map[string]string{"existing-label": "keep"}))
		g.Expect(updatedNode.Annotations).To(Equal(map[string]string{
			clusterv1.MachineAnnotation: "worker-0",
			"unrelated.io/annotation":   "keep",
			"example.com/role":          "gpu",
			"test":                      "true",
		}))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("updates annotation value when existing value differs", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		desired := map[string]string{"example.com/tier": "compute"}
		cluster, machine, config := newReadyWorkerFixtures(desired, "node-0")
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-0",
				Annotations: map[string]string{
					clusterv1.MachineAnnotation: "worker-0",
					"example.com/tier":          "general",
					"unrelated.io/annotation":   "keep",
				},
			},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount, node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(patchCount).To(Equal(1))

		updatedNode := &corev1.Node{}
		g.Expect(workloadClient.Get(t.Context(), client.ObjectKey{Name: "node-0"}, updatedNode)).To(Succeed())
		g.Expect(updatedNode.Annotations).To(Equal(map[string]string{
			clusterv1.MachineAnnotation: "worker-0",
			"example.com/tier":          "compute",
			"unrelated.io/annotation":   "keep",
		}))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("skips patching when desired annotations already match", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		desired := map[string]string{"test": "true"}
		cluster, machine, config := newReadyWorkerFixtures(desired, "node-0")
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-0",
				Annotations: map[string]string{
					clusterv1.MachineAnnotation: "worker-0",
					"test":                      "true",
					"extra":                     "value",
				},
			},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount, node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(cache.getClientCall).To(Equal(1))
		g.Expect(patchCount).To(Equal(0))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("applies empty-string annotation value and stays idempotent", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		desired := map[string]string{"example.com/empty": ""}
		cluster, machine, config := newReadyWorkerFixtures(desired, "node-0")
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-0",
				Annotations: map[string]string{
					clusterv1.MachineAnnotation: "worker-0",
					"unrelated.io/annotation":   "keep",
				},
			},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount, node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(patchCount).To(Equal(1))

		updatedNode := &corev1.Node{}
		g.Expect(workloadClient.Get(t.Context(), client.ObjectKey{Name: "node-0"}, updatedNode)).To(Succeed())
		g.Expect(updatedNode.Annotations).To(Equal(map[string]string{
			clusterv1.MachineAnnotation: "worker-0",
			"unrelated.io/annotation":   "keep",
			"example.com/empty":         "",
		}))

		res, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(patchCount).To(Equal(1))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("requeues without patching when node lacks machine annotation", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-0"},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount, node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: DefaultRequeueAfter}))
		g.Expect(patchCount).To(Equal(0))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("skips patching without requeuing when machine annotation mismatches", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-0",
				Annotations: map[string]string{clusterv1.MachineAnnotation: "other-machine"},
			},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount, node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(patchCount).To(Equal(0))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("waits without invoking cluster cache when NodeRef is missing", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "")
		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		cache := &fakeClusterCache{}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(cache.getClientCall).To(Equal(0))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("requeues gracefully when workload node is not found", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "missing-node")

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: DefaultRequeueAfter}))
		g.Expect(patchCount).To(Equal(0))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("requeues when cluster cache reports wrapped cluster not connected", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		cache := &fakeClusterCache{err: fmt.Errorf("error getting client: %w", clustercache.ErrClusterNotConnected)}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: DefaultRequeueAfter}))
		g.Expect(cache.getClientCall).To(Equal(1))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("returns error on unexpected cluster cache error without degrading readiness", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		config.Generation = 3
		config.Status.ObservedGeneration = 2
		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		cache := &fakeClusterCache{err: errors.New("boom")}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).To(MatchError(ContainSubstring("getting workload cluster client: boom")))
		g.Expect(cache.getClientCall).To(Equal(1))

		updated := &bootstrapv1.RKE2Config{}
		g.Expect(mgmtClient.Get(t.Context(), client.ObjectKeyFromObject(config), updated)).To(Succeed())
		g.Expect(updated.Status.ObservedGeneration).To(Equal(int64(2)))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("returns error on non-NotFound workload node get error without degrading readiness", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		config.Generation = 3
		config.Status.ObservedGeneration = 2

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClientWithErrors(s, &patchCount, errors.New("apiserver timeout"), nil)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).To(MatchError(ContainSubstring("getting workload node node-0: apiserver timeout")))
		g.Expect(patchCount).To(Equal(0))

		updated := &bootstrapv1.RKE2Config{}
		g.Expect(mgmtClient.Get(t.Context(), client.ObjectKeyFromObject(config), updated)).To(Succeed())
		g.Expect(updated.Status.ObservedGeneration).To(Equal(int64(2)))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("returns error when workload node patch fails without degrading readiness", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		config.Generation = 3
		config.Status.ObservedGeneration = 2
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-0",
				Annotations: map[string]string{clusterv1.MachineAnnotation: "worker-0"},
			},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClientWithErrors(s, &patchCount, nil, errors.New("patch rejected"), node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).To(And(
			MatchError(ContainSubstring("patching annotations on workload node node-0")),
			MatchError(ContainSubstring("patch rejected")),
		))
		g.Expect(patchCount).To(Equal(1))

		updated := &bootstrapv1.RKE2Config{}
		g.Expect(mgmtClient.Get(t.Context(), client.ObjectKeyFromObject(config), updated)).To(Succeed())
		g.Expect(updated.Status.ObservedGeneration).To(Equal(int64(2)))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("returns error when ClusterCache is nil without panicking", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		config.Generation = 3
		config.Status.ObservedGeneration = 2
		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s}

		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).To(MatchError(ContainSubstring("cluster cache is not configured")))

		updated := &bootstrapv1.RKE2Config{}
		g.Expect(mgmtClient.Get(t.Context(), client.ObjectKeyFromObject(config), updated)).To(Succeed())
		g.Expect(updated.Status.ObservedGeneration).To(Equal(int64(2)))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("skips control-plane-owned config without invoking cluster cache", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "cp-0")
		cp := &controlplanev1.RKE2ControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cp", Namespace: "default"},
		}
		machine.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: controlplanev1.GroupVersion.String(),
				Kind:       "RKE2ControlPlane",
				Name:       cp.Name,
				UID:        types.UID("cp-uid"),
				Controller: ptr.To(true),
			},
		}
		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, cp, machine, config).WithStatusSubresource(config).Build()
		cache := &fakeClusterCache{}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(cache.getClientCall).To(Equal(0))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("skips control-plane-labeled machine without invoking cluster cache", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "cp-0")
		machine.Labels = map[string]string{clusterv1.MachineControlPlaneLabel: ""}
		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		cache := &fakeClusterCache{}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(cache.getClientCall).To(Equal(0))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})

	t.Run("returns early when nodeAnnotations is empty or nil", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			annotations map[string]string
		}{
			{name: "nil", annotations: nil},
			{name: "empty", annotations: map[string]string{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := NewWithT(t)
				s := newNodeAnnotationsTestScheme(g)
				cluster, machine, config := newReadyWorkerFixtures(tc.annotations, "node-0")
				mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
				cache := &fakeClusterCache{}
				r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

				res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(res).To(Equal(ctrl.Result{}))
				g.Expect(cache.getClientCall).To(Equal(0))
				assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
			})
		}
	})

	t.Run("skips deleting machine and deleting cluster without invoking cluster cache", func(t *testing.T) {
		now := metav1.Now()
		for _, tc := range []struct {
			name          string
			deleteMachine bool
			deleteCluster bool
		}{
			{name: "deleting machine", deleteMachine: true},
			{name: "deleting cluster", deleteCluster: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := NewWithT(t)
				s := newNodeAnnotationsTestScheme(g)
				cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
				if tc.deleteMachine {
					machine.Finalizers = []string{clusterv1.MachineFinalizer}
					machine.DeletionTimestamp = &now
				}
				if tc.deleteCluster {
					cluster.Finalizers = []string{clusterv1.ClusterFinalizer}
					cluster.DeletionTimestamp = &now
				}
				mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
				cache := &fakeClusterCache{}
				r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

				res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(res).To(Equal(ctrl.Result{}))
				g.Expect(cache.getClientCall).To(Equal(0))
				assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
			})
		}
	})

	t.Run("restores status on pivot and patches worker node annotations", func(t *testing.T) {
		g := NewWithT(t)
		s := newNodeAnnotationsTestScheme(g)
		cluster, machine, config := newReadyWorkerFixtures(map[string]string{"test": "true"}, "node-0")
		machine.Spec.Bootstrap.DataSecretName = ptr.To("worker-0-config")
		config.Status = bootstrapv1.RKE2ConfigStatus{}
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-0",
				Annotations: map[string]string{clusterv1.MachineAnnotation: "worker-0"},
			},
		}

		var patchCount int

		mgmtClient := fake.NewClientBuilder().WithScheme(s).WithObjects(cluster, machine, config).WithStatusSubresource(config).Build()
		workloadClient := newWorkloadFakeClient(s, &patchCount, node)
		cache := &fakeClusterCache{client: workloadClient}
		r := &RKE2ConfigReconciler{Client: mgmtClient, Scheme: s, ClusterCache: cache}

		res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res).To(Equal(ctrl.Result{}))
		g.Expect(patchCount).To(Equal(1))

		updatedNode := &corev1.Node{}
		g.Expect(workloadClient.Get(t.Context(), client.ObjectKey{Name: "node-0"}, updatedNode)).To(Succeed())
		g.Expect(updatedNode.Annotations).To(HaveKeyWithValue("test", "true"))
		assertBootstrapReadyConditions(g, mgmtClient, client.ObjectKeyFromObject(config))
	})
}
