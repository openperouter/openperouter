/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/go-logr/logr"
	"github.com/openperouter/openperouter/api/static"
	periov1alpha1 "github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/internal/buildversion"
	"github.com/openperouter/openperouter/internal/cniinvoker"
	"github.com/openperouter/openperouter/internal/controller/nodeindex"
	"github.com/openperouter/openperouter/internal/controller/routerconfiguration"
	"github.com/openperouter/openperouter/internal/conversion"
	"github.com/openperouter/openperouter/internal/dhcp"
	"github.com/openperouter/openperouter/internal/filewatcher"
	"github.com/openperouter/openperouter/internal/frr"
	"github.com/openperouter/openperouter/internal/grout"
	"github.com/openperouter/openperouter/internal/hostnetwork"
	"github.com/openperouter/openperouter/internal/logging"
	"github.com/openperouter/openperouter/internal/staticconfiguration"
	"github.com/openperouter/openperouter/internal/systemdctl"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	// +kubebuilder:scaffold:imports
)

const (
	datapathKernel   = "kernel"
	datapathGrout    = "grout"
	modeK8s          = "k8s"
	modeHost         = "host"
	restartDHCPEvent = "dhcp-restart-trigger"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(periov1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

type hostModeParameters struct {
	k8sWaitInterval       time.Duration
	hostContainerPidPath  string
	configurationDir      string
	nodeConfigPath        string
	systemdSocketPath     string
	routerHealthCheckPort int
}

// stringSliceFlag is a flag.Value collecting comma-separated (or repeated)
// values into a string slice, trimming whitespace and dropping empty entries.
// Setting the flag replaces the default value, it can be passed just once
type stringSliceFlag struct {
	values []string
	set    bool
}

func (s *stringSliceFlag) String() string {
	return strings.Join(s.values, ",")
}

func (s *stringSliceFlag) Set(value string) error {
	if s.set {
		return fmt.Errorf("cannot be specified more than once")
	}
	s.set = true

	for entry := range strings.SplitSeq(value, ",") {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			s.values = append(s.values, trimmed)
		}
	}
	return nil
}

type parameters struct {
	probeAddr           string
	frrConfigPath       string
	reloaderSocket      string
	mode                string
	ovsSocketPath       string
	nodeName            string
	routerMACPrefix     string
	namespace           string
	logLevel            string
	bgpListenLimit      uint
	cniPluginDirs       stringSliceFlag
	cniCacheDir         string
	datapath            string
	groutSocketPath     string
	groutTapUnderlay    bool
	maxReconcileBackoff time.Duration
}

func (p parameters) groutUnderlayPortMode() grout.UnderlayPortMode {
	if p.groutTapUnderlay {
		return grout.PortModeTAP
	}
	return grout.PortModeAccelerated
}

func main() {
	hostModeParams := hostModeParameters{}

	args := parameters{}

	flag.StringVar(&args.probeAddr, "health-probe-bind-address", ":9081", "The address the probe endpoint binds to.")
	flag.StringVar(&args.logLevel, "loglevel", "info", "the verbosity of the process")
	flag.UintVar(&args.bgpListenLimit, "bgplistenlimit", frr.DefaultListenLimit,
		"the maximum number of dynamic BGP sessions accepted via listen ranges (1-65535)")
	flag.StringVar(&args.frrConfigPath, "frrconfig", "/etc/perouter/frr/frr.conf",
		"the location of the frr configuration file")
	flag.StringVar(&args.ovsSocketPath, "ovssocket", "unix:/var/run/openvswitch/db.sock",
		"the OVS database socket path")

	flag.StringVar(&args.mode, "mode", modeK8s, "the mode to run in (k8s or host)")

	flag.StringVar(&args.datapath, "datapath", "kernel", "The datapath to use (kernel or grout)")
	flag.StringVar(&args.groutSocketPath, "grout-socket", "/var/run/grout/grout.sock", "Path to the grout control socket")
	flag.BoolVar(&args.groutTapUnderlay, "grout-tap-underlay", false, "Use TAP ports for grout underlay interfaces")

	flag.StringVar(&args.nodeName, "nodename", "", "The name of the node the controller runs on")
	flag.StringVar(&args.routerMACPrefix, "router-mac-prefix", "",
		"MAC prefix combined with the node index for all L3VNIs")
	flag.StringVar(&args.namespace, "namespace", "", "The namespace the controller runs in")

	flag.DurationVar(&hostModeParams.k8sWaitInterval, "k8s-wait-timeout", time.Minute,
		"K8s API server waiting interval time")
	flag.StringVar(&hostModeParams.hostContainerPidPath, "pid-path", "",
		"the path of the pid file of the router container")
	flag.StringVar(&args.reloaderSocket, "reloader-socket", "",
		"the path of socket to trigger frr reload in the router container")
	flag.StringVar(&hostModeParams.configurationDir, "host-configuration-dir",
		"/etc/openperouter/configs", "the directory containing static router configuration files (openpe_*.yaml)")
	flag.StringVar(&hostModeParams.nodeConfigPath, "node-config",
		"/etc/openperouter/node-config.yaml", "the path to node configuration file")
	flag.StringVar(&hostModeParams.systemdSocketPath, "systemd-socket",
		systemdctl.HostDBusSocket, "the path of systemd control socket")
	flag.IntVar(&hostModeParams.routerHealthCheckPort, "router-health-check-port",
		9080, "the port for router health check endpoint")
	flag.StringVar(&args.cniCacheDir, "cni-cache-dir", "/var/lib/openperouter/cni/cache",
		"directory to store CNI result cache")
	args.cniPluginDirs.values = []string{"/opt/openperouter/cni/bin/"}
	flag.Var(&args.cniPluginDirs, "cni-plugin-dirs",
		fmt.Sprintf(
			"comma-separated list of directories to search for CNI plugin binaries, can be specified just once, defaults to %v",
			args.cniPluginDirs.values))

	flag.DurationVar(&args.maxReconcileBackoff, "max-reconcile-backoff",
		0, "maximum retry delay after failed API reconciliation (0 keeps the controller default)")

	flag.Parse()

	if args.maxReconcileBackoff < 0 {
		fmt.Fprintln(os.Stderr, "max-reconcile-backoff must not be negative")
		os.Exit(1)
	}

	if args.bgpListenLimit < 1 || args.bgpListenLimit > frr.DefaultListenLimit {
		fmt.Println("bgplistenlimit must be between 1 and 65535, got", args.bgpListenLimit)
		os.Exit(1)
	}
	conversion.BGPListenLimit = uint16(args.bgpListenLimit)

	// Initialize OVS socket path for the hostnetwork package
	hostnetwork.OVSSocketPath = args.ovsSocketPath

	// In case of modeHost, parse nodeConfig early so that the correct logLevel is set for the logger.
	var nodeConfig *static.NodeConfig
	var overrideLogs []pendingLog
	if args.mode == modeHost {
		var err error
		nodeConfig, err = staticconfiguration.ReadNodeConfig(hostModeParams.nodeConfigPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to load the node configuration file: %q", err)
			os.Exit(1)
		}
		overrideLogs, err = overrideHostMode(&args, *nodeConfig)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to override host mode arguments: %q", err)
			os.Exit(1)
		}
	}

	logger, err := logging.New(args.logLevel)
	if err != nil {
		fmt.Println("unable to init logger", err)
		os.Exit(1)
	}
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))
	overrideLogger := logger.With("logger", "setup")
	for _, l := range overrideLogs {
		overrideLogger.Log(context.Background(), l.level, l.msg, l.args...)
	}
	setupLog.Info("version", "version", buildversion.Version())
	setupLog.Info("arguments", "args", fmt.Sprintf("%+v", args))

	if len(args.cniPluginDirs.values) == 0 {
		setupLog.Info("cni-plugin-dirs cannot be empty")
		os.Exit(1)
	}

	if args.cniCacheDir == "" {
		setupLog.Info("cni-cache-dir cannot be empty")
		os.Exit(1)
	}

	// Setup signal handler once for the entire process
	ctx := ctrl.SetupSignalHandler()

	if err := validateParameters(args, hostModeParams); err != nil {
		fmt.Printf("validation error: %v\n", err)
		os.Exit(1)
	}

	if args.mode == modeK8s {
		runK8sMode(ctx, args, logger)
		return
	}

	runHostMode(ctx, args, hostModeParams, logger, nodeConfig)
}

