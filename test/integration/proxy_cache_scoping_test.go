package integration

import (
	"context"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/praxis-proxy/gateway-controller/internal/controller"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

// These specs pin the resource-access wiring the manager runs with
// (controller.ManagerOptions): child informers are scoped on the
// managed-by label, and Secrets plus children are read through the
// direct path, not the scoped cache. A child read that went through
// the scoped cache would report the objects below as absent, so these
// specs fail if either property regresses.

// waitForCache blocks until the manager's cached client observes obj
// at or past the resource version it carries, so a read through
// mgrClient sees an object the direct client just created. Defined
// here because these specs are its only callers; a spec that directly
// invokes Reconcile needs it, the event-driven specs do not.
func waitForCache(ctx context.Context, obj client.Object) {
	key := client.ObjectKeyFromObject(obj)
	minRV, err := strconv.Atoi(obj.GetResourceVersion())
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() int {
		current := obj.DeepCopyObject().(client.Object)
		if getErr := mgrClient.Get(ctx, key, current); getErr != nil {
			return 0
		}
		rv, parseErr := strconv.Atoi(current.GetResourceVersion())
		if parseErr != nil {
			return 0
		}
		return rv
	}).Should(BeNumerically(">=", minRV))
}

// The managed-by pair the scoped child caches select on — pinned as
// literals so a controller-side value change fails here instead of
// silently narrowing the caches — and a label no controller code
// writes, used to prove the convergence below merges labels rather
// than replacing them.
const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "gateway-controller"
	unrelatedLabel = "team"
	unrelatedValue = "platform"
)

// childFixture describes one owned child kind for the convergence
// table below: where the child lives relative to its proxy's
// generated name, how to allocate a fresh object for a read, and
// what proves a converged child still carries its published payload.
type childFixture struct {
	suffix   string
	newChild func() client.Object
	payload  func(gom Gomega, proxy *proxyv1alpha1.Proxy, obj client.Object)
}

