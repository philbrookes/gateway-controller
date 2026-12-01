package controller

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// Manager wiring (#112): child informers are label-scoped on
// managed-by, bounding each cache to this controller's children
// (three per Proxy), and Secrets and children are read through the
// direct client. The integration suite runs these same options.
//
// The direct path is load-bearing — a scoped cache reports
// unlabeled or foreign objects as absent — so ensureControlledBy
// can still refuse a foreign object occupying a child name, and
// clusterPrimaryIPFamily can still read the unlabeled
// default/kubernetes Service. Secrets are never cached, and the
// get-only RBAC grant makes a regressed Secret informer fail its
// list/watch loudly.
//
// Direct reads are apiserver load: a few GETs per reconcile, one
// per Secret, and a 30s poll per unresolved reference. Pre-label
// children are invisible to the scoped informers until
// setManagedByLabel converges them on the startup reconcile wave.
// The label is trusted, not authenticated, but a foreign labeled
// object without a controller owner reference enqueues nothing —
// cache memory, never fan-out.

// CacheOptions scopes the manager cache to the objects this
// controller consumes: the owned child types carry the managed-by
// label and are cached only for event delivery (Owns triggers); the
// custom resources stay unscoped because their count is the
// controller's own usage.
func CacheOptions() cache.Options {
	managedBy := labels.SelectorFromSet(labels.Set{
		managedByLabel: managedByValue,
	})
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&corev1.ConfigMap{}:  {Label: managedBy},
			&appsv1.Deployment{}: {Label: managedBy},
			&corev1.Service{}:    {Label: managedBy},
		},
	}
}

// ClientOptions disables cache-backed reads for the types the
// reconcilers must see live: referenced Secrets (never cached, no
// informer exists for them) and the owned children (whose scoped
// cache hides unlabeled and foreign objects). Writes always go to the
// API server; only reads are affected.
func ClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{
			DisableFor: []client.Object{
				&corev1.Secret{},
				&corev1.ConfigMap{},
				&appsv1.Deployment{},
				&corev1.Service{},
			},
		},
	}
}

// ManagerOptions assembles the manager options the controller ships
// with: cache and client wiring from CacheOptions and ClientOptions,
// plus the operational settings main passes through.
func ManagerOptions(scheme *runtime.Scheme, metricsAddr, probeAddr string, leaderElect bool) ctrl.Options {
	return ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "gateway-controller.praxis-proxy.io",
		Cache:                  CacheOptions(),
		Client:                 ClientOptions(),
	}
}
