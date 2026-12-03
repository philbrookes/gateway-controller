package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

const (
	proxyStartupTimeout = 3 * time.Minute
	// proxyReloadTimeout bounds the runtime half of the reload chain:
	// kubelet ConfigMap volume projection plus the Praxis config
	// watcher applying the new configuration. The measured worst case
	// in isolation is ~80s (issue #115); 4 minutes is 3x that margin
	// for full-suite load on a single-node kind cluster.
	proxyReloadTimeout = 4 * time.Minute
	// proxyPublishTimeout bounds the controller half: rendering the
	// updated configuration into the ConfigMap. It stays well inside
	// proxyReloadTimeout so an unpublished configuration fails fast at
	// the publication assertion, attributed to the controller rather
	// than to runtime propagation (issue #115).
	proxyPublishTimeout = 1 * time.Minute
	proxyRequestTimeout = 10 * time.Second
	proxyPollInterval   = 2 * time.Second
	proxyInitialPort    = int32(18080)
	proxyUpdatedPort    = int32(18081)
	adminAPIPort        = 19901
)

var _ = Describe("Proxy runtime", func() {
	// The spec timeout must exceed the sum of the per-phase budgets —
	// 3m startup, 1m publication, 4m reload, 3m rollout, plus update
	// round-trips — so an expired wait reports its own phase timeout
	// and names the phase that blocked, not the spec timeout.
	It("hot reloads filters without restarting and rolls out listener changes", SpecTimeout(12*time.Minute),
		func(ctx context.Context) {
			image := os.Getenv("PRAXIS_E2E_IMAGE")
			Expect(image).NotTo(BeEmpty(), "set PRAXIS_E2E_IMAGE to a verified Praxis runtime image available to the cluster")

			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-e2e-"}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx context.Context) error {
				if CurrentSpecReport().Failed() {
					dumpProxyDiagnostics(ctx, namespace.Name)
				}
				return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
			})

			proxy := &proxyv1alpha1.Proxy{
				ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: namespace.Name},
				Spec: proxyv1alpha1.ProxySpec{
					Image: image, Replicas: new(int32(1)),
					Listeners: []proxyv1alpha1.PraxisListener{{
						Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"},
					}},
					FilterChains: []proxyv1alpha1.ProxyFilterChain{{
						Name: "main",
						Filters: []proxyv1alpha1.PraxisFilterEntry{{
							Name: "response", InlineFilter: staticResponse("v1"),
						}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
			key := client.ObjectKeyFromObject(proxy)

			By("waiting for a running Proxy that serves the first configuration")
			var originalTemplate corev1.PodTemplateSpec
			var originalPods map[types.UID]map[string]int32
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				originalTemplate = deployment.Spec.Template
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: key.Namespace, Name: key.Name + "-config",
				}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring("v1"))
				var err error
				originalPods, err = proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(originalPods).To(HaveLen(1))
				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("v1"))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("updating only the filter response")
			updateProxy(ctx, key, func(spec *proxyv1alpha1.ProxySpec) {
				spec.FilterChains[0].Filters[0].InlineFilter = staticResponse("v2")
			})

			// The reload chain has two halves with different owners: the
			// controller renders the updated configuration into the
			// ConfigMap, then kubelet volume projection and the Praxis
			// config watcher propagate it into the running pod. Waiting
			// on them separately makes a timeout name the half that
			// blocked (issues #115, #119): a configuration that never
			// reaches the ConfigMap fails fast at the publication
			// assertion below, and only genuine propagation waits out
			// the reload budget.
			By("waiting for the controller to publish the updated filter configuration")
			Eventually(func(gom Gomega, ctx context.Context) {
				config := &corev1.ConfigMap{}
				gom.Expect(k8sClient.Get(ctx, client.ObjectKey{
					Namespace: key.Namespace, Name: key.Name + "-config",
				}, config)).To(Succeed())
				gom.Expect(config.Data["config.yaml"]).To(ContainSubstring("v2"),
					"the controller did not publish the v2 filter configuration to the ConfigMap: "+
						"a controller-side publication failure, not a runtime reload delay")
			}).WithContext(ctx).WithTimeout(proxyPublishTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("observing the reloaded filter response on live traffic without a pod restart")
			Eventually(func(gom Gomega, ctx context.Context) {
				// Request the Service first: reading the Deployment
				// template and pod state afterwards means an unwanted
				// rollout that starts during the reload window is
				// still caught by the assertions below, rather than
				// the reads racing ahead of a rollout the response
				// has not yet reflected.
				body, err := proxyServiceBody(ctx, key, proxyInitialPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("v2"),
					"the ConfigMap holds the v2 configuration (publication confirmed above), "+
						"kubelet volume projection or the Praxis config watcher did not propagate it to the running pod")
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template).To(Equal(originalTemplate))
				pods, err := proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(Equal(originalPods), "filter changes must preserve pod UIDs and container restart counts")
			}).WithContext(ctx).WithTimeout(proxyReloadTimeout).WithPolling(proxyPollInterval).Should(Succeed())

			By("changing the listener port and waiting for replacement pods serving the new Service port")
			updateProxy(ctx, key, func(spec *proxyv1alpha1.ProxySpec) {
				spec.Listeners[0].Port = proxyUpdatedPort
			})
			Eventually(func(gom Gomega, ctx context.Context) {
				expectRuntimeReady(gom, ctx, key)
				deployment := &appsv1.Deployment{}
				gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
				gom.Expect(deployment.Spec.Template).NotTo(Equal(originalTemplate))
				pods, err := proxyPodRestarts(ctx, key.Namespace)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(pods).To(HaveLen(1))
				for uid := range originalPods {
					gom.Expect(pods).NotTo(HaveKey(uid), "listener changes must replace the original pod")
				}
				service := &corev1.Service{}
				gom.Expect(k8sClient.Get(ctx, key, service)).To(Succeed())
				gom.Expect(service.Spec.Ports).To(HaveLen(1))
				gom.Expect(service.Spec.Ports[0].Port).To(Equal(proxyUpdatedPort))
				body, err := proxyServiceBody(ctx, key, proxyUpdatedPort)
				gom.Expect(err).NotTo(HaveOccurred())
				gom.Expect(body).To(Equal("v2"))
			}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		})

	It("serves the admin interface beyond loopback when opted in", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		image := os.Getenv("PRAXIS_E2E_IMAGE")
		Expect(image).NotTo(BeEmpty(), "set PRAXIS_E2E_IMAGE to a verified Praxis runtime image available to the cluster")

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-e2e-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			if CurrentSpecReport().Failed() {
				dumpProxyDiagnostics(ctx, namespace.Name)
			}
			return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
		})

		// The runtime refuses non-loopback admin binds at startup without
		// its allow_public_admin option, so a Ready proxy proves the
		// controller rendered the opt-in. The dual-stack wildcard keeps
		// the interface reachable on both cluster families: the API
		// server's pod proxy dials the pod's primary-family IP.
		allowPublic := true
		proxy := &proxyv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Name: "admin-public", Namespace: namespace.Name},
			Spec: proxyv1alpha1.ProxySpec{
				Image: image, Replicas: new(int32(1)),
				Admin: &proxyv1alpha1.PraxisAdmin{
					Address: "[::]:" + strconv.Itoa(adminAPIPort),
				},
				InsecureOptions: &proxyv1alpha1.PraxisInsecureOptions{AllowPublicAdmin: &allowPublic},
				Listeners: []proxyv1alpha1.PraxisListener{{
					Name: "http", Port: proxyInitialPort, FilterChains: []string{"main"},
				}},
				FilterChains: []proxyv1alpha1.ProxyFilterChain{{
					Name: "main",
					Filters: []proxyv1alpha1.PraxisFilterEntry{{
						Name: "response", InlineFilter: staticResponse("v1"),
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key := client.ObjectKeyFromObject(proxy)

		By("waiting for a running Proxy with the public admin interface")
		Eventually(func(gom Gomega, ctx context.Context) {
			expectRuntimeReady(gom, ctx, key)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())

		By("reaching the admin API through the pod IP")
		Eventually(func(gom Gomega, ctx context.Context) {
			pods := &corev1.PodList{}
			gom.Expect(k8sClient.List(ctx, pods, client.InNamespace(key.Namespace))).To(Succeed())
			var adminPod *corev1.Pod
			for i := range pods.Items {
				if pods.Items[i].Status.Phase == corev1.PodRunning && pods.Items[i].Status.PodIP != "" {
					adminPod = &pods.Items[i]
				}
			}
			gom.Expect(adminPod).NotTo(BeNil(), "the proxy pod must run with a pod IP")
			_, err := coreClient.Pods(key.Namespace).
				ProxyGet("http", adminPod.Name, strconv.Itoa(adminAPIPort), "/api/stats", nil).DoRaw(ctx)
			if err != nil {
				// Any HTTP answer — including a 404 for an unmounted
				// stats registry — proves the admin listener accepts
				// connections on the pod IP; only a refused dial means
				// the public bind did not take effect.
				gom.Expect(err.Error()).NotTo(ContainSubstring("connection refused"),
					"the admin API must answer beyond loopback: %v", err)
			}
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
	})

	It("blocks publication until a referenced TLS secret resolves", SpecTimeout(5*time.Minute), func(ctx context.Context) {
		image := os.Getenv("PRAXIS_E2E_IMAGE")
		Expect(image).NotTo(BeEmpty(), "set PRAXIS_E2E_IMAGE to a verified Praxis runtime image available to the cluster")

		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "proxy-e2e-"}}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			if CurrentSpecReport().Failed() {
				dumpProxyDiagnostics(ctx, namespace.Name)
			}
			return client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))
		})

		// The certificate Secret does not exist yet. The proxy must
		// report the unresolved reference and publish nothing: the
		// Deployment would mount the missing Secret volume and never
		// start. The report saying "not found" also proves the manager
		// may read Secrets, so the RBAC for the reference check works.
		proxy := &proxyv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{Name: "tls-unresolved", Namespace: namespace.Name},
			Spec: proxyv1alpha1.ProxySpec{
				Image: image, Replicas: new(int32(1)),
				Listeners: []proxyv1alpha1.PraxisListener{{
					Name: "https", Port: proxyInitialPort, FilterChains: []string{"main"},
					TLS: &proxyv1alpha1.PraxisListenerTLS{
						CertificateRef: proxyv1alpha1.PraxisLocalReference{Name: "tls-unresolved-cert"},
					},
				}},
				FilterChains: []proxyv1alpha1.ProxyFilterChain{{
					Name: "main",
					Filters: []proxyv1alpha1.PraxisFilterEntry{{
						Name: "response", InlineFilter: staticResponse("v1"),
					}},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		key := client.ObjectKeyFromObject(proxy)

		By("reporting the unresolved reference without publishing")
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &proxyv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			resolved := meta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(resolved.Reason).To(Equal("UnresolvedRefs"))
			gom.Expect(resolved.Message).To(ContainSubstring(`secret "tls-unresolved-cert" not found`),
				"a Forbidden message would mean the manager lacks Secret read RBAC: %+v", resolved)
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		Expect(k8sClient.Get(ctx, key, &appsv1.Deployment{})).NotTo(Succeed(),
			"the Deployment must not exist while the reference is unresolved")

		By("publishing once the referenced secret appears")
		cert := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "tls-unresolved-cert", Namespace: namespace.Name},
			Data: map[string][]byte{
				"tls.crt": []byte("cert"),
				"tls.key": []byte("key"),
			},
		}
		Expect(k8sClient.Create(ctx, cert)).To(Succeed())
		// Referenced Secrets are not owned by the proxy, so the
		// controller polls for them; the bogus certificate material is
		// enough for the reference check — runtime readiness is not
		// this spec's concern.
		Eventually(func(gom Gomega, ctx context.Context) {
			got := &proxyv1alpha1.Proxy{}
			gom.Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			resolved := meta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeResolvedRefs)
			gom.Expect(resolved).NotTo(BeNil())
			gom.Expect(resolved.Status).To(Equal(metav1.ConditionTrue))
			programmed := meta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
			gom.Expect(programmed).NotTo(BeNil())
			gom.Expect(programmed.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyStartupTimeout).WithPolling(proxyPollInterval).Should(Succeed())
		Expect(k8sClient.Get(ctx, key, &appsv1.Deployment{})).To(Succeed())
	})
})