var _ = Describe("Cache scoping and direct child reads", func() {
	It("refuses to adopt a foreign object occupying a child name", func(ctx context.Context) {
		proxy := validProxy("cache-scope-foreign")
		proxy.GenerateName = ""
		proxy.Name = "cache-scope-foreign"

		foreign := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      proxy.Name + "-config",
				Namespace: proxy.Namespace,
			},
			Data: map[string]string{"intruder": "payload"},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		DeferCleanup(func(ctx context.Context) error {
			return client.IgnoreNotFound(k8sClient.Delete(ctx, foreign))
		})

		createProxy(ctx, proxy)
		// The direct Reconcile below reads the proxy through the
		// manager's cached client; without waiting for the informer
		// to observe the create, the read reports the proxy absent
		// and IgnoreNotFound turns that into a silent nil.
		waitForCache(ctx, proxy)

		// The reconcile that the background manager already runs
		// fails the same way; calling it directly makes the failure
		// itself assertable. The conflict — not an AlreadyExists from
		// a blind create — proves the child read saw the foreign
		// object, which only the direct path does: the scoped cache
		// reports the unlabeled ConfigMap as absent.
		reconciler := &controller.ProxyReconciler{
			Client: mgrClient,
			Scheme: mgrClient.Scheme(),
		}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: client.ObjectKeyFromObject(proxy),
		})
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsConflict(err)).To(BeTrue(),
			"child name collision must surface as a conflict, got: %v", err)
		Expect(err.Error()).To(ContainSubstring("refusing to adopt or overwrite"))

		// The foreign object is neither adopted nor overwritten, and
		// publication stops before the Deployment: status may claim
		// only completed work.
		got := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), got)).To(Succeed())
		Expect(got.Data).To(Equal(map[string]string{"intruder": "payload"}))
		Expect(got.GetOwnerReferences()).To(BeEmpty())

		deploy := &appsv1.Deployment{}
		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(proxy), deploy)
		Expect(apierrors.IsNotFound(err)).To(BeTrue(),
			"no Deployment may be published while the ConfigMap name is held, got: %v", err)
	})

	DescribeTable("converges a child whose managed-by label was stripped",
		func(ctx context.Context, fixture childFixture) {
			proxy := validProxy("cache-scope-converge")
			createProxy(ctx, proxy)
			key := client.ObjectKey{
				Namespace: proxy.Namespace,
				Name:      proxy.Name + fixture.suffix,
			}

			// Children are created labeled; wait for this one to carry
			// the label before stripping it.
			Eventually(func(gom Gomega, ctx context.Context) {
				obj := fixture.newChild()
				gom.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
				gom.Expect(obj.GetLabels()).To(HaveKeyWithValue(managedByLabel, managedByValue))
			}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			// Strip the label the caches select on and leave an
			// unrelated one behind: the convergence below must restore
			// the former without discarding the latter.
			stripped := fixture.newChild()
			Expect(k8sClient.Get(ctx, key, stripped)).To(Succeed())
			objLabels := stripped.GetLabels()
			delete(objLabels, managedByLabel)
			objLabels[unrelatedLabel] = unrelatedValue
			stripped.SetLabels(objLabels)
			Expect(k8sClient.Update(ctx, stripped)).To(Succeed())

			// The scoped informer delivers the strip as a delete of a
			// child it no longer matches, which enqueues the proxy;
			// the reconcile reads the child through the direct path —
			// the scoped cache reports it absent — restores the
			// label, and the child rejoins the informer's view. Had
			// the read gone through the scoped cache, the object
			// would read as missing and every reconcile would attempt
			// a create that the API server rejects with
			// AlreadyExists. The unrelated label surviving
			// restoration proves the reconcile merges into the stored
			// labels rather than replacing them.
			Eventually(func(gom Gomega, ctx context.Context) {
				obj := fixture.newChild()
				gom.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
				gom.Expect(obj.GetLabels()).To(SatisfyAll(
					HaveKeyWithValue(managedByLabel, managedByValue),
					HaveKeyWithValue(unrelatedLabel, unrelatedValue),
				), "convergence must restore the scoped label without discarding others")
				fixture.payload(gom, proxy, obj)
			}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())

			// The converged child is visible to the scoped informer
			// again: deleting it now triggers an Owns reconcile that
			// recreates it, proving the label put it back inside the
			// cache's selection.
			doomed := fixture.newChild()
			Expect(k8sClient.Get(ctx, key, doomed)).To(Succeed())
			Expect(k8sClient.Delete(ctx, doomed)).To(Succeed())
			Eventually(func(gom Gomega, ctx context.Context) {
				obj := fixture.newChild()
				gom.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
				fixture.payload(gom, proxy, obj)
			}).WithContext(ctx).WithTimeout(proxyReconcileTimeout).Should(Succeed())
		},
		Entry("ConfigMap", childFixture{
			suffix:   "-config",
			newChild: func() client.Object { return &corev1.ConfigMap{} },
			payload: func(gom Gomega, proxy *proxyv1alpha1.Proxy, obj client.Object) {
				gom.Expect(obj.(*corev1.ConfigMap).Data).To(HaveKey("config.yaml"),
					"the converged ConfigMap must keep the published config")
			},
		}),
		Entry("Deployment", childFixture{
			suffix:   "",
			newChild: func() client.Object { return &appsv1.Deployment{} },
			payload: func(gom Gomega, proxy *proxyv1alpha1.Proxy, obj client.Object) {
				containers := obj.(*appsv1.Deployment).Spec.Template.Spec.Containers
				gom.Expect(containers).NotTo(BeEmpty(),
					"the converged Deployment must keep its pod template")
				gom.Expect(containers[0].Image).To(Equal(proxy.Spec.Image))
			},
		}),
		Entry("Service", childFixture{
			suffix:   "",
			newChild: func() client.Object { return &corev1.Service{} },
			payload: func(gom Gomega, proxy *proxyv1alpha1.Proxy, obj client.Object) {
				ports := obj.(*corev1.Service).Spec.Ports
				gom.Expect(ports).To(HaveLen(1),
					"the converged Service must keep its listener port")
				gom.Expect(ports[0].Name).To(Equal(proxy.Spec.Listeners[0].Name))
				gom.Expect(ports[0].Port).To(Equal(proxy.Spec.Listeners[0].Port))
			},
		}),
	)
})
