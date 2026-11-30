package controller

import (
	"context"
	"reflect"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

func programmedByTestReconciler(t *testing.T, objects ...client.Object) (*ProxyReconciler, client.Client) {
	t.Helper()
	scheme := proxyTestScheme(t)
	cl := proxyTestClientBuilder(scheme).
		WithStatusSubresource(&proxyv1alpha1.Policy{}).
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

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy); err != nil {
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

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy); err != nil {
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

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy); err != nil {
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

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy); err != nil {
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

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy); err != nil {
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

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v, want no error for missing policy", err)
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

	if err := r.reconcilePolicyProgrammedBy(ctx, proxy); err != nil {
		t.Fatalf("reconcile policy programmedBy: %v", err)
	}

	got := getProgrammedByTestPolicy(t, ctx, cl, types.NamespacedName{Namespace: "other", Name: "policy-a"})
	if want := []string{"default/gw"}; !reflect.DeepEqual(got.Status.ProgrammedBy, want) {
		t.Errorf("programmedBy = %v, want %v", got.Status.ProgrammedBy, want)
	}
}