func staticResponse(body string) *proxyv1alpha1.PraxisInlineFilter {
	config, err := json.Marshal(map[string]any{"status": 200, "body": body})
	Expect(err).NotTo(HaveOccurred())
	return &proxyv1alpha1.PraxisInlineFilter{Type: "static_response", Config: &runtime.RawExtension{Raw: config}}
}

func updateProxy(ctx context.Context, key client.ObjectKey, mutate func(*proxyv1alpha1.ProxySpec)) {
	GinkgoHelper()
	Eventually(func(ctx context.Context) error {
		proxy := &proxyv1alpha1.Proxy{}
		if err := k8sClient.Get(ctx, key, proxy); err != nil {
			return err
		}
		mutate(&proxy.Spec)
		return k8sClient.Update(ctx, proxy)
	}).WithContext(ctx).WithTimeout(proxyRequestTimeout).WithPolling(proxyPollInterval).Should(Succeed())
}

func expectRuntimeReady(gom Gomega, ctx context.Context, key client.ObjectKey) {
	GinkgoHelper()
	proxy := &proxyv1alpha1.Proxy{}
	gom.Expect(k8sClient.Get(ctx, key, proxy)).To(Succeed())
	ready := meta.FindStatusCondition(proxy.Status.Conditions, proxyv1alpha1.ConditionTypeReady)
	gom.Expect(ready).NotTo(BeNil())
	gom.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	gom.Expect(ready.ObservedGeneration).To(Equal(proxy.Generation))
	deployment := &appsv1.Deployment{}
	gom.Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())
	gom.Expect(deployment.Status.ObservedGeneration).To(Equal(deployment.Generation))
	gom.Expect(deployment.Status.UpdatedReplicas).To(Equal(int32(1)))
	gom.Expect(deployment.Status.ReadyReplicas).To(Equal(int32(1)))
}

