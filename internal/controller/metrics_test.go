package controller

// Operator-facing metrics (#124).
//
// The recorder is the operator's signal: reconcile outcomes (including
// the terminal-in-status failures that controller-runtime's built-ins
// count as success), the unresolved-reference poll level, publication
// failures by stage, and policy-status optimistic-lock conflicts by
// writer. These tests pin the recorder's classification semantics and
// prove each reconciler increments the metrics on the paths that claim
// them.
//
// Every test builds its recorder on a private registry: the process
// default is shared and tests in this package run in parallel, so a
// private recorder keeps the assertions exact.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

// newTestMetrics builds a recorder on a private registry.
func newTestMetrics() *metricsRecorder {
	return newMetricsRecorder(prometheus.NewRegistry())
}

func metricsOutcomeCount(t *testing.T, rec *metricsRecorder, controllerName string, outcome reconcileOutcome) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.reconcileOutcomes.WithLabelValues(controllerName, string(outcome)))
}

func metricsUnresolvedGauge(t *testing.T, rec *metricsRecorder) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.unresolvedRefs)
}

func metricsPublicationFailures(t *testing.T, rec *metricsRecorder, stage publicationStage) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.publicationFailures.WithLabelValues(string(stage)))
}

func metricsPolicyConflicts(t *testing.T, rec *metricsRecorder, writer policyStatusWriter) float64 {
	t.Helper()
	return testutil.ToFloat64(rec.policyStatusConflicts.WithLabelValues(string(writer)))
}

// conflictError builds the error the apiserver (and the fake client)
// return when an optimistic-lock patch races a concurrent write.
func conflictError() error {
	return apierrors.NewConflict(
		schema.GroupResource{Group: "praxis.io", Resource: "policies"}, "policy-a",
		errors.New("the object has been modified; please apply your changes to the latest version"))
}

