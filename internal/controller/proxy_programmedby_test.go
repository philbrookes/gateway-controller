package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

// programmedByTestPolicy returns a policy fixture named policy-a.
// generation lets tests simulate a policy whose spec advanced after
// the proxy last rendered it.
func programmedByTestPolicy(namespace string, generation int64, programmedBy ...string) *proxyv1alpha1.Policy {
	return &proxyv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "policy-a",
			Namespace:  namespace,
			Generation: generation,
			UID:        "policy-a-uid",
		},
		Status: proxyv1alpha1.PraxisDefinitionStatus{
			ProgrammedBy: programmedBy,
		},
	}
}

// programmedByTestProxy returns a proxy fixture named gw referencing
// the given policies by name in the proxy's own namespace.
func programmedByTestProxy(policyNames ...string) *proxyv1alpha1.Proxy {
	proxy := guardTestProxy()
	proxy.Name = "gw"
	filters := make([]proxyv1alpha1.PraxisFilterEntry, 0, len(policyNames))
	for _, policyName := range policyNames {
		filters = append(filters, proxyv1alpha1.PraxisFilterEntry{
			Name: "policy-" + policyName,
			Ref: &proxyv1alpha1.PraxisFilterReference{
				Group: proxyv1alpha1.PraxisGroup,
				Kind:  proxyv1alpha1.PolicyKind,
				Name:  policyName,
			},
		})
	}
	proxy.Spec.FilterChains[0].Filters = filters
	return proxy
}

// renderedFor builds the render-state map for the policies a test's
// render consumed, taking each policy's generation and UID.
func renderedFor(policies ...*proxyv1alpha1.Policy) map[types.NamespacedName]renderedPolicy {
	states := make(map[types.NamespacedName]renderedPolicy, len(policies))
	for _, policy := range policies {
		states[client.ObjectKeyFromObject(policy)] = renderedPolicy{
			Generation: policy.Generation,
			UID:        policy.UID,
		}
	}
	return states
}

func programmedByTestReconciler(t *testing.T, objects ...client.Object) (*ProxyReconciler, client.Client) {
	t.Helper()
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).
		WithObjects(objects...).
		Build()
	return &ProxyReconciler{Client: cl, Scheme: scheme}, cl
}

func getProgrammedByTestPolicy(t *testing.T, ctx context.Context, cl client.Client, key types.NamespacedName) *proxyv1alpha1.Policy {
	t.Helper()
	policy := &proxyv1alpha1.Policy{}
	if err := cl.Get(ctx, key, policy); err != nil {
		t.Fatalf("get policy %s: %v", key, err)
	}
	return policy
}

func TestReconcilePolicyProgrammedByAddsProxyToReferencedPolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 1)
	proxy := programmedByTestProxy("policy-a")
	r, cl := programmedByTestReconciler(t, policy)

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, renderedFor(policy)); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	if want := []string{"default/gw"}; !reflect.DeepEqual(got.Status.ProgrammedBy, want) {
		t.Errorf("programmedBy = %v, want %v", got.Status.ProgrammedBy, want)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Rendered" {
		t.Errorf("programmed condition = %+v, want True/Rendered", cond)
	}
	if cond != nil && cond.ObservedGeneration != got.Generation {
		t.Errorf("programmed condition observedGeneration = %d, want %d", cond.ObservedGeneration, got.Generation)
	}
}

func TestReconcilePolicyProgrammedByIsIdempotentWhenAlreadyTracked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 3, "default/gw")
	policy.Status.Conditions = []metav1.Condition{{
		Type:               proxyv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionTrue,
		Reason:             "Rendered",
		ObservedGeneration: 3,
	}}
	proxy := programmedByTestProxy("policy-a")
	r, cl := programmedByTestReconciler(t, policy)

	before := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, renderedFor(policy)); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	after := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	if after.ResourceVersion != before.ResourceVersion {
		t.Errorf("policy resourceVersion changed from %s to %s, want no write",
			before.ResourceVersion, after.ResourceVersion)
	}
	if want := []string{"default/gw"}; !reflect.DeepEqual(after.Status.ProgrammedBy, want) {
		t.Errorf("programmedBy = %v, want %v", after.Status.ProgrammedBy, want)
	}
}