func runK8sMode(
	ctx context.Context,
	args parameters,
	logger *slog.Logger,
) {
	// K8s mode: setup k8s-based reconciler and start
	k8sConfig, err := config.GetConfig()
	if err != nil {
		logger.Error("unable to get kubernetes config", "error", err)
		os.Exit(1)
	}

	dhcpSupervisor := dhcp.NewLazySupervisor(logger)
	cniinvoker.Init(args.cniPluginDirs.values, args.cniCacheDir, args.nodeName, dhcpSupervisor)
	setupLog.Info("CNI plugin invoker initialized for k8s mode",
		"pluginDirs", args.cniPluginDirs.values,
		"cacheDir", args.cniCacheDir)

	// runK8sConfigReconciler is blocking so when running in k8s mode we should stop here
	if err := runK8sConfigReconciler(ctx, args, k8sConfig, logger, args.probeAddr, dhcpSupervisor); err != nil {
		logger.Error("failed to enable k8s reconciler", "error", err)
		os.Exit(1)
	}
}

func runHostMode(
	ctx context.Context,
	args parameters,
	hostModeParams hostModeParameters,
	logger *slog.Logger,
	nodeConfig *static.NodeConfig,
) {
	// host mode: run the host reconciler and keep polling until the k8s api is available.
	dhcpSupervisor := dhcp.NewLazySupervisor(logger)
	cniinvoker.Init(args.cniPluginDirs.values, args.cniCacheDir, args.nodeName, dhcpSupervisor)
	setupLog.Info("CNI plugin invoker initialized for host mode",
		"pluginDirs", args.cniPluginDirs.values,
		"cacheDir", args.cniCacheDir)

	staticControllerCtx, stopStaticReconciler := context.WithCancel(ctx)
	defer stopStaticReconciler()

	staticDone := make(chan struct{})
	go func() {
		defer close(staticDone)
		logger.Info("creating static configuration controller for host mode")
		err := runStaticConfigReconciler(
			staticControllerCtx, args, hostModeParams, nodeConfig, logger, args.probeAddr, dhcpSupervisor,
		)
		if errors.Is(err, context.Canceled) {
			logger.Info("static config reconciler stopped (API became available)")
			return
		}
		if err != nil {
			logger.Error("failed to run static config reconciler", "error", err)
		}
	}()

	// Wait for K8s API in main thread (blocking)
	logger.Info("waiting for kubernetes API")
	k8sConfig, err := waitForKubernetes(ctx, hostModeParams.k8sWaitInterval)
	if err != nil {
		logger.Error("failed to connect to kubernetes API, will continue with static config only", "error", err)
		<-ctx.Done()
		return
	}

	logger.Info("kubernetes API is now available, stopping static reconciler and starting k8s reconciler")

	k8sClientset, err := kubernetes.NewForConfig(k8sConfig)
	if err != nil {
		logger.Error("failed to create kubernetes clientset for node annotation", "error", err)
		os.Exit(1)
	}
	if err := nodeindex.AnnotateNodeIndex(ctx, k8sClientset, args.nodeName, nodeConfig.NodeIndex.Index); err != nil {
		logger.Error("failed to annotate node with node index", "error", err)
		os.Exit(1)
	}
	logger.Info("successfully annotated node with node index",
		"node", args.nodeName, "nodeIndex", nodeConfig.NodeIndex.Index)

	stopStaticReconciler()
	// Wait for the static reconciler to fully stop and release the health probe port
	// before starting the K8s reconciler, which binds the same port.
	<-staticDone
	logger.Info("static reconciler fully stopped, starting k8s reconciler")

	// Start API reconciler in main thread (blocking) - keeps process alive
	if err := runK8sConfigReconcilerHostMode(
		ctx, args, hostModeParams, nodeConfig, k8sConfig, logger, dhcpSupervisor,
	); err != nil {
		logger.Error("failed to enable k8s reconciler", "error", err)
		os.Exit(1)
	}
}