// TestMetricsRecorderClassifiesReconcileOutcomes pins the outcome
// classification: a returned error outranks the stated outcome, and
// each controller's outcomes are counted separately.
func TestMetricsRecorderClassifiesReconcileOutcomes(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()
	key := types.NamespacedName{Namespace: "default", Name: "gw"}

	rec.recordProxyReconcile(key, outcomeValidationError, nil)
	rec.recordProxyReconcile(key, outcomeSucceeded, errors.New("apiserver unreachable"))
	rec.recordPolicyReconcile(outcomeInvalidDocument, nil)
	rec.recordPolicyReconcile(outcomeSucceeded, nil)

	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeValidationError); got != 1 {
		t.Errorf("proxy %s outcomes = %v, want 1", outcomeValidationError, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeError); got != 1 {
		t.Errorf("proxy %s outcomes = %v, want 1: an error return must not count as the stated outcome", outcomeError, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 0 {
		t.Errorf("proxy %s outcomes = %v, want 0: the errored reconcile must not count as succeeded", outcomeSucceeded, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeInvalidDocument); got != 1 {
		t.Errorf("policy %s outcomes = %v, want 1", outcomeInvalidDocument, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeSucceeded); got != 1 {
		t.Errorf("policy %s outcomes = %v, want 1", outcomeSucceeded, got)
	}
}

// TestMetricsRecorderUnresolvedGaugeTracksPollingProxies pins the
// gauge's level semantics: it counts proxies whose last reconcile
// ended in the unresolved-reference requeue, re-adding is idempotent,
// and any other outcome — resolution, deletion, error — removes the
// proxy. A gauge that misses a removal leaks upward forever, which is
// worse than no gauge at all.
func TestMetricsRecorderUnresolvedGaugeTracksPollingProxies(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()
	first := types.NamespacedName{Namespace: "default", Name: "first"}
	second := types.NamespacedName{Namespace: "default", Name: "second"}

	rec.recordProxyReconcile(first, outcomeUnresolvedRefs, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Fatalf("gauge = %v, want 1 after one unresolved proxy", got)
	}
	// The 30s poll re-reconciles the same proxy: still one.
	rec.recordProxyReconcile(first, outcomeUnresolvedRefs, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Fatalf("gauge = %v, want 1: re-reconciling an unresolved proxy must not double-count", got)
	}
	rec.recordProxyReconcile(second, outcomeUnresolvedRefs, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 2 {
		t.Fatalf("gauge = %v, want 2 after a second unresolved proxy", got)
	}
	// References resolved: the proxy leaves the poll.
	rec.recordProxyReconcile(first, outcomeSucceeded, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Fatalf("gauge = %v, want 1 after one proxy resolved", got)
	}
	// Deleted while unresolved: the NotFound reconcile removes it.
	rec.recordProxyReconcile(second, outcomeNotFound, nil)
	if got := metricsUnresolvedGauge(t, rec); got != 0 {
		t.Fatalf("gauge = %v, want 0 after the unresolved proxy was deleted", got)
	}
	// An error return also leaves the poll: error backoff replaces the
	// 30s requeue until a later reconcile reclassifies the proxy.
	rec.recordProxyReconcile(second, outcomeUnresolvedRefs, nil)
	rec.recordProxyReconcile(second, outcomeUnresolvedRefs, errors.New("transient apiserver error"))
	if got := metricsUnresolvedGauge(t, rec); got != 0 {
		t.Fatalf("gauge = %v, want 0: an errored reconcile is not in the requeue poll", got)
	}
}

// TestMetricsRecorderCountsPublicationFailuresByStage pins the stage
// decomposition: a publish failure is counted once for the child
// resource it failed on, from a fixed stage vocabulary.
func TestMetricsRecorderCountsPublicationFailuresByStage(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()

	rec.recordPublicationFailure(stageConfigMap)
	rec.recordPublicationFailure(stageConfigMap)
	rec.recordPublicationFailure(stageService)

	if got := metricsPublicationFailures(t, rec, stageConfigMap); got != 2 {
		t.Errorf("%s publication failures = %v, want 2", stageConfigMap, got)
	}
	if got := metricsPublicationFailures(t, rec, stageDeployment); got != 0 {
		t.Errorf("%s publication failures = %v, want 0", stageDeployment, got)
	}
	if got := metricsPublicationFailures(t, rec, stageService); got != 1 {
		t.Errorf("%s publication failures = %v, want 1", stageService, got)
	}
}

// TestMetricsRecorderCountsPolicyStatusConflictsByWriter pins the
// conflict classification: only optimistic-lock conflicts are counted,
// attributed to the writer whose patch lost the race.
func TestMetricsRecorderCountsPolicyStatusConflictsByWriter(t *testing.T) {
	t.Parallel()
	rec := newTestMetrics()

	rec.recordPolicyStatusConflict(writerProxy, conflictError())
	rec.recordPolicyStatusConflict(writerPolicy, conflictError())
	rec.recordPolicyStatusConflict(writerPolicy, apierrors.NewBadRequest("not a conflict"))
	rec.recordPolicyStatusConflict(writerPolicy, nil)

	if got := metricsPolicyConflicts(t, rec, writerProxy); got != 1 {
		t.Errorf("proxy conflicts = %v, want 1", got)
	}
	if got := metricsPolicyConflicts(t, rec, writerPolicy); got != 1 {
		t.Errorf("policy conflicts = %v, want 1: only optimistic-lock conflicts are counted", got)
	}
}

// TestReconcileProxyRecordsOutcomeMetrics drives the proxy reconciler
// through every outcome class and asserts the outcome counter and the
// unresolved-reference gauge follow: terminal-in-status failures that
// return nil (validation, render), the unresolved requeue, full
// success, and the NotFound no-op after deletion.
func TestReconcileProxyRecordsOutcomeMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()

	invalid := guardTestProxy()
	invalid.Name, invalid.UID = "invalid", "invalid-uid"
	invalid.Spec.Listeners[0].FilterChains = nil // listener with no filter chains

	renderErr := guardTestProxy()
	renderErr.Name, renderErr.UID = "render-err", "render-err-uid"
	renderErr.Spec.FilterChains[0].Filters[0].Name = "a" + strings.Repeat("€", maxConditionMessageLen)
	renderErr.Spec.FilterChains[0].Filters[0].InlineFilter.Config = &runtime.RawExtension{
		Raw: []byte(`{"filter":"evil"}`),
	}

	pending := guardTestProxy()
	pending.Name, pending.UID = "pending", "pending-uid"
	pending.Spec.Listeners[0].TLS = &proxyv1alpha1.PraxisListenerTLS{
		CertificateRef: proxyv1alpha1.PraxisLocalReference{Name: "gw-cert"},
	}

	gone := guardTestProxy()
	gone.Name, gone.UID = "gone", "gone-uid"
	gone.Spec.Listeners[0].TLS = &proxyv1alpha1.PraxisListenerTLS{
		CertificateRef: proxyv1alpha1.PraxisLocalReference{Name: "gw-cert"},
	}

	healthy := guardTestProxy()
	healthy.Name, healthy.UID = "healthy", "healthy-uid"

	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&proxyv1alpha1.Proxy{}).
		WithObjects(invalid, renderErr, pending, gone, healthy).
		Build()
	r := &ProxyReconciler{Client: cl, Scheme: scheme, metrics: rec}

	key := func(name string) ctrl.Request {
		return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: name}}
	}
	mustReconcile := func(name string) {
		t.Helper()
		if _, err := r.Reconcile(ctx, key(name)); err != nil {
			t.Fatalf("reconcile proxy %s: %v", name, err)
		}
	}

	mustReconcile("invalid")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeValidationError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeValidationError, got)
	}

	mustReconcile("render-err")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeRenderError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeRenderError, got)
	}

	mustReconcile("pending")
	mustReconcile("gone")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeUnresolvedRefs); got != 2 {
		t.Errorf("%s outcomes = %v, want 2", outcomeUnresolvedRefs, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 2 {
		t.Errorf("unresolved gauge = %v, want 2 while both proxies poll", got)
	}

	mustReconcile("healthy")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeSucceeded, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 2 {
		t.Errorf("unresolved gauge = %v, want 2: a healthy reconcile must not disturb it", got)
	}

	// Creating the referenced secret lets the next reconcile publish.
	cert := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "gw-cert", Namespace: "default"},
		Data:       map[string][]byte{tlsCertificateKey: []byte("cert"), tlsPrivateKeyKey: []byte("key")},
	}
	if err := cl.Create(ctx, cert); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	mustReconcile("pending")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 2 {
		t.Errorf("%s outcomes = %v, want 2 after the references resolved", outcomeSucceeded, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 1 {
		t.Errorf("unresolved gauge = %v, want 1 after one proxy resolved", got)
	}

	// Deleting the still-unresolved proxy: its final NotFound
	// reconcile must remove it from the gauge, not leak it.
	if err := cl.Delete(ctx, gone); err != nil {
		t.Fatalf("delete proxy: %v", err)
	}
	mustReconcile("gone")
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeNotFound); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeNotFound, got)
	}
	if got := metricsUnresolvedGauge(t, rec); got != 0 {
		t.Errorf("unresolved gauge = %v, want 0 after the unresolved proxy was deleted", got)
	}
}