func TestReconcilePolicyProgrammedByRefreshesConditionOnPolicyGenerationChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The proxy tracked the policy at generation 1; the policy spec
	// has since advanced to generation 2 and the proxy re-rendered.
	policy := programmedByTestPolicy("default", 2, "default/gw")
	policy.Status.Conditions = []metav1.Condition{{
		Type:               proxyv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionTrue,
		Reason:             "Rendered",
		ObservedGeneration: 1,
	}}
	proxy := programmedByTestProxy("policy-a")
	r, cl := programmedByTestReconciler(t, policy)

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, renderedFor(policy)); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	cond := apimeta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("programmed condition = %+v, want True", cond)
	}
	if cond != nil && cond.ObservedGeneration != 2 {
		t.Errorf("programmed condition observedGeneration = %d, want 2", cond.ObservedGeneration)
	}
}

func TestReconcilePolicyProgrammedByRemovesDereferencedProxy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 1, "default/gw")
	// The proxy no longer references any policy.
	proxy := programmedByTestProxy()
	r, cl := programmedByTestReconciler(t, policy)

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, nil); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	if len(got.Status.ProgrammedBy) != 0 {
		t.Errorf("programmedBy = %v, want empty", got.Status.ProgrammedBy)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "NotRendered" {
		t.Errorf("programmed condition = %+v, want False/NotRendered", cond)
	}
}

func TestReconcilePolicyProgrammedByKeepsConditionWhileAnotherProxyTracks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("default", 1, "default/gw", "default/other")
	policy.Status.Conditions = []metav1.Condition{{
		Type:               proxyv1alpha1.ConditionTypeProgrammed,
		Status:             metav1.ConditionTrue,
		Reason:             "Rendered",
		ObservedGeneration: 1,
	}}
	proxy := programmedByTestProxy()
	r, cl := programmedByTestReconciler(t, policy)

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, nil); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	if want := []string{"default/other"}; !reflect.DeepEqual(got.Status.ProgrammedBy, want) {
		t.Errorf("programmedBy = %v, want %v", got.Status.ProgrammedBy, want)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Rendered" {
		t.Errorf("programmed condition = %+v, want True/Rendered", cond)
	}
}

func TestReconcilePolicyProgrammedByIgnoresMissingPolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	proxy := programmedByTestProxy("deleted-policy")
	r, _ := programmedByTestReconciler(t)

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, map[types.NamespacedName]renderedPolicy{
		{Namespace: "default", Name: "deleted-policy"}: {Generation: 1, UID: "deleted-policy-uid"},
	}); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v, want no error for missing policy", err)
	}
}

// policyDeletedMidReconcile builds a reconciler whose status patches
// fail as if the policy were deleted after the reconcile read it: the
// tracked list and the render-resolved Get read the cache, while the
// patch writes straight to the API server.
func policyDeletedMidReconcile(t *testing.T, objects ...client.Object) *ProxyReconciler {
	t.Helper()
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).
		WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				return apierrors.NewNotFound(
					schema.GroupResource{Group: "praxis.io", Resource: "policies"}, obj.GetName())
			},
		}).
		Build()
	return &ProxyReconciler{Client: cl, Scheme: scheme}
}

func TestReconcilePolicyProgrammedByIgnoresPolicyDeletedAfterList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The index list finds the policy tracking the proxy, but it is
	// deleted before the removal patch reaches the API server: a
	// missing policy has nothing left to untrack, so the reconcile
	// must not error the proxy into backoff retries.
	policy := programmedByTestPolicy("default", 1, "default/gw")
	r := policyDeletedMidReconcile(t, policy)

	proxy := programmedByTestProxy()
	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, nil); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v, want no error for a policy deleted after the list", err)
	}
}

func TestReconcilePolicyProgrammedByIgnoresPolicyDeletedAfterGet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The render resolved the policy, but it is deleted before the
	// tracking patch reaches the API server: there is nothing left to
	// record on, so the reconcile must not error.
	policy := programmedByTestPolicy("default", 1)
	r := policyDeletedMidReconcile(t, policy)

	proxy := programmedByTestProxy("policy-a")
	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, renderedFor(policy)); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v, want no error for a policy deleted after the get", err)
	}
}