func runK8sConfigReconcilerHostMode(ctx context.Context,
	args parameters,
	hostModeParams hostModeParameters,
	nodeConfig *static.NodeConfig,
	k8sConfig *rest.Config,
	logger *slog.Logger,
	dhcpSupervisor *dhcp.Supervisor) error {

	mgr, err := createK8sManager(k8sConfig, args.nodeName, args.namespace, func(opts *ctrl.Options) {
		opts.HealthProbeBindAddress = args.probeAddr
	})
	if err != nil {
		return fmt.Errorf("unable to start manager: %w", err)
	}

	routerProvider := &routerconfiguration.RouterHostProvider{
		FRRConfigPath:         args.frrConfigPath,
		RouterPidFilePath:     hostModeParams.hostContainerPidPath,
		CurrentNodeIndex:      nodeConfig.NodeIndex.Index,
		SystemdSocketPath:     hostModeParams.systemdSocketPath,
		RouterHealthCheckPort: hostModeParams.routerHealthCheckPort,
	}

	// Create trigger channels for both controllers
	triggerChan := make(chan event.GenericEvent, 1)
	mirrorTriggerChan := make(chan event.GenericEvent, 1)

	datapathConfigurator := newDatapathConfigurator(args)

	dhcpSupervisor.OnRestart = triggerKubernetesReconcile(triggerChan, types.NamespacedName{
		Namespace: restartDHCPEvent,
		Name:      args.namespace,
	})

	if err := mgr.Add(dhcpSupervisor); err != nil {
		return fmt.Errorf("unable to add DHCP supervisor: %w", err)
	}

	apiReconciler := &routerconfiguration.PERouterReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		LogLevel:             args.logLevel,
		Logger:               logger,
		MyNode:               args.nodeName,
		MaxReconcileBackoff:  args.maxReconcileBackoff,
		MyNamespace:          args.namespace,
		FRRReloadSocket:      args.reloaderSocket,
		FRRConfigPath:        args.frrConfigPath,
		RouterProvider:       routerProvider,
		StaticConfigDir:      hostModeParams.configurationDir,
		NodeConfigPath:       hostModeParams.nodeConfigPath,
		TriggerChan:          triggerChan,
		DatapathConfigurator: datapathConfigurator,
	}

	if err := apiReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create controller: %w", err)
	}

	if err := routerProvider.StartFRRRestartWatcher(ctx, func() {
		select {
		case triggerChan <- event.GenericEvent{
			Object: &metav1.PartialObjectMetadata{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "restart-trigger",
					Namespace: "default",
				},
			},
		}:
			slog.Info("triggered reconciliation after router restart")
		default:
			slog.Debug("reconciliation already queued, skipping restart trigger")
		}
	}); err != nil {
		return fmt.Errorf("unable to start FRR restart watcher: %w", err)
	}

	mirrorController := &routerconfiguration.MirrorController{
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		Logger:      logger,
		MyNode:      args.nodeName,
		MyNamespace: args.namespace,
		ConfigDir:   hostModeParams.configurationDir,
		TriggerChan: mirrorTriggerChan,
	}

	if err := mirrorController.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create mirror controller: %w", err)
	}

	// Setup file watcher to trigger controllers on static file changes
	filesChangedChan := make(chan event.GenericEvent, 1)
	watcher, err := filewatcher.New(hostModeParams.configurationDir, filesChangedChan, logger)
	if err != nil {
		return fmt.Errorf("unable to create file watcher: %w", err)
	}

	if err := watcher.Start(ctx); err != nil {
		return fmt.Errorf("unable to start file watcher: %w", err)
	}

	go fanOut(ctx, filesChangedChan, triggerChan, mirrorTriggerChan)

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("problem running manager: %w", err)
	}
	return nil
}

