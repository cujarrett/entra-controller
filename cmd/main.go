package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/controller"
	"github.com/cujarrett/entra-controller/internal/graph"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(entrav1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr, probeAddr, tenantID, clientID, principalID, cluster, namespacePrefix string
	var spiffeSocket, issuer, trustDomain string
	var leaderElect bool
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0",
		"Address for HTTPS metrics, such as :8443. 0 turns them off.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address for health probes.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Make sure only one copy acts at a time.")
	flag.StringVar(&tenantID, "entra-tenant-id", "", "Entra tenant ID. Required.")
	flag.StringVar(&clientID, "entra-client-id", "", "Client ID of the controller's own Entra app. Required.")
	flag.StringVar(&principalID, "entra-principal-id", "",
		"Object ID of the controller's own service principal, which owns each app it creates. Required.")
	sharedRoles := map[string]controller.SharedRole{}
	flag.Func("shared-role", "A kind of role that every team may add to one shared app, as "+
		"<kind>=<application object ID>,<service principal object ID>,<pattern with {name}>. Can be repeated.",
		func(s string) error {
			kind, role, err := controller.ParseSharedRole(s)
			sharedRoles[kind] = role
			return err
		})
	flag.StringVar(&cluster, "cluster-name", "", "This cluster's name, recorded on each app. Required.")
	flag.StringVar(&namespacePrefix, "namespace-prefix", "",
		"Only namespaces starting with this may have Entra apps, such as guest-. Required.")
	flag.StringVar(&issuer, "oidc-issuer", "",
		"HTTPS address of SPIRE's OIDC endpoint, which Entra checks pod identities against. Required.")
	flag.StringVar(&trustDomain, "spiffe-trust-domain", "", "SPIFFE trust domain of the pods. Required.")
	flag.StringVar(&spiffeSocket, "spiffe-socket", "/var/run/secrets/spiffe.io/api.sock",
		"The SPIRE agent's Workload API socket.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// A missing limit must stop the controller, never widen what it manages.
	for _, id := range []string{tenantID, clientID, principalID} {
		if !graph.IsGUID(id) {
			setupLog.Info("The Entra tenant, client and principal IDs must each be a GUID")
			os.Exit(1)
		}
	}
	if cluster == "" || namespacePrefix == "" {
		setupLog.Info("--cluster-name and --namespace-prefix are required")
		os.Exit(1)
	}

	if !strings.HasPrefix(issuer, "https://") || trustDomain == "" {
		setupLog.Info("--oidc-issuer must start with https://, and --spiffe-trust-domain is required")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			SecureServing: true,
			// Only callers that Kubernetes authenticates and authorizes can read metrics.
			FilterProvider: filters.WithAuthenticationAndAuthorization,
			// HTTP/2 is off because of the Rapid Reset attack, GHSA-qppj-fm5r-hxr3.
			TLSOpts: []func(*tls.Config){func(c *tls.Config) { c.NextProtos = []string{"http/1.1"} }},
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "entra-controller.local.lab",
	})
	if err != nil {
		setupLog.Error(err, "Failed to create manager")
		os.Exit(1)
	}

	token := &graph.Token{TenantID: tenantID, ClientID: clientID, FetchSVID: graph.SPIRESVID(spiffeSocket)}
	// One fetch at startup proves the SVID to Entra trade works. Failure is logged, not fatal,
	// because each Graph call fetches again and the SPIRE agent can start after this pod.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if _, err := token.Get(ctx); err != nil {
		setupLog.Error(err, "Could not fetch an Entra token yet")
	}
	cancel()

	graphClient := &graph.Client{Token: token.Get, PrincipalID: principalID, ClientID: clientID}
	recorder := mgr.GetEventRecorder("entra-controller")
	if err := (&controller.EntraAppReconciler{
		Client:          mgr.GetClient(),
		Graph:           graphClient,
		Recorder:        recorder,
		Cluster:         cluster,
		TenantID:        tenantID,
		NamespacePrefix: namespacePrefix,
		Issuer:          issuer,
		TrustDomain:     trustDomain,
		SetupWait:       20 * time.Second,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "entraapp")
		os.Exit(1)
	}
	if err := (&controller.EntraGrantReconciler{
		Client:          mgr.GetClient(),
		Graph:           graphClient,
		Recorder:        recorder,
		Cluster:         cluster,
		TenantID:        tenantID,
		NamespacePrefix: namespacePrefix,
		SharedRoles:     sharedRoles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "entragrant")
		os.Exit(1)
	}
	if err := (&controller.EntraAppRoleReconciler{
		Client:          mgr.GetClient(),
		Graph:           graphClient,
		Recorder:        recorder,
		Cluster:         cluster,
		NamespacePrefix: namespacePrefix,
		SharedRoles:     sharedRoles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "entraapprole")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager", "cluster", cluster, "namespacePrefix", namespacePrefix)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}
