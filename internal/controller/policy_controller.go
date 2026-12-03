package controller

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	proxyv1alpha1 "github.com/praxis-proxy/gateway-controller/api/proxy/v1alpha1"
)

// IndexPolicyRef indexes Proxy objects by the "namespace/name" keys of
// the policies their specs reference. The policy controller lists
// against it to compute UsedBy.
const IndexPolicyRef = ".spec.filterChains.policyRef"

// IndexProgrammedBy indexes Policy objects by the "namespace/name"
// keys of the proxies that have rendered them into published
// configuration. The proxy controller lists against it to find
// policies it must remove itself from when a reference is dropped.
const IndexProgrammedBy = ".status.programmedBy"

type PolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// metrics records the operator-facing outcome of each reconcile.
	// Nil means the process default, whose series are registered on
	// controller-runtime's metrics Registry.
	metrics *metricsRecorder
}

// recorder returns the reconciler's metrics, falling back to the
// process default when none was injected.
func (r *PolicyReconciler) recorder() *metricsRecorder {
	if r.metrics != nil {
		return r.metrics
	}
	return defaultMetrics
}

// +kubebuilder:rbac:groups=praxis.io,resources=policies,verbs=get;list;watch
// +kubebuilder:rbac:groups=praxis.io,resources=policies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=praxis.io,resources=proxies,verbs=get;list;watch

// Reconcile records the operator-facing outcome of the
// reconciliation around the work itself, so every exit path is
// classified exactly once.
func (r *PolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	result, outcome, err := r.reconcile(ctx, req)
	r.recorder().recordPolicyReconcile(outcome, err)
	return result, err
}

//nolint:unparam // the policy controller never requeues today; the outcome-wrapping signature stays uniform with the proxy reconciler's
func (r *PolicyReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, reconcileOutcome, error) {
	log := logf.FromContext(ctx)

	var policy proxyv1alpha1.Policy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, outcomeNotFound, nil
		}
		return ctrl.Result{}, "", err
	}
	// Policy status has two writers: this controller owns Accepted,
	// EffectiveRevision and UsedBy, while the proxy controller writes
	// ProgrammedBy and the Programmed condition. A merge patch
	// replaces the conditions list wholesale, so a patch computed from
	// a read that predates the other writer's write would erase its
	// condition. The optimistic lock turns that into a conflict the
	// workqueue retries from a fresh read.
	patch := client.MergeFromWithOptions(policy.DeepCopy(), client.MergeFromWithOptimisticLock{})

	log.V(1).Info("reconciling policy")

	policy.Status.ObservedGeneration = policy.Generation

	revision, err := computeRevision(policy.Spec)
	if err != nil {
		return ctrl.Result{}, "", err
	}
	policy.Status.EffectiveRevision = revision

	invalidDocument := false
	var doc any
	if err := yaml.Unmarshal([]byte(policy.Spec.Document), &doc); err != nil {
		invalidDocument = true
		apimeta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               proxyv1alpha1.ConditionTypeAccepted,
			Status:             metav1.ConditionFalse,
			Reason:             "InvalidDocument",
			Message:            err.Error(),
			ObservedGeneration: policy.Generation,
		})
	} else {
		apimeta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               proxyv1alpha1.ConditionTypeAccepted,
			Status:             metav1.ConditionTrue,
			Reason:             "Valid",
			Message:            "Policy definition is valid",
			ObservedGeneration: policy.Generation,
		})
	}

	policyKey := fmt.Sprintf("%s/%s", policy.Namespace, policy.Name)
	var proxies proxyv1alpha1.ProxyList
	if err := r.List(ctx, &proxies, client.MatchingFields{IndexPolicyRef: policyKey}); err != nil {
		return ctrl.Result{}, "", err
	}
	var usedBy []string
	for _, proxy := range proxies.Items {
		usedBy = append(usedBy, fmt.Sprintf("%s/%s", proxy.Namespace, proxy.Name))
	}
	slices.Sort(usedBy)
	policy.Status.UsedBy = usedBy

	if err := r.Status().Patch(ctx, &policy, patch); err != nil {
		r.recorder().recordPolicyStatusConflict(writerPolicy, err)
		return ctrl.Result{}, "", err
	}

	if invalidDocument {
		return ctrl.Result{}, outcomeInvalidDocument, nil
	}
	return ctrl.Result{}, outcomeSucceeded, nil
}

func (r *PolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := SetupIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&proxyv1alpha1.Policy{}).
		Watches(&proxyv1alpha1.Proxy{}, handler.EnqueueRequestsFromMapFunc(r.mapProxyToPolicies)).
		Named("policy").
		Complete(r)
}

func SetupIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	if err := indexer.IndexField(ctx, &proxyv1alpha1.Proxy{}, IndexPolicyRef, extractPolicyRefs); err != nil {
		return fmt.Errorf("index proxy policy refs: %w", err)
	}
	if err := indexer.IndexField(ctx, &proxyv1alpha1.Policy{}, IndexProgrammedBy, extractProgrammedBy); err != nil {
		return fmt.Errorf("index policy programmedBy: %w", err)
	}
	return nil
}

func extractPolicyRefs(obj client.Object) []string {
	proxy, ok := obj.(*proxyv1alpha1.Proxy)
	if !ok {
		return nil
	}
	var refs []string
	for _, nn := range referencedPolicyKeys(proxy) {
		refs = append(refs, nn.String())
	}
	return refs
}

func extractProgrammedBy(obj client.Object) []string {
	policy, ok := obj.(*proxyv1alpha1.Policy)
	if !ok {
		return nil
	}
	return policy.Status.ProgrammedBy
}

func (r *PolicyReconciler) mapProxyToPolicies(ctx context.Context, obj client.Object) []reconcile.Request {
	proxy, ok := obj.(*proxyv1alpha1.Proxy)
	if !ok {
		return nil
	}
	var requests []reconcile.Request
	for _, nn := range referencedPolicyKeys(proxy) {
		requests = append(requests, reconcile.Request{NamespacedName: nn})
	}
	return requests
}
