package integration

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

// proxyReferencingPolicy returns a valid proxy whose only filter
// references the named policy in the proxy's own namespace.
func proxyReferencingPolicy(name, policyName string) *proxyv1alpha1.Proxy {
	proxy := validProxy(name)
	proxy.Spec.FilterChains[0].Filters = []proxyv1alpha1.PraxisFilterEntry{
		policyRefEntry(policyName),
	}
	return proxy
}

func createPolicy(ctx context.Context, policy *proxyv1alpha1.Policy) {
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	DeferCleanup(func(ctx context.Context) error {
		return client.IgnoreNotFound(k8sClient.Delete(ctx, policy))
	})
	// The proxy controller resolves policy references through the
	// manager cache; make sure the cache has observed the policy
	// before a proxy can reference it.
	waitForCache(ctx, policy)
}

// getProgrammedByPolicy reads the policy through the API client and
// returns it with its ProgrammedBy list and Programmed condition.
func getProgrammedByPolicy(ctx context.Context, policy *proxyv1alpha1.Policy) (
	*proxyv1alpha1.Policy, []string, *metav1.Condition,
) {
	got := &proxyv1alpha1.Policy{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), got)).To(Succeed())
	condition := meta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
	return got, got.Status.ProgrammedBy, condition
}

// dropPolicyReference rewrites the proxy's only filter to an inline
// filter, dropping its policy reference.
func dropPolicyReference(ctx context.Context, proxy *proxyv1alpha1.Proxy) {
	got := &proxyv1alpha1.Proxy{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), got)).To(Succeed())
	got.Spec.FilterChains[0].Filters = []proxyv1alpha1.PraxisFilterEntry{{
		Name:         "rl",
		InlineFilter: &proxyv1alpha1.PraxisInlineFilter{Type: "rate_limit"},
	}}
	Expect(k8sClient.Update(ctx, got)).To(Succeed())
}