// TestReconcileProxyRecordsPublicationFailures proves a refused
// publication — here a foreign object occupying the ConfigMap name —
// counts the stage it failed on and classifies the reconcile as an
// error, where the built-in reconcile counter also would.
func TestReconcileProxyRecordsPublicationFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()

	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&proxyv1alpha1.Proxy{}).
		WithObjects(guardTestProxy(), unownedConfigMap()).
		Build()
	r := &ProxyReconciler{Client: cl, Scheme: scheme, metrics: rec}

	if _, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "gw"},
	}); err == nil {
		t.Fatal("reconcile against a foreign ConfigMap must fail")
	}

	if got := metricsPublicationFailures(t, rec, stageConfigMap); got != 1 {
		t.Errorf("%s publication failures = %v, want 1", stageConfigMap, got)
	}
	for _, stage := range []publicationStage{stageDeployment, stageService} {
		if got := metricsPublicationFailures(t, rec, stage); got != 0 {
			t.Errorf("%s publication failures = %v, want 0: the reconcile stopped at the ConfigMap", stage, got)
		}
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeError, got)
	}
}

// TestReconcilePolicyRecordsOutcomeMetrics drives the policy
// reconciler through its outcome classes: an unparseable document is
// a terminal-in-status failure that returns nil, invisible to the
// built-in reconcile counter.
func TestReconcilePolicyRecordsOutcomeMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()

	invalidDoc := programmedByTestPolicy("default", 1)
	invalidDoc.Spec.Document = "engine_settings: [unclosed"

	validDoc := programmedByTestPolicy("default", 1)
	validDoc.Name, validDoc.UID = "policy-b", "policy-b-uid"
	validDoc.Spec.Document = "engine_settings:\n  log_level: info\n"

	cl := proxyTestClientBuilder(scheme).
		WithIndex(&proxyv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		WithStatusSubresource(&proxyv1alpha1.Policy{}).
		WithObjects(invalidDoc, validDoc).
		Build()
	r := &PolicyReconciler{Client: cl, Scheme: scheme, metrics: rec}

	reconcilePolicy := func(name string) {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{
			NamespacedName: types.NamespacedName{Namespace: "default", Name: name},
		}); err != nil {
			t.Fatalf("reconcile policy %s: %v", name, err)
		}
	}

	reconcilePolicy("policy-a")
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeInvalidDocument); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeInvalidDocument, got)
	}

	reconcilePolicy("policy-b")
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeSucceeded); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeSucceeded, got)
	}
}

