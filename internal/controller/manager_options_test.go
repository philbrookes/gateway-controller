package controller

import (
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestCacheOptions scopes exactly the owned child types on the
// managed-by label. Proxy and Policy stay unscoped (their count is the
// controller's own usage), and Secret must never appear: nothing
// watches Secrets, so no entry means no informer for them.
func TestCacheOptions(t *testing.T) {
	scoped := make(map[reflect.Type]cache.ByObject, len(CacheOptions().ByObject))
	for obj, byObject := range CacheOptions().ByObject {
		scoped[reflect.TypeOf(obj)] = byObject
	}

	wantSelector := labels.SelectorFromSet(labels.Set{
		managedByLabel: managedByValue,
	}).String()
	for _, obj := range []client.Object{
		&corev1.ConfigMap{}, &appsv1.Deployment{}, &corev1.Service{},
	} {
		byObject, ok := scoped[reflect.TypeOf(obj)]
		if !ok {
			t.Errorf("child type %T missing from cache scoping", obj)
			continue
		}
		if byObject.Label == nil || byObject.Label.String() != wantSelector {
			t.Errorf("%T cached without the managed-by label selector (got %v)",
				obj, byObject.Label)
		}
	}
	if len(scoped) != 3 {
		t.Errorf("cache scoping holds %d types, want the 3 child types", len(scoped))
	}
}

// TestClientOptions disables cache-backed reads for Secrets and the
// owned children. Secrets resolve one direct Get at a time; children
// must be read live so a scoped cache cannot hide a foreign or
// unlabeled object occupying a child name from ensureControlledBy.
func TestClientOptions(t *testing.T) {
	opts := ClientOptions()
	if opts.Cache == nil {
		t.Fatal("client options carry no cache configuration")
	}

	disabled := make(map[reflect.Type]bool, len(opts.Cache.DisableFor))
	for _, obj := range opts.Cache.DisableFor {
		disabled[reflect.TypeOf(obj)] = true
	}
	for _, obj := range []client.Object{
		&corev1.Secret{}, &corev1.ConfigMap{}, &appsv1.Deployment{}, &corev1.Service{},
	} {
		if !disabled[reflect.TypeOf(obj)] {
			t.Errorf("type %T missing from DisableFor", obj)
		}
	}
	if len(disabled) != 4 {
		t.Errorf("DisableFor holds %d types, want 4", len(disabled))
	}
}

// TestManagerOptions composes the cache and client wiring with the
// operational settings, so the manager the binary ships with and the
// one the integration suite runs carry the same resource-access
// behavior.
func TestManagerOptions(t *testing.T) {
	scheme := proxyTestScheme(t)
	opts := ManagerOptions(scheme, "0", "", false)

	if opts.Scheme != scheme {
		t.Error("manager options do not carry the passed scheme")
	}
	if opts.LeaderElection {
		t.Error("manager options must not enable leader election when disabled")
	}
	if opts.Metrics.BindAddress != "0" {
		t.Errorf("metrics bind address = %q, want %q", opts.Metrics.BindAddress, "0")
	}
	if !sameCacheScoping(opts.Cache, CacheOptions()) {
		t.Error("manager options do not carry the scoped cache configuration")
	}
	if opts.Client.Cache == nil ||
		!sameDisableFor(opts.Client.Cache.DisableFor, ClientOptions().Cache.DisableFor) {
		t.Error("manager options do not carry the disabled-cache-read configuration")
	}
}

// sameDisableFor compares direct-read sets by type: DisableFor
// entries are pointer instances, so contents are compared by the type
// each carries, not by identity or length alone.
func sameDisableFor(got, want []client.Object) bool {
	types := func(objs []client.Object) map[reflect.Type]bool {
		out := make(map[reflect.Type]bool, len(objs))
		for _, obj := range objs {
			out[reflect.TypeOf(obj)] = true
		}
		return out
	}
	gotTypes, wantTypes := types(got), types(want)
	if len(gotTypes) != len(wantTypes) {
		return false
	}
	for typ := range gotTypes {
		if !wantTypes[typ] {
			return false
		}
	}
	return true
}

// sameCacheScoping compares two cache configurations by type and
// selector: ByObject maps are keyed by pointer instances, so a plain
// DeepEqual fails on key identity rather than content.
func sameCacheScoping(got, want cache.Options) bool {
	if len(got.ByObject) != len(want.ByObject) {
		return false
	}
	selectors := func(opts cache.Options) map[reflect.Type]string {
		out := make(map[reflect.Type]string, len(opts.ByObject))
		for obj, byObject := range opts.ByObject {
			if byObject.Label == nil {
				out[reflect.TypeOf(obj)] = ""
				continue
			}
			out[reflect.TypeOf(obj)] = byObject.Label.String()
		}
		return out
	}
	scoped, expected := selectors(got), selectors(want)
	if len(scoped) != len(expected) {
		return false
	}
	for typ, selector := range scoped {
		if expected[typ] != selector {
			return false
		}
	}
	return true
}