func runK8sConfigReconciler(ctx context.Context,
	args parameters,
	k8sConfig *rest.Config,
	logger *slog.Logger,
	probeAddr string,
	dhcpSupervisor *dhcp.Supervisor) error {

	mgr, err := createK8sManager(k8sConfig, args.nodeName, args.namespace, func(opts *ctrl.Options) {
		opts.HealthProbeBindAddress = probeAddr
	})
	if err != nil {
		return fmt.Errorf("unable to start manager: %w", err)
	}

	routerProvider := &routerconfiguration.RouterNamedNSProvider{
		FRRConfigPath:   args.frrConfigPath,
		FRRReloadSocket: args.reloaderSocket,
		Client:          mgr.GetClient(),
		Node:            args.nodeName,
		Namespace:       args.namespace,
	}

	datapathConfigurator := newDatapathConfigurator(args)

	triggerChan := make(chan event.GenericEvent, 1)
	dhcpSupervisor.OnRestart = triggerKubernetesReconcile(triggerChan, types.NamespacedName{
		Namespace: args.namespace,
		Name:      restartDHCPEvent,
	})

	if err := mgr.Add(dhcpSupervisor); err != nil {
		return fmt.Errorf("unable to add DHCP supervisor: %w", err)
	}

	apiReconciler := &routerconfiguration.PERouterReconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		LogLevel:             args.logLevel,
		Logger:               logger,
		MyNode:               args.nodeName,
		MaxReconcileBackoff:  args.maxReconcileBackoff,
		FRRReloadSocket:      args.reloaderSocket,
		FRRConfigPath:        args.frrConfigPath,
		RouterProvider:       routerProvider,
		MyNamespace:          args.namespace,
		DatapathConfigurator: datapathConfigurator,
		TriggerChan:          triggerChan,
	}

	if err := apiReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create controller: %w", err)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("problem running manager: %w", err)
	}
	return nil
}