// TestReconcilePolicyCountsConflictOnStaleStatusPatch reproduces the
// two-writer race from the policy controller's side — the proxy
// controller's ProgrammedBy write lands between the policy
// controller's read and its status patch — and asserts the conflict
// is counted for the policy writer, with the reconcile classified as
// an error the workqueue retries.
func TestReconcilePolicyCountsConflictOnStaleStatusPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 1)
	policy.Spec.Document = "engine_settings:\n  log_level: info\n"
	policy.Status.Conditions = []metav1.Condition{{
		Type:               proxyv1alpha1.ConditionTypeAccepted,
		Status:             metav1.ConditionFalse,
		Reason:             "InvalidDocument",
		ObservedGeneration: 1,
	}}

	scheme := proxyTestScheme(t)
	rec := newTestMetrics()
	injected := false
	cl := proxyTestClientBuilder(scheme).
		WithIndex(&proxyv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		WithStatusSubresource(&proxyv1alpha1.Policy{}).
		WithObjects(policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if !injected {
					injected = true
					proxyReconciler := &ProxyReconciler{Client: c, Scheme: scheme, metrics: rec}
					if err := proxyReconciler.recordProxyOnPolicy(ctx,
						types.NamespacedName{Namespace: "default", Name: policy.Name}, "default/gw",
						renderedPolicy{Generation: policy.Generation, UID: policy.UID}); err != nil {
						return err
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &PolicyReconciler{Client: cl, Scheme: scheme, metrics: rec}
	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: policy.Name},
	})

	if !apierrors.IsConflict(err) {
		t.Fatalf("reconcile error = %v, want a conflict from the stale status patch", err)
	}
	if got := metricsPolicyConflicts(t, rec, writerPolicy); got != 1 {
		t.Errorf("policy conflicts = %v, want 1", got)
	}
	if got := metricsOutcomeCount(t, rec, controllerPolicy, outcomeError); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeError, got)
	}
}

