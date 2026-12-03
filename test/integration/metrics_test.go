package integration

// The suite manager serves metrics on a real listener
// (integration_suite_test.go pre-allocates the port), so this spec
// scrapes the endpoint the way an operator's Prometheus would and
// asserts the custom series are served alongside controller-runtime's
// built-ins once reconciles have run. This is the suite that proves
// in-process endpoint serving; the Deployment's port wiring is e2e's
// to prove. Exact counter and gauge semantics are the unit suite's.

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

// scrapeMetrics fetches the suite manager's /metrics body.
func scrapeMetrics() string {
	resp, err := http.Get(metricsURL) //nolint:gosec // the URL is the suite's own pre-allocated listener
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	defer func() {
		ExpectWithOffset(1, resp.Body.Close()).To(Succeed())
	}()
	ExpectWithOffset(1, resp.StatusCode).To(Equal(http.StatusOK))
	body, err := io.ReadAll(resp.Body)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return string(body)
}

// gaugeValue reads a no-label gauge's current value from a scraped
// body.
func gaugeValue(body, name string) float64 {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + ` ([0-9.e+-]+)$`)
	match := re.FindStringSubmatch(body)
	ExpectWithOffset(1, match).NotTo(BeNil(), "gauge %s not found in scraped body", name)
	value, err := strconv.ParseFloat(match[1], 64)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return value
}

var _ = Describe("Metrics endpoint", func() {
	ctx := context.Background()

	It("serves the custom controller metrics alongside the built-ins", func() {
		// A proxy with an unresolved reference drives the
		// unresolved-refs outcome and leaves the requeue gauge at
		// least one; the referenced secret is never created, so the
		// proxy polls until this spec's cleanup deletes it.
		pending := validProxy("metrics-unresolved")
		pending.Spec.Listeners[0].TLS = &proxyv1alpha1.PraxisListenerTLS{
			CertificateRef: proxyv1alpha1.PraxisLocalReference{Name: "metrics-missing-cert"},
		}
		createProxy(ctx, pending)

		// A fully publishable proxy drives the succeeded outcome.
		healthy := validProxy("metrics-healthy")
		createProxy(ctx, healthy)

		// A valid policy drives the policy controller's outcome.
		policy := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "metrics-policy-",
				Namespace:    "default",
			},
			Spec: proxyv1alpha1.PolicySpec{Document: "engine_settings:\n  log_level: info\n"},
		}
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, policy))
		})

		// Wait for each object's own condition before scraping: the
		// outcome series persist process-wide once any spec has driven
		// them, so the series alone cannot prove these reconciles ran.
		// The conditions are per-object, and each implies the reconcile
		// reached the point where its outcome is recorded.
		condition := func(proxy *proxyv1alpha1.Proxy, conditionType string) func() string {
			return func() string {
				got := &proxyv1alpha1.Proxy{}
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
				cond := meta.FindStatusCondition(got.Status.Conditions, conditionType)
				if cond == nil {
					return ""
				}
				return string(cond.Status) + "/" + cond.Reason
			}
		}
		Eventually(condition(pending, proxyv1alpha1.ConditionTypeResolvedRefs), proxyReconcileTimeout).
			Should(Equal("False/UnresolvedRefs"))
		Eventually(condition(healthy, proxyv1alpha1.ConditionTypeProgrammed), proxyReconcileTimeout).
			Should(Equal("True/ConfigPublished"))
		Eventually(func() string {
			got := &proxyv1alpha1.Policy{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeAccepted)
			if cond == nil {
				return ""
			}
			return string(cond.Status) + "/" + cond.Reason
		}, proxyReconcileTimeout).Should(Equal("True/Valid"))

		// The outcomes are recorded when each reconcile returns, a
		// moment after the conditions above become visible, so the
		// scrape itself is what converges.
		var body string
		Eventually(func() string {
			body = scrapeMetrics()
			return body
		}, proxyReconcileTimeout).Should(SatisfyAll(
			ContainSubstring(`gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="unresolved_refs"}`),
			ContainSubstring(`gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="succeeded"}`),
			ContainSubstring(`gateway_controller_reconcile_outcomes_total{controller="policy",outcome="succeeded"}`),
			ContainSubstring(`gateway_controller_unresolved_reference_proxies`),
			ContainSubstring(`controller_runtime_reconcile_total`),
		))

		// The pending proxy is unresolved for the life of this spec —
		// its condition was observed above and its secret is never
		// created — so the gauge must count it. The condition wait
		// proves the status patch landed, not that the recorder has
		// run: it fires when the reconcile returns, and the outcome
		// counter is incremented before the gauge is set, so the
		// gauge read itself is what converges.
		Eventually(func() float64 {
			body = scrapeMetrics()
			return gaugeValue(body, "gateway_controller_unresolved_reference_proxies")
		}, proxyReconcileTimeout).Should(BeNumerically(">=", 1))
	})
})
