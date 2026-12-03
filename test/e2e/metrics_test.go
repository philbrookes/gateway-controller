package e2e

// The manager Deployment is the only place the metrics port wiring
// exists — envtest runs no Deployment controller — so this spec is the
// one that proves it: the Deployment passes the metrics flag and
// exposes the named port, and the kubelet pod proxy reaches /metrics
// on it, serving the custom series alongside the built-ins.
//
// The proxy driving a reconcile has an unresolved reference: the
// outcome it produces is reported by the custom metrics alone, and
// starting the 30s poll needs no Praxis runtime image to roll out.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

var _ = Describe("Manager metrics endpoint", func() {
	It("serves the controller metrics on the named metrics port", SpecTimeout(2*time.Minute), func(ctx context.Context) {
		deployment := &appsv1.Deployment{}
		key := client.ObjectKey{
			Namespace: managerNamespace,
			Name:      "gateway-controller-controller-manager",
		}
		Expect(k8sClient.Get(ctx, key, deployment)).To(Succeed())

		// The wiring under test: the flag the process runs with, and
		// the named container port it binds.
		var manager *corev1.Container
		for i := range deployment.Spec.Template.Spec.Containers {
			if deployment.Spec.Template.Spec.Containers[i].Name == "manager" {
				manager = &deployment.Spec.Template.Spec.Containers[i]
			}
		}
		Expect(manager).NotTo(BeNil(), "manager container not found")
		Expect(manager.Args).To(ContainElement("--metrics-bind-address=:8080"),
			"the shipped manager must enable the metrics endpoint")
		var metricsPort *corev1.ContainerPort
		for i := range manager.Ports {
			if manager.Ports[i].Name == "metrics" {
				metricsPort = &manager.Ports[i]
			}
		}
		if metricsPort == nil {
			Fail("named metrics container port not found on the manager container")
		}
		Expect(metricsPort.ContainerPort).To(Equal(int32(8080)))
		Expect(metricsPort.Protocol).To(Equal(corev1.ProtocolTCP))

		// A proxy whose TLS certificate Secret does not exist starts
		// the unresolved-reference poll: a reconcile outcome only the
		// custom metrics report, with no runtime rollout to wait for.
		proxy := &proxyv1alpha1.Proxy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "metrics-unresolved-",
				Namespace:    "default",
			},
			Spec: proxyv1alpha1.ProxySpec{
				Image: "ghcr.io/praxis-proxy/praxis:latest",
				FilterChains: []proxyv1alpha1.ProxyFilterChain{{
					Name: "main",
					Filters: []proxyv1alpha1.PraxisFilterEntry{{
						Name:         "rl",
						InlineFilter: &proxyv1alpha1.PraxisInlineFilter{Type: "rate_limit"},
					}},
				}},
				Listeners: []proxyv1alpha1.PraxisListener{{
					Name:         "http",
					Port:         8080,
					FilterChains: []string{"main"},
					TLS: &proxyv1alpha1.PraxisListenerTLS{
						CertificateRef: proxyv1alpha1.PraxisLocalReference{
							Name: "metrics-e2e-missing-cert",
						},
					},
				}},
			},
		}
		Expect(k8sClient.Create(ctx, proxy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, proxy))
		})

		// Scrape through the kubelet pod proxy on the wired port. The
		// named port's presence and number are asserted on the
		// Deployment above; the proxy subresource itself resolves
		// only numeric ports.
		Eventually(func(gom Gomega) {
			pods := &corev1.PodList{}
			gom.Expect(k8sClient.List(ctx, pods,
				client.InNamespace(managerNamespace),
				client.MatchingLabels{"control-plane": "controller-manager"},
			)).To(Succeed())

			var live string
			for _, pod := range pods.Items {
				if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
					live = pod.Name
					break
				}
			}
			gom.Expect(live).NotTo(BeEmpty(), "no running manager pod")

			body, err := coreClient.Pods(managerNamespace).
				ProxyGet("http", live, "8080", "/metrics", nil).DoRaw(ctx)
			gom.Expect(err).NotTo(HaveOccurred(), "request %s/metrics", live)

			scraped := string(body)
			gom.Expect(scraped).To(ContainSubstring(
				`gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="unresolved_refs"}`),
				"the driven outcome must be served")
			gom.Expect(scraped).To(ContainSubstring("gateway_controller_unresolved_reference_proxies"),
				"the unresolved-reference gauge must be served")
			gom.Expect(scraped).To(ContainSubstring("controller_runtime_reconcile_total"),
				"the built-in controller-runtime series must be served alongside the custom ones")
		}).WithContext(ctx).WithTimeout(60 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
	})
})