// TestRecordProxyOnPolicyCountsConflictOnStaleStatusPatch reproduces
// the same race from the proxy controller's side: the policy
// controller's status write lands between recordProxyOnPolicy's read
// and its patch, and the lost optimistic lock is counted for the
// proxy writer.
func TestRecordProxyOnPolicyCountsConflictOnStaleStatusPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 1)
	policy.Spec.Document = "engine_settings:\n  log_level: info\n"

	scheme := proxyTestScheme(t)
	rec := newTestMetrics()
	injected := false
	cl := proxyTestClientBuilder(scheme).
		WithIndex(&proxyv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		WithStatusSubresource(&proxyv1alpha1.Policy{}).
		WithObjects(policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if p, ok := obj.(*proxyv1alpha1.Policy); ok && !injected {
					injected = true
					policyReconciler := &PolicyReconciler{Client: c, Scheme: scheme, metrics: rec}
					if _, err := policyReconciler.Reconcile(ctx, ctrl.Request{
						NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: p.Name},
					}); err != nil {
						return err
					}
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &ProxyReconciler{Client: cl, Scheme: scheme, metrics: rec}
	err := r.recordProxyOnPolicy(ctx,
		types.NamespacedName{Namespace: "default", Name: policy.Name}, "default/gw",
		renderedPolicy{Generation: policy.Generation, UID: policy.UID})

	if !apierrors.IsConflict(err) {
		t.Fatalf("recordProxyOnPolicy error = %v, want a conflict from the stale status patch", err)
	}
	if got := metricsPolicyConflicts(t, rec, writerProxy); got != 1 {
		t.Errorf("proxy conflicts = %v, want 1", got)
	}
}

// TestReconcileProxyRecordsServiceFamilyConflict drives the retained-
// family rejection — a terminal-in-status failure that returns nil —
// and asserts the outcome is counted where the built-in counter would
// record a success.
func TestReconcileProxyRecordsServiceFamilyConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := proxyTestScheme(t)
	rec := newTestMetrics()

	// A Service the cluster already allocated with IPv6 as its
	// primary family (the fake client stores it where a single-family
	// API server would refuse); the default bind cannot serve the
	// retained family.
	proxy := guardTestProxy()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "gw",
			Namespace:       "default",
			OwnerReferences: []metav1.OwnerReference{controllerRefFor(proxy)},
		},
		Spec: corev1.ServiceSpec{IPFamilies: []corev1.IPFamily{corev1.IPv6Protocol}},
	}
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&proxyv1alpha1.Proxy{}).
		WithObjects(proxy, svc).Build()
	r := &ProxyReconciler{Client: cl, Scheme: scheme, metrics: rec}

	if _, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "gw"},
	}); err != nil {
		t.Fatalf("reconcile proxy: %v", err)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeServiceFamilyConflict); got != 1 {
		t.Errorf("%s outcomes = %v, want 1", outcomeServiceFamilyConflict, got)
	}
	if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeSucceeded); got != 0 {
		t.Errorf("%s outcomes = %v, want 0: the conflict path returns nil but is not a success", outcomeSucceeded, got)
	}
}

// TestReconcileProxyRecordsPublicationFailureStages drives the
// deployment and service publish failures — the configmap stage is
// covered by the foreign-object test above — and asserts each counts
// only its own stage.
func TestReconcileProxyRecordsPublicationFailureStages(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		stage publicationStage
		// failing rejects writes to one child type and passes
		// everything else through.
		failing func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error
	}{
		{
			name:  "deployment",
			stage: stageDeployment,
			failing: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*appsv1.Deployment); ok {
					return errors.New("injected deployment write failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		},
		{
			name:  "service",
			stage: stageService,
			failing: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.Service); ok {
					return errors.New("injected service write failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			scheme := proxyTestScheme(t)
			rec := newTestMetrics()

			cl := proxyTestClientBuilder(scheme).
				WithStatusSubresource(&proxyv1alpha1.Proxy{}).
				WithObjects(guardTestProxy()).
				WithInterceptorFuncs(interceptor.Funcs{Create: tc.failing}).
				Build()
			r := &ProxyReconciler{Client: cl, Scheme: scheme, metrics: rec}

			if _, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: "default", Name: "gw"},
			}); err == nil {
				t.Fatal("reconcile with an injected publish failure must fail")
			}
			if got := metricsPublicationFailures(t, rec, tc.stage); got != 1 {
				t.Errorf("%s publication failures = %v, want 1", tc.stage, got)
			}
			for _, other := range []publicationStage{stageConfigMap, stageDeployment, stageService} {
				if other == tc.stage {
					continue
				}
				if got := metricsPublicationFailures(t, rec, other); got != 0 {
					t.Errorf("%s publication failures = %v, want 0: only the failing stage is counted", other, got)
				}
			}
			if got := metricsOutcomeCount(t, rec, controllerProxy, outcomeError); got != 1 {
				t.Errorf("%s outcomes = %v, want 1", outcomeError, got)
			}
		})
	}
}