func runStaticConfigReconciler(ctx context.Context,
	args parameters,
	hostModeParams hostModeParameters,
	nodeConfig *static.NodeConfig,
	logger *slog.Logger,
	probeAddr string,
	dhcpSupervisor *dhcp.Supervisor) error {
	mgr, err := ctrl.NewManager(&rest.Config{}, ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         false,
		Metrics: server.Options{
			BindAddress: "0", // disable metrics
		},
	})
	if err != nil {
		return fmt.Errorf("unable to start static manager: %w", err)
	}

	staticRouterProvider := &routerconfiguration.RouterHostProvider{
		FRRConfigPath:         args.frrConfigPath,
		RouterPidFilePath:     hostModeParams.hostContainerPidPath,
		CurrentNodeIndex:      nodeConfig.NodeIndex.Index,
		SystemdSocketPath:     hostModeParams.systemdSocketPath,
		RouterHealthCheckPort: hostModeParams.routerHealthCheckPort,
	}

	datapathConfigurator := newDatapathConfigurator(args)

	staticReconciler := &routerconfiguration.StaticConfigReconciler{
		Scheme:               mgr.GetScheme(),
		Logger:               logger,
		NodeIndex:            nodeConfig.NodeIndex.Index,
		LogLevel:             args.logLevel,
		FRRConfigPath:        args.frrConfigPath,
		FRRReloadSocket:      args.reloaderSocket,
		RouterProvider:       staticRouterProvider,
		ConfigDir:            hostModeParams.configurationDir,
		MyNode:               args.nodeName,
		MyNamespace:          args.namespace,
		DatapathConfigurator: datapathConfigurator,
	}
	if err = staticReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create controller: %w", err)
	}

	dhcpSupervisor.OnRestart = func() {
		slog.Info("triggered reconciliation after DHCP daemon restart")
		staticReconciler.TriggerReconcile()
	}

	if err := mgr.Add(dhcpSupervisor); err != nil {
		return fmt.Errorf("unable to add DHCP supervisor: %w", err)
	}

	if err := staticRouterProvider.StartFRRRestartWatcher(ctx, func() {
		staticReconciler.TriggerReconcile()
	}); err != nil {
		return fmt.Errorf("unable to start FRR restart watcher: %w", err)
	}

	// Setup file watcher for static configuration changes
	fw, err := filewatcher.New(hostModeParams.configurationDir, staticReconciler.TriggerChan, logger)
	if err != nil {
		return fmt.Errorf("unable to create file watcher: %w", err)
	}

	if err := fw.Start(ctx); err != nil {
		return fmt.Errorf("unable to start file watcher: %w", err)
	}

	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up ready check: %w", err)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("problem running manager: %w", err)
	}
	return nil
}