// TestReconcilePolicyProgrammedByReportsTheRenderedGeneration guards
// the intra-reconcile cache race: the render consumed generation N
// while the policy has since advanced to N+1 in the cache. The
// Programmed condition must report the generation the render consumed
// — the one whose document the published configuration contains — not
// the policy's current generation, so status never claims an
// unrendered generation.
func TestReconcilePolicyProgrammedByReportsTheRenderedGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The policy advanced to generation 2 after the render read
	// generation 1.
	policy := programmedByTestPolicy("default", 2)
	proxy := programmedByTestProxy("policy-a")
	r, cl := programmedByTestReconciler(t, policy)

	rendered := map[types.NamespacedName]renderedPolicy{
		{Namespace: "default", Name: "policy-a"}: {Generation: 1, UID: policy.UID},
	}
	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, rendered); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	cond := apimeta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "Rendered" {
		t.Errorf("programmed condition = %+v, want True/Rendered", cond)
	}
	if cond != nil && cond.ObservedGeneration != 1 {
		t.Errorf("programmed condition observedGeneration = %d, want 1 (the rendered generation, not the current 2)",
			cond.ObservedGeneration)
	}
}

// TestReconcilePolicyProgrammedByRequeuesWhenPolicyWasReplaced covers
// the policy being deleted and recreated between the render and the
// tracking write: the rendered document belongs to the previous
// incarnation, and no generation of the current object is rendered, so
// the bookkeeping must fail and let the reconcile rerun the render.
func TestReconcilePolicyProgrammedByRequeuesWhenPolicyWasReplaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The render consumed generation 2 of the previous incarnation;
	// the current object is a fresh generation 1.
	policy := programmedByTestPolicy("default", 1)
	proxy := programmedByTestProxy("policy-a")
	r, cl := programmedByTestReconciler(t, policy)

	err := r.reconcilePolicyProgrammedBy(ctx, proxy, map[types.NamespacedName]renderedPolicy{
		{Namespace: "default", Name: "policy-a"}: {Generation: 2, UID: "previous-incarnation-uid"},
	})
	if err == nil {
		t.Fatal("reconcile policy programmedBy = nil error, want an error requeueing the replaced policy")
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	if len(got.Status.ProgrammedBy) != 0 {
		t.Errorf("programmedBy = %v, want no entry recorded for a replaced policy", got.Status.ProgrammedBy)
	}
}

// TestReconcilePolicyProgrammedByRequeuesWhenPolicyWasReplacedAtTheSameGeneration
// covers the replacement a generation comparison cannot see: the
// recreated policy restarts at the same generation number the render
// consumed, so only the UID identifies the new object.
func TestReconcilePolicyProgrammedByRequeuesWhenPolicyWasReplacedAtTheSameGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Both the rendered and the current policy are at generation 1;
	// only the UID differs.
	policy := programmedByTestPolicy("default", 1)
	proxy := programmedByTestProxy("policy-a")
	r, cl := programmedByTestReconciler(t, policy)

	err := r.reconcilePolicyProgrammedBy(ctx, proxy, map[types.NamespacedName]renderedPolicy{
		{Namespace: "default", Name: "policy-a"}: {Generation: 1, UID: "previous-incarnation-uid"},
	})
	if err == nil {
		t.Fatal("reconcile policy programmedBy = nil error, want an error requeueing the replaced policy")
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-a"})
	if len(got.Status.ProgrammedBy) != 0 {
		t.Errorf("programmedBy = %v, want no entry recorded for a replaced policy", got.Status.ProgrammedBy)
	}
}