var _ = Describe("Proxy ProgrammedBy tracking", func() {
	It("should record the proxy on referenced policies", func(ctx context.Context) {
		policy := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "tracked-policy-",
				Namespace:    "default",
			},
			Spec: proxyv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
			},
		}
		createPolicy(ctx, policy)

		proxy := proxyReferencingPolicy("tracked", policy.Name)
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			got, tracked, cond := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(ConsistOf(proxy.Namespace + "/" + proxy.Name))
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal("Rendered"))
			gom.Expect(cond.ObservedGeneration).To(Equal(got.Generation))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should remove the proxy when its reference is dropped and report NotRendered", func(ctx context.Context) {
		policy := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "dereferenced-policy-",
				Namespace:    "default",
			},
			Spec: proxyv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
			},
		}
		createPolicy(ctx, policy)

		proxy := proxyReferencingPolicy("dereferenced", policy.Name)
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			_, tracked, _ := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(ConsistOf(proxy.Namespace + "/" + proxy.Name))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// The removal reconcile lists tracked policies through the
		// manager cache; wait for the cache to observe the tracking
		// write before dropping the reference.
		fresh := &proxyv1alpha1.Policy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), fresh)).To(Succeed())
		waitForCache(ctx, fresh)

		dropPolicyReference(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			_, tracked, cond := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(BeEmpty())
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("NotRendered"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should keep Programmed true while another proxy still references the policy", func(ctx context.Context) {
		policy := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "shared-policy-",
				Namespace:    "default",
			},
			Spec: proxyv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
			},
		}
		createPolicy(ctx, policy)

		dropped := proxyReferencingPolicy("dropped", policy.Name)
		createProxy(ctx, dropped)
		retained := proxyReferencingPolicy("retained", policy.Name)
		createProxy(ctx, retained)

		Eventually(func(gom Gomega, ctx context.Context) {
			_, tracked, cond := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(ConsistOf(
				dropped.Namespace+"/"+dropped.Name,
				retained.Namespace+"/"+retained.Name,
			))
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		fresh := &proxyv1alpha1.Policy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), fresh)).To(Succeed())
		waitForCache(ctx, fresh)

		dropPolicyReference(ctx, dropped)

		Eventually(func(gom Gomega, ctx context.Context) {
			_, tracked, cond := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(ConsistOf(retained.Namespace + "/" + retained.Name))
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal("Rendered"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should clean up a tracking entry that appears after the proxy reconciled", func(ctx context.Context) {
		policy := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "delayed-policy-",
				Namespace:    "default",
			},
			Spec: proxyv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
			},
		}
		createPolicy(ctx, policy)

		// The proxy's spec never references the policy, so its own
		// reconciles have nothing to say about it. A tracking entry
		// landing after those reconciles models the delayed cache
		// observation of a previous reconcile's write: the removal
		// lookup missed it, and only the policy watch can bring the
		// proxy back to clean it up.
		proxy := validProxy("delayed")
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			cond := acceptedCondition(ctx, proxy)
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		got := &proxyv1alpha1.Policy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), got)).To(Succeed())
		patch := client.MergeFrom(got.DeepCopy())
		got.Status.ProgrammedBy = []string{proxy.Namespace + "/" + proxy.Name}
		Expect(k8sClient.Status().Patch(ctx, got, patch)).To(Succeed())

		Eventually(func(gom Gomega, ctx context.Context) {
			_, tracked, cond := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(BeEmpty())
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			gom.Expect(cond.Reason).To(Equal("NotRendered"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should re-render a policy that is deleted and recreated", func(ctx context.Context) {
		policy := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "recreated-policy-",
				Namespace:    "default",
			},
			Spec: proxyv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
			},
		}
		createPolicy(ctx, policy)

		proxy := proxyReferencingPolicy("recreated", policy.Name)
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			_, tracked, cond := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(ConsistOf(proxy.Namespace + "/" + proxy.Name))
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

		// Settle everything the tracking write set in motion: the
		// watch reacts to the write by enqueueing the proxy again,
		// and that reconcile must drain before the policy is
		// replaced, or an in-flight reconcile would mask a missing
		// create-event trigger.
		fresh := &proxyv1alpha1.Policy{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(policy), fresh)).To(Succeed())
		waitForCache(ctx, fresh)
		time.Sleep(time.Second)

		// Deleting and recreating the policy replaces its UID. The
		// replacement is announced only by a create event: without
		// mapping it, the proxy keeps the deleted incarnation rendered
		// and never records itself on the replacement.
		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
		recreated := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      policy.Name,
				Namespace: policy.Namespace,
			},
			Spec: proxyv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: debug\n",
			},
		}
		createPolicy(ctx, recreated)

		Eventually(func(gom Gomega, ctx context.Context) {
			got, tracked, cond := getProgrammedByPolicy(ctx, recreated)
			gom.Expect(tracked).To(ConsistOf(proxy.Namespace + "/" + proxy.Name))
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal("Rendered"))
			gom.Expect(cond.ObservedGeneration).To(Equal(got.Generation))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})

	It("should track policies referenced across namespaces", func(ctx context.Context) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "programmedby-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, ns))
		})

		policy := &proxyv1alpha1.Policy{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "crossns-policy-",
				Namespace:    ns.Name,
			},
			Spec: proxyv1alpha1.PolicySpec{
				Document: "engine_settings:\n  log_level: info\n",
			},
		}
		createPolicy(ctx, policy)

		proxy := validProxy("crossns")
		proxy.Spec.FilterChains[0].Filters = []proxyv1alpha1.PraxisFilterEntry{{
			Name: "policy",
			Ref: &proxyv1alpha1.PraxisFilterReference{
				Group:     proxyv1alpha1.PraxisGroup,
				Kind:      proxyv1alpha1.PolicyKind,
				Name:      policy.Name,
				Namespace: ns.Name,
			},
		}}
		createProxy(ctx, proxy)

		Eventually(func(gom Gomega, ctx context.Context) {
			_, tracked, cond := getProgrammedByPolicy(ctx, policy)
			gom.Expect(tracked).To(ConsistOf(proxy.Namespace + "/" + proxy.Name))
			gom.Expect(cond).NotTo(BeNil())
			gom.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			gom.Expect(cond.Reason).To(Equal("Rendered"))
		}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
	})
})