func createK8sManager(
	k8sConfig *rest.Config,
	nodeName string,
	namespace string,
	modifiers ...func(*ctrl.Options),
) (ctrl.Manager, error) {
	opts := ctrl.Options{
		Scheme: scheme,
		// Restrict client cache/informer to events for the node running this pod.
		// On large clusters, not doing so can overload the API server for daemonsets
		// since nodes receive frequent updates in some environments.
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Node{}: {
					Field:     fields.Set{"metadata.name": nodeName}.AsSelector(),
					Transform: cache.TransformStripManagedFields(),
				},
				&corev1.Pod{}: {
					Label: labels.SelectorFromSet(labels.Set{"app": "router"}),
					Field: fields.Set{
						"spec.nodeName":      nodeName,
						"metadata.namespace": namespace,
					}.AsSelector(),
				},
				&periov1alpha1.RouterNodeConfigurationStatus{}: {
					Field: fields.Set{
						"metadata.name":      nodeName,
						"metadata.namespace": namespace,
					}.AsSelector(),
				},
				&periov1alpha1.RawFRRConfig{}: {
					Field: fields.Set{"metadata.namespace": namespace}.AsSelector(),
				},
				&corev1.Secret{}: {
					Field: fields.Set{"metadata.namespace": namespace}.AsSelector(),
				},
			},
		},
	}

	for _, modifier := range modifiers {
		modifier(&opts)
	}

	res, err := ctrl.NewManager(k8sConfig, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create new manager: %w", err)
	}
	if err := res.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return nil, fmt.Errorf("unable to set up health check: %w", err)
	}
	if err := res.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return nil, fmt.Errorf("unable to set up ready check: %w", err)
	}
	return res, nil
}

func waitForKubernetes(ctx context.Context, waitInterval time.Duration) (*rest.Config, error) {
	var config *rest.Config
	err := wait.PollUntilContextCancel(ctx, waitInterval, true, func(ctx context.Context) (bool, error) {
		cfg, err := pingAPIServer()
		if err != nil {
			slog.Debug("ping api server failed", "error", err)
			return false, nil // Keep retrying
		}
		config = cfg
		slog.Info("successfully connected to kubernetes api server")
		return true, nil // Success
	})
	if err != nil {
		return nil, err
	}
	return config, nil
}

