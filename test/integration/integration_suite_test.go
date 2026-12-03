package integration

import (
	"context"
	"net"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/praxis-proxy/gateway-controller/internal/controller"
	"github.com/praxis-proxy/gateway-controller/test/utils"
)

var (
	k8sClient client.Client
	mgrClient client.Client
	// metricsURL is the suite manager's metrics endpoint, scraped by
	// the metrics spec.
	metricsURL string
)

func TestIntegration(t *testing.T) {
	RegisterFailHandler(Fail)

	var cfg *rest.Config
	k8sClient, cfg = utils.StartEnvtest(t)

	// The suite's manager serves metrics on a real listener so the
	// metrics spec can scrape the endpoint the way an operator's
	// Prometheus would. The metricsserver API offers no way to
	// discover the bound address after the fact, so the port is
	// pre-allocated: listen on an ephemeral port, close it, and hand
	// the address to the manager. The window between close and bind
	// is a TOCTOU race, acceptable for a local test listener.
	metricsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate metrics port: %v", err)
	}
	metricsURL = "http://" + metricsLn.Addr().String() + "/metrics"
	if err := metricsLn.Close(); err != nil {
		t.Fatalf("release metrics port: %v", err)
	}

	mgr, err := ctrl.NewManager(cfg, controller.ManagerOptions(
		utils.NewScheme(t), metricsLn.Addr().String(), "", false))
	if err != nil {
		t.Fatalf("create manager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	if err := (&controller.ProxyReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		t.Fatalf("setup proxy reconciler: %v", err)
	}

	// Registers IndexPolicyRef as a side effect, so the index is not set
	// up separately here: installing it twice is an indexer conflict.
	if err := (&controller.PolicyReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		t.Fatalf("setup policy reconciler: %v", err)
	}

	go func() {
		if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("start manager: %v", err)
		}
	}()

	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache sync failed")
	}

	mgrClient = mgr.GetClient()

	RunSpecs(t, "Integration Suite")
}
