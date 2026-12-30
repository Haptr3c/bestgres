// operator.go

package operator

import (
	"crypto/fips140"
	"crypto/tls"
	"flag"
	"fmt"
	"net/http"
	"os"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	cache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	bestgresv1 "bestgres/api/v1"
	"bestgres/controllers"
	"bestgres/monitoring"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(bestgresv1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}


func RunOperator() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog.Info("cryptography", "fipsMode", fips140.Enabled(), "goCryptographicModule", fips140.Version())

    namespace := os.Getenv("WATCH_NAMESPACE")
    if namespace == "" {
        setupLog.Error(fmt.Errorf("WATCH_NAMESPACE environment variable is not set"), "unable to start manager")
        os.Exit(1)
    }

	credentials := &controllers.MetricsCredentials{Namespace: namespace}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:             scheme,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "b9dd1fb5.bestgres.io",
		Metrics: server.Options{
			BindAddress:   metricsAddr,
			SecureServing: true,
			TLSOpts:       []func(*tls.Config){monitoring.UseCertificate(credentials.Read)},
			FilterProvider: func(*rest.Config, *http.Client) (server.Filter, error) {
				return func(_ logr.Logger, handler http.Handler) (http.Handler, error) {
					return monitoring.Protect(credentials.Read, handler), nil
				}, nil
			},
		},
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				namespace: {},
				},
			},
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	credentials.Client, credentials.APIReader = mgr.GetClient(), mgr.GetAPIReader()
	if err := mgr.Add(credentials); err != nil {
		setupLog.Error(err, "unable to look after the credentials for the metrics")
		os.Exit(1)
	}

	if err := SetupControllers(mgr, namespace); err != nil {
		setupLog.Error(err, "unable to create controllers")
		os.Exit(1)
	}

	metrics.Registry.MustRegister(&controllers.ClusterCollector{Client: mgr.GetClient(), Namespace: namespace})

	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// SetupControllers adds all controllers of the operator to the manager. The recovery tests run the
// same set against a simulated cluster.
func SetupControllers(mgr ctrl.Manager, namespace string) error {
	recorder, vault := mgr.GetEventRecorder("bestgres-operator"), controllers.NewVault(mgr.GetClient())
	for _, controller := range []interface{ SetupWithManager(ctrl.Manager) error }{
		&controllers.BGClusterReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Namespace: namespace, APIReader: mgr.GetAPIReader(), Recorder: recorder, Vault: vault},
		&controllers.BGDbOpsReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Namespace: namespace, APIReader: mgr.GetAPIReader()},
		&controllers.BGShardedClusterReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Namespace: namespace, APIReader: mgr.GetAPIReader(), Recorder: recorder, Vault: vault},
		&controllers.BGShardedDbOpsReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Namespace: namespace},
		&controllers.BackupReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
		&controllers.SnapshotReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), APIReader: mgr.GetAPIReader()},
		&controllers.RestoreDrillReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), APIReader: mgr.GetAPIReader(), Recorder: recorder},
		&controllers.RestoreDrillScheduler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()},
		&controllers.RestoreDrillScheduler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Sharded: true},
	} {
		if err := controller.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("%T: %w", controller, err)
		}
	}
	return nil
}
