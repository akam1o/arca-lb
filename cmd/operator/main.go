// Package main is the entry point for the arca-lb operator (Kubernetes controller).
package main

import (
	"flag"
	"log/slog"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"

	v1alpha1 "github.com/akam1o/arca-lb/api/v1alpha1"
	"github.com/akam1o/arca-lb/internal/operator/controller"
	"github.com/akam1o/arca-lb/internal/operator/webhook"
	pb "github.com/akam1o/arca-lb/pkg/controllerapi/v1"
	"google.golang.org/grpc"
)

var scheme = runtime.NewScheme()

type operatorOptions struct {
	metricsAddr              string
	probeAddr                string
	enableWebhooks           bool
	enableLeaderElection     bool
	agentStatusTTL           time.Duration
	agentStatusPruneInterval time.Duration
	controllerEndpoint       string
	controllerCertFile       string
	controllerKeyFile        string
	controllerCAFile         string
	controllerTargetName     string
	controllerTargetType     string
	controllerTargetRegion   string
}

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
}

func main() {
	os.Exit(runOperator(flag.CommandLine, defaultOperatorRuntime()))
}

type operatorRuntime struct {
	getConfig  func() (*rest.Config, error)
	newManager func(*rest.Config, ctrl.Options) (ctrl.Manager, error)
}

func defaultOperatorRuntime() operatorRuntime {
	return operatorRuntime{
		getConfig:  ctrl.GetConfig,
		newManager: ctrl.NewManager,
	}
}

func runOperator(fs *flag.FlagSet, rt operatorRuntime) int {
	var opts operatorOptions
	var zapOpts zap.Options
	bindOperatorFlags(fs, &opts, &zapOpts)
	if err := fs.Parse(os.Args[1:]); err != nil {
		return 1
	}

	ctrllog.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	logger := slog.Default()

	cfg, err := rt.getConfig()
	if err != nil {
		logger.Error("unable to get Kubernetes config", "error", err)
		return 1
	}

	mgr, err := rt.newManager(cfg, ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: opts.metricsAddr,
		},
		WebhookServer: ctrlwebhook.NewServer(ctrlwebhook.Options{
			Port: 9443,
		}),
		HealthProbeBindAddress: opts.probeAddr,
		LeaderElection:         opts.enableLeaderElection,
		LeaderElectionID:       "arca-lb-operator.arca.io",
	})
	if err != nil {
		logger.Error("unable to start manager", "error", err)
		return 1
	}

	eventClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		logger.Error("unable to create event client", "error", err)
		return 1
	}
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: eventClient.CoreV1().Events("")})
	eventRecorder := eventBroadcaster.NewRecorder(scheme, corev1.EventSource{Component: "arca-lb-operator"})

	// Register VirtualIP controller
	if err := (&controller.VirtualIPReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		Recorder:                eventRecorder,
		AgentStatusTTL:          opts.agentStatusTTL,
		AgentStatusRequeueAfter: opts.agentStatusPruneInterval,
	}).SetupWithManager(mgr); err != nil {
		logger.Error("unable to create controller", "controller", "VirtualIP", "error", err)
		return 1
	}

	// Optional Controller client for CRD import and migration capability checks.
	var mgmtClient pb.ManagementServiceClient
	var controllerConn *grpc.ClientConn
	if opts.controllerEndpoint != "" {
		if _, err := parseTargetType(opts.controllerTargetType); err != nil {
			logger.Error("invalid controller target type", "error", err)
			return 1
		}
		client, conn, err := newControllerManagementClient(opts.controllerEndpoint, opts.controllerCertFile, opts.controllerKeyFile, opts.controllerCAFile)
		if err != nil {
			logger.Error("unable to create controller client", "error", err)
			return 1
		}
		mgmtClient = client
		controllerConn = conn
		defer func() {
			if err := controllerConn.Close(); err != nil {
				logger.Warn("failed to close controller client connection", "error", err)
			}
		}()
	}

	// Register LBCluster controller
	if err := (&controller.LBClusterReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		Recorder:             eventRecorder,
		Controller:           mgmtClient,
		ControllerTargetName: opts.controllerTargetName,
	}).SetupWithManager(mgr); err != nil {
		logger.Error("unable to create controller", "controller", "LBCluster", "error", err)
		return 1
	}

	// Optional import of Kubernetes CRDs into the v0.16 Controller.
	if mgmtClient != nil {
		targetType, _ := parseTargetType(opts.controllerTargetType)
		if err := (&controller.ControllerImportReconciler{
			Client:       mgr.GetClient(),
			Scheme:       mgr.GetScheme(),
			Recorder:     eventRecorder,
			Controller:   mgmtClient,
			Source:       "kubernetes",
			TargetName:   opts.controllerTargetName,
			TargetType:   targetType,
			TargetRegion: opts.controllerTargetRegion,
		}).SetupWithManager(mgr); err != nil {
			logger.Error("unable to create controller import reconciler", "error", err)
			return 1
		}
	}

	// Register webhooks
	if opts.enableWebhooks {
		if err := (&webhook.VirtualIPValidator{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
			logger.Error("unable to create webhook", "webhook", "VirtualIP", "error", err)
			return 1
		}
		if err := (&webhook.LBClusterValidator{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
			logger.Error("unable to create webhook", "webhook", "LBCluster", "error", err)
			return 1
		}
	}

	// Health checks
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error("unable to set up health check", "error", err)
		return 1
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		logger.Error("unable to set up ready check", "error", err)
		return 1
	}

	logger.Info("starting operator")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Error("unable to run manager", "error", err)
		return 1
	}
	return 0
}

func bindOperatorFlags(fs *flag.FlagSet, opts *operatorOptions, zapOpts *zap.Options) {
	fs.StringVar(&opts.metricsAddr, "metrics-bind-address", "127.0.0.1:8080", "The address the metrics endpoint binds to.")
	fs.StringVar(&opts.probeAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	fs.BoolVar(&opts.enableWebhooks, "enable-webhooks", false, "Enable admission webhooks.")
	fs.BoolVar(&opts.enableLeaderElection, "leader-elect", false, "Enable leader election.")
	fs.DurationVar(&opts.agentStatusTTL, "agent-status-ttl", 0, "Fallback maximum age for per-agent VirtualIP status observations without ttlSeconds. Zero uses the default.")
	fs.DurationVar(&opts.agentStatusPruneInterval, "agent-status-prune-interval", 0, "How often to recheck VirtualIPs with current per-agent status. Zero uses half of --agent-status-ttl.")
	fs.StringVar(&opts.controllerEndpoint, "controller-endpoint", "", "Optional v0.16 Controller gRPC endpoint for CRD import; empty disables import.")
	fs.StringVar(&opts.controllerCertFile, "controller-cert-file", "", "Client certificate for Controller management mTLS.")
	fs.StringVar(&opts.controllerKeyFile, "controller-key-file", "", "Client key for Controller management mTLS.")
	fs.StringVar(&opts.controllerCAFile, "controller-ca-file", "", "CA bundle for Controller management mTLS.")
	fs.StringVar(&opts.controllerTargetName, "controller-target-name", "kubernetes", "DeploymentTarget name mapped for LBClusters without spec.targetRef.")
	fs.StringVar(&opts.controllerTargetType, "controller-target-type", "kubernetes", "DeploymentTarget type for the imported Kubernetes target (kubernetes, baremetal, vm).")
	fs.StringVar(&opts.controllerTargetRegion, "controller-target-region", "", "Region recorded on the imported Kubernetes DeploymentTarget.")
	zapOpts.BindFlags(fs)
}