// TestReconcilePolicyProgrammedByContinuesRemainingBookkeeping covers
// a mutation error on one policy: the remaining additions and removals
// are independent writes, so they must still be attempted and their
// results kept, with the errors combined for the retry.
func TestReconcilePolicyProgrammedByContinuesRemainingBookkeeping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// policy-a is referenced (an addition) whose patch fails; policy-b
	// tracks the proxy but is no longer referenced (a removal) whose
	// patch succeeds.
	referenced := programmedByTestPolicy("default", 1)
	dereferenced := &proxyv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "policy-b",
			Namespace:  "default",
			Generation: 1,
			UID:        "policy-b-uid",
		},
		Status: proxyv1alpha1.PraxisDefinitionStatus{
			ProgrammedBy: []string{"default/gw"},
			Conditions: []metav1.Condition{{
				Type:               proxyv1alpha1.ConditionTypeProgrammed,
				Status:             metav1.ConditionTrue,
				Reason:             "Rendered",
				ObservedGeneration: 1,
			}},
		},
	}

	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).
		WithObjects(referenced, dereferenced).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if obj.GetName() == "policy-a" {
					return errors.New("injected patch failure")
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	r := &ProxyReconciler{Client: cl, Scheme: scheme}

	proxy := programmedByTestProxy("policy-a")
	err := r.reconcilePolicyProgrammedBy(ctx, proxy, renderedFor(referenced))
	if err == nil {
		t.Fatal("reconcile policy programmedBy = nil error, want the collected mutation error")
	}
	if !strings.Contains(err.Error(), "policy-a") {
		t.Errorf("collected error = %v, want it to name the failing policy", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "default", Name: "policy-b"})
	if len(got.Status.ProgrammedBy) != 0 {
		t.Errorf("programmedBy = %v, want the independent removal to have run", got.Status.ProgrammedBy)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "NotRendered" {
		t.Errorf("programmed condition = %+v, want False/NotRendered after the removal", cond)
	}
}

// TestPolicyStatusPatchConflictsWithConcurrentProgrammedWrite guards
// the two-writer race on Policy status: the policy controller computes
// its status patch from a read, and the proxy controller's ProgrammedBy
// write can land before that patch does. A merge patch replaces the
// conditions list wholesale, so an unlocked patch computed from the
// stale read would silently erase the proxy-written Programmed
// condition. The patch must conflict instead, so the reconcile retries
// from a fresh read.
func TestPolicyStatusPatchConflictsWithConcurrentProgrammedWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Seeded as the policy controller previously left it: Accepted
	// still reflecting an invalid document, so the reconcile below
	// updates the condition and its patch carries the conditions list.
	policy := programmedByTestPolicy("default", 1)
	policy.Spec.Document = "engine_settings:\n  log_level: info\n"
	policy.Status.Conditions = []metav1.Condition{{
		Type:               proxyv1alpha1.ConditionTypeAccepted,
		Status:             metav1.ConditionFalse,
		Reason:             "InvalidDocument",
		ObservedGeneration: 1,
	}}

	scheme := proxyTestScheme(t)
	// The proxy controller's write is injected between the policy
	// controller's read and its status patch: the exact interleaving
	// of the race.
	injected := false
	cl := proxyTestClientBuilder(scheme).
		WithIndex(&proxyv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
		WithObjects(policy).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				if !injected {
					injected = true
					proxyReconciler := &ProxyReconciler{Client: c, Scheme: scheme}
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

	r := &PolicyReconciler{Client: cl, Scheme: scheme}
	_, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: policy.Name},
	})

	if !apierrors.IsConflict(err) {
		t.Fatalf("reconcile error = %v, want a conflict from the stale status patch", err)
	}

	got := &proxyv1alpha1.Policy{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "default", Name: policy.Name}, got); err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if apimeta.FindStatusCondition(got.Status.Conditions, proxyv1alpha1.ConditionTypeProgrammed) == nil {
		t.Fatal("programmed condition wiped by the policy controller's stale status patch")
	}
}

func TestReconcilePolicyProgrammedByTracksCrossNamespacePolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	policy := programmedByTestPolicy("other", 1)
	proxy := programmedByTestProxy()
	proxy.Spec.FilterChains[0].Filters = []proxyv1alpha1.PraxisFilterEntry{{
		Name: "policy",
		Ref: &proxyv1alpha1.PraxisFilterReference{
			Group:     proxyv1alpha1.PraxisGroup,
			Kind:      proxyv1alpha1.PolicyKind,
			Name:      "policy-a",
			Namespace: "other",
		},
	}}
	r, cl := programmedByTestReconciler(t, policy)

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy, renderedFor(policy)); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "other", Name: "policy-a"})
	if want := []string{"default/gw"}; !reflect.DeepEqual(got.Status.ProgrammedBy, want) {
		t.Errorf("programmedBy = %v, want %v", got.Status.ProgrammedBy, want)
	}
}