// proxyServiceBody uses the API server's Service proxy to reach a selected
// backend. It tests Service routing and the runtime without another client image;
// it does not exercise kube-proxy's ClusterIP packet forwarding.
func proxyServiceBody(ctx context.Context, key client.ObjectKey, port int32) (string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()
	body, err := coreClient.Services(key.Namespace).
		ProxyGet("http", key.Name, strconv.FormatInt(int64(port), 10), "/", nil).DoRaw(requestCtx)
	if err != nil {
		return "", fmt.Errorf("request Service %s:%d: %w", key, port, err)
	}
	return string(body), nil
}

func proxyPodRestarts(ctx context.Context, namespace string) (map[types.UID]map[string]int32, error) {
	pods := &corev1.PodList{}
	if err := k8sClient.List(ctx, pods, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list Proxy pods: %w", err)
	}
	restarts := make(map[types.UID]map[string]int32)
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		containers := make(map[string]int32)
		for _, container := range pod.Status.ContainerStatuses {
			containers[container.Name] = container.RestartCount
		}
		if len(containers) == 0 {
			return nil, fmt.Errorf("pod %s has no container status", pod.Name)
		}
		restarts[pod.UID] = containers
	}
	return restarts, nil
}

// dumpProxyDiagnostics runs before namespace cleanup without adding assertions
// that could replace the original test failure. It captures the reload chain
// in order — Proxy status, published ConfigMap, then pods — because the
// namespace deletion in the same cleanup destroys the evidence: the Proxy
// status records whether the controller published and at which generation,
// and the ConfigMap content is the handoff the runtime chain consumes, so
// together they separate a controller-side publication failure from a
// kubelet-projection or config-watcher delay (issues #115, #119).
func dumpProxyDiagnostics(ctx context.Context, namespace string) {
	const (
		maxObjects     = 3
		maxStatusBytes = 4096
		maxConfigBytes = 16384
		maxLogBytes    = int64(16384)
		tailLines      = int64(50)
	)
	diagnosticCtx, cancel := context.WithTimeout(ctx, proxyRequestTimeout)
	defer cancel()

	proxies := &proxyv1alpha1.ProxyList{}
	if err := k8sClient.List(diagnosticCtx, proxies, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("Proxy diagnostics: list proxies: %v\n", err)
	} else {
		for _, proxy := range proxies.Items[:min(len(proxies.Items), maxObjects)] {
			status, err := json.Marshal(proxy.Status)
			if err != nil {
				GinkgoWriter.Printf("Proxy %s: encode status: %v\n", proxy.Name, err)
				continue
			}
			GinkgoWriter.Printf("Proxy %s status: %s\n", proxy.Name, status[:min(len(status), maxStatusBytes)])
		}
	}

	configs := &corev1.ConfigMapList{}
	if err := k8sClient.List(diagnosticCtx, configs, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("Proxy diagnostics: list configmaps: %v\n", err)
	} else {
		for _, config := range configs.Items[:min(len(configs.Items), maxObjects)] {
			// kube-root-ca.crt is injected into every namespace; it is
			// not part of the reload chain.
			if config.Name == "kube-root-ca.crt" {
				continue
			}
			for name, data := range config.Data {
				if len(data) > maxConfigBytes {
					data = data[:maxConfigBytes] + "\n... truncated"
				}
				GinkgoWriter.Printf("ConfigMap %s key %s:\n%s\n", config.Name, name, data)
			}
		}
	}

	pods := &corev1.PodList{}
	if err := k8sClient.List(diagnosticCtx, pods, client.InNamespace(namespace)); err != nil {
		GinkgoWriter.Printf("Proxy diagnostics: list pods: %v\n", err)
		return
	}
	for _, pod := range pods.Items[:min(len(pods.Items), maxObjects)] {
		status, err := json.Marshal(pod.Status)
		if err != nil {
			GinkgoWriter.Printf("Pod %s: encode status: %v\n", pod.Name, err)
		} else {
			GinkgoWriter.Printf("Pod %s status: %s\n", pod.Name, status[:min(len(status), maxStatusBytes)])
		}
		// The startup lines carry watcher and configuration errors that
		// ongoing request logging pushes out of the tail: a Praxis
		// config watcher that failed to start at boot is exactly the
		// hot-reload failure mode (issues #115, #119), so capture the
		// head of the log as well. LimitBytes truncates from the end,
		// so stream since the pod was created and read only the first
		// maxLogBytes — the discarded remainder is never transferred
		// or buffered.
		startup, err := coreClient.Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
			Container: "praxis", SinceTime: &pod.CreationTimestamp,
		}).Stream(diagnosticCtx)
		if err != nil {
			GinkgoWriter.Printf("Pod %s: stream Praxis startup logs: %v\n", pod.Name, err)
		} else {
			head, readErr := io.ReadAll(io.LimitReader(startup, maxLogBytes))
			if closeErr := startup.Close(); closeErr != nil {
				GinkgoWriter.Printf("Pod %s: close Praxis startup log stream: %v\n", pod.Name, closeErr)
			}
			if readErr != nil {
				GinkgoWriter.Printf("Pod %s: read Praxis startup logs: %v\n", pod.Name, readErr)
			} else {
				GinkgoWriter.Printf("Pod %s Praxis startup logs (first %d bytes since creation):\n%s\n",
					pod.Name, maxLogBytes, head)
			}
		}
		logs, err := coreClient.Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
			Container: "praxis", TailLines: new(tailLines), LimitBytes: new(maxLogBytes),
		}).DoRaw(diagnosticCtx)
		if err != nil {
			GinkgoWriter.Printf("Pod %s: read Praxis logs: %v\n", pod.Name, err)
			continue
		}
		GinkgoWriter.Printf("Pod %s Praxis logs (last %d lines):\n%s\n", pod.Name, tailLines, logs)
	}
}