func pingAPIServer() (*rest.Config, error) {
	cfg, err := config.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get incluster config %w", err)
	}

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get clientset %w", err)
	}

	if _, err := clientset.Discovery().ServerVersion(); err != nil {
		return nil, fmt.Errorf("failed to get serverversion %w", err)
	}
	return cfg, nil
}

func validateParameters(args parameters, hostModeParams hostModeParameters) error {
	if _, err := hostnetwork.RouterMACForNode(args.routerMACPrefix, 0); err != nil {
		return err
	}
	if args.mode != modeK8s && args.mode != modeHost {
		return fmt.Errorf("invalid mode %q, must be '%s' or '%s'", args.mode, modeK8s, modeHost)
	}
	if args.namespace == "" {
		return fmt.Errorf("namespace is required")
	}

	if args.mode == modeK8s {
		if hostModeParams.hostContainerPidPath != "" {
			return fmt.Errorf("pid-path should not be set in %s mode", modeK8s)
		}
		if args.nodeName == "" {
			return fmt.Errorf("nodename is required")
		}
	}

	if args.mode == modeHost {
		if hostModeParams.hostContainerPidPath == "" {
			return fmt.Errorf("pid-path is required in %s mode", modeHost)
		}
	}

	return nil
}

// overrideHostMode overrides the values provided by the cli args
// with those provided from the configuration files. This allows do
// have an uniform deployment while being able to provide different
// knobs for different nodes.
// It runs before the logger is initialized, so it returns the messages
// to be logged once the logger is available.
func overrideHostMode(args *parameters, nodeConfig static.NodeConfig) ([]pendingLog, error) {
	var logs []pendingLog
	if nodeConfig.RouterMACPrefix != "" {
		args.routerMACPrefix = nodeConfig.RouterMACPrefix
	}
	if nodeConfig.LogLevel != "" {
		logs = append(logs, pendingLog{
			level: slog.LevelWarn,
			msg:   "DEPRECATED: logLevel in node configuration is deprecated, set logLevel in boot.yaml instead",
			args:  []any{"loglevel", nodeConfig.LogLevel},
		})
		args.logLevel = nodeConfig.LogLevel
	}
	if nodeConfig.NodeName != "" {
		logs = append(logs, pendingLog{
			level: slog.LevelInfo,
			msg:   "overriding node name from static configuration",
			args:  []any{"nodename", nodeConfig.NodeName},
		})
		args.nodeName = nodeConfig.NodeName
		return logs, nil
	}

	var err error
	args.nodeName, err = os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed to get hostname: %w", err)
	}
	logs = append(logs, pendingLog{
		level: slog.LevelInfo,
		msg:   "nodename not provided, using hostname",
		args:  []any{"nodename", args.nodeName},
	})
	return logs, nil
}

type pendingLog struct {
	level slog.Level
	msg   string
	args  []any
}

func fanOut(ctx context.Context, in <-chan event.GenericEvent, outs ...chan<- event.GenericEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-in:
			if !ok {
				return
			}
			for _, out := range outs {
				out <- evt
			}
		}
	}
}

func triggerKubernetesReconcile(
	triggerChan chan event.GenericEvent,
	name types.NamespacedName,
) func() {
	return func() {
		select {
		case triggerChan <- event.GenericEvent{
			Object: &metav1.PartialObjectMetadata{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name.Name,
					Namespace: name.Namespace,
				},
			},
		}:
			slog.Info("triggered reconciliation after DHCP daemon restart")
		default:
			slog.Debug("reconciliation already queued, skipping DHCP restart trigger")
		}
	}
}

func newDatapathConfigurator(args parameters) routerconfiguration.DatapathConfigurator {
	if args.datapath == datapathGrout {
		return routerconfiguration.NewGroutConfigurator(
			args.groutSocketPath, args.groutUnderlayPortMode(), args.routerMACPrefix,
		)
	}
	return &routerconfiguration.KernelDatapathConfigurator{RouterMACPrefix: args.routerMACPrefix}
}