// proxyReferencingTestPolicy returns a proxy fixture with the given
// identity whose filter chain references policy-a in the proxy's own
// namespace.
func proxyReferencingTestPolicy(namespace, name string) *proxyv1alpha1.Proxy {
	proxy := guardTestProxy()
	proxy.Namespace = namespace
	proxy.Name = name
	proxy.Spec.FilterChains[0].Filters = []proxyv1alpha1.PraxisFilterEntry{{
		Name: "policy",
		Ref: &proxyv1alpha1.PraxisFilterReference{
			Group: proxyv1alpha1.PraxisGroup,
			Kind:  proxyv1alpha1.PolicyKind,
			Name:  "policy-a",
		},
	}}
	return proxy
}

func TestMapPolicyUpdateToProxies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// A proxy in another namespace referencing default/policy-a.
	crossNamespaceProxy := proxyReferencingTestPolicy("other", "cross")
	crossNamespaceProxy.Spec.FilterChains[0].Filters[0].Ref.Namespace = "default"

	// A proxy with no policy reference at all.
	bystander := guardTestProxy()
	bystander.Name = "bystander"

	tests := []struct {
		name        string
		seed        []client.Object
		oldPolicy   *proxyv1alpha1.Policy
		newPolicy   *proxyv1alpha1.Policy
		wantProxies []types.NamespacedName
	}{
		{
			name: "spec change enqueues every referencing proxy",
			seed: []client.Object{
				proxyReferencingTestPolicy("default", "gw"),
				crossNamespaceProxy,
				bystander,
			},
			oldPolicy: programmedByTestPolicy("default", 1),
			newPolicy: programmedByTestPolicy("default", 2),
			wantProxies: []types.NamespacedName{
				{Namespace: "default", Name: "gw"},
				{Namespace: "other", Name: "cross"},
			},
		},
		{
			name:        "spec change with no referencing proxies enqueues nothing",
			seed:        []client.Object{bystander},
			oldPolicy:   programmedByTestPolicy("default", 1),
			newPolicy:   programmedByTestPolicy("default", 2),
			wantProxies: nil,
		},
		{
			name:        "membership gain enqueues the added proxy",
			oldPolicy:   programmedByTestPolicy("default", 1),
			newPolicy:   programmedByTestPolicy("default", 1, "default/gw"),
			wantProxies: []types.NamespacedName{{Namespace: "default", Name: "gw"}},
		},
		{
			name:        "membership loss enqueues the removed proxy",
			oldPolicy:   programmedByTestPolicy("default", 1, "default/gw"),
			newPolicy:   programmedByTestPolicy("default", 1),
			wantProxies: []types.NamespacedName{{Namespace: "default", Name: "gw"}},
		},
		{
			name:      "membership change enqueues only the changed proxies",
			oldPolicy: programmedByTestPolicy("default", 1, "default/old", "default/shared"),
			newPolicy: programmedByTestPolicy("default", 1, "default/shared", "default/new"),
			wantProxies: []types.NamespacedName{
				{Namespace: "default", Name: "new"},
				{Namespace: "default", Name: "old"},
			},
		},
		{
			// One informer update can carry a spec change and a
			// delayed ProgrammedBy write at once: the proxy that
			// dropped the reference must still be enqueued to clean
			// up its stale entry.
			name: "spec change and membership change are handled independently",
			seed: []client.Object{
				proxyReferencingTestPolicy("default", "gw"),
			},
			oldPolicy: programmedByTestPolicy("default", 1),
			newPolicy: programmedByTestPolicy("default", 2, "default/gone"),
			wantProxies: []types.NamespacedName{
				{Namespace: "default", Name: "gone"},
				{Namespace: "default", Name: "gw"},
			},
		},
		{
			name: "unrelated status change enqueues nothing",
			oldPolicy: func() *proxyv1alpha1.Policy {
				policy := programmedByTestPolicy("default", 1, "default/gw")
				policy.Status.Conditions = []metav1.Condition{{
					Type:               proxyv1alpha1.ConditionTypeAccepted,
					Status:             metav1.ConditionFalse,
					Reason:             "InvalidDocument",
					ObservedGeneration: 1,
				}}
				return policy
			}(),
			newPolicy: func() *proxyv1alpha1.Policy {
				policy := programmedByTestPolicy("default", 1, "default/gw")
				policy.Status.Conditions = []metav1.Condition{{
					Type:               proxyv1alpha1.ConditionTypeAccepted,
					Status:             metav1.ConditionTrue,
					Reason:             "Rendered",
					ObservedGeneration: 1,
				}}
				return policy
			}(),
			wantProxies: nil,
		},
		{
			name:        "malformed membership entry is skipped",
			oldPolicy:   programmedByTestPolicy("default", 1),
			newPolicy:   programmedByTestPolicy("default", 1, "garbage", "default/gw"),
			wantProxies: []types.NamespacedName{{Namespace: "default", Name: "gw"}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			scheme := proxyTestScheme(t)
			// Building the fake client stamps a ResourceVersion on
			// every seeded object, and parallel cases can share a
			// fixture: seed copies so the writes stay off the
			// shared ones.
			seed := make([]client.Object, 0, len(test.seed))
			for _, obj := range test.seed {
				seed = append(seed, obj.DeepCopyObject().(client.Object))
			}
			cl := proxyTestClientBuilder(scheme).
				WithIndex(&proxyv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs).
				WithObjects(seed...).
				Build()
			r := &ProxyReconciler{Client: cl, Scheme: scheme}

			got := r.mapPolicyUpdateToProxies(ctx, test.oldPolicy, test.newPolicy)
			var gotProxies []types.NamespacedName
			for _, req := range got {
				gotProxies = append(gotProxies, req.NamespacedName)
			}
			slices.SortFunc(gotProxies, func(a, b types.NamespacedName) int {
				if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
					return c
				}
				return strings.Compare(a.Name, b.Name)
			})
			if !reflect.DeepEqual(gotProxies, test.wantProxies) {
				t.Errorf("proxies = %v, want %v", gotProxies, test.wantProxies)
			}
		})
	}
}

func TestProgrammedByDifference(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		oldEntries  []string
		newEntries  []string
		wantEntries []string
	}{
		{
			name:        "identical lists have no difference",
			oldEntries:  []string{"default/gw", "other/gw"},
			newEntries:  []string{"other/gw", "default/gw"},
			wantEntries: nil,
		},
		{
			name:        "added entries are reported",
			oldEntries:  nil,
			newEntries:  []string{"default/gw"},
			wantEntries: []string{"default/gw"},
		},
		{
			name:        "removed entries are reported",
			oldEntries:  []string{"default/gw"},
			newEntries:  nil,
			wantEntries: []string{"default/gw"},
		},
		{
			name:        "shared entries are excluded",
			oldEntries:  []string{"default/old", "default/shared"},
			newEntries:  []string{"default/shared", "default/new"},
			wantEntries: []string{"default/old", "default/new"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := programmedByDifference(test.oldEntries, test.newEntries)
			if !reflect.DeepEqual(got, test.wantEntries) {
				t.Errorf("entries = %v, want %v", got, test.wantEntries)
			}
		})
	}
}

func TestParseProxyKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		key     string
		wantKey types.NamespacedName
		wantOK  bool
	}{
		{
			name:    "splits namespace and name",
			key:     "default/gw",
			wantKey: types.NamespacedName{Namespace: "default", Name: "gw"},
			wantOK:  true,
		},
		{
			name:   "missing separator",
			key:    "gw",
			wantOK: false,
		},
		{
			name:   "empty namespace",
			key:    "/gw",
			wantOK: false,
		},
		{
			name:   "empty name",
			key:    "default/",
			wantOK: false,
		},
		{
			name:   "extra separators",
			key:    "default/gw/extra",
			wantOK: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			gotKey, gotOK := parseProxyKey(test.key)
			if gotOK != test.wantOK {
				t.Errorf("ok = %v, want %v", gotOK, test.wantOK)
			}
			if !reflect.DeepEqual(gotKey, test.wantKey) {
				t.Errorf("key = %v, want %v", gotKey, test.wantKey)
			}
		})
	}
}
