package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/Azure/eno/internal/cel"
	"github.com/Azure/eno/internal/controllers/liveness"
	"github.com/Azure/eno/internal/controllers/reconciliation"
	"github.com/Azure/eno/internal/controllers/tombstonerecovery"
	"github.com/Azure/eno/internal/flowcontrol"
	"github.com/Azure/eno/internal/k8s"
	"github.com/Azure/eno/internal/logging"
	"github.com/Azure/eno/internal/manager"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx := ctrl.SetupSignalHandler()
	var (
		debugLogging                 bool
		remoteKubeconfigFile         string
		remoteKubeconfigPollInterval time.Duration
		remoteQPS                    float64
		compositionSelector          string
		compositionNamespace         string
		resourceFilter               string
		namespaceCreationGracePeriod time.Duration
		namespaceCleanup             bool
		enoBuildVersion              string
		migratingFieldManagers       string
		migratingFields              string
		recoveryPendingThreshold     time.Duration

		mgrOpts = &manager.Options{
			Rest: ctrl.GetConfigOrDie(),
		}

		recOpts = reconciliation.Options{}
	)
	flag.BoolVar(&debugLogging, "debug", true, "Enable debug logging")
	flag.StringVar(&remoteKubeconfigFile, "remote-kubeconfig", "", "Path to the kubeconfig of the apiserver where the resources will be reconciled. The config from the environment is used if this is not provided")
	flag.DurationVar(&remoteKubeconfigPollInterval, "remote-kubeconfig-poll-interval", 10*time.Second, "How often to check --remote-kubeconfig for changes. The process exits when the contents change so it restarts with fresh credentials. Zero disables the check")
	flag.Float64Var(&remoteQPS, "remote-qps", 50, "Max requests per second to the remote apiserver")
	flag.DurationVar(&recOpts.Timeout, "timeout", time.Minute, "Per-resource reconciliation timeout. Avoids cases where client retries/timeouts are configured poorly and the loop gets blocked")
	flag.DurationVar(&recOpts.ReadinessPollInterval, "readiness-poll-interval", time.Second*5, "Interval at which non-ready resources will be checked for readiness")
	flag.DurationVar(&recOpts.MinReconcileInterval, "min-reconcile-interval", time.Second, "Minimum value of eno.azure.com/reconcile-interval that will be honored by the controller")
	flag.DurationVar(&recOpts.DefaultReconcileInterval, "default-reconcile-interval", time.Minute*5, "Reconcile interval used for resources that set 'eno.azure.io/use-default-reconcile-interval: true' but don't specify an explicit 'eno.azure.io/reconcile-interval'")
	flag.BoolVar(&recOpts.DisableServerSideApply, "disable-ssa", false, "Use non-strategic three-way merge patches instead of server-side apply")
	flag.StringVar(&compositionSelector, "composition-label-selector", labels.Everything().String(), "Optional label selector for compositions to be reconciled")
	flag.StringVar(&compositionNamespace, "composition-namespace", metav1.NamespaceAll, "Optional namespace to limit compositions that will be reconciled")
	flag.StringVar(&resourceFilter, "resource-filter", "", "Optional CEL filter expression for resources within compositions to be reconciled")
	flag.BoolVar(&recOpts.EnableTombstoneRecovery, "enable-tombstone-recovery", false, "Recover missing tombstones before reconciling synthesized resources")
	flag.DurationVar(&recoveryPendingThreshold, "tombstone-recovery-pending-threshold", time.Minute, "How long a Composition can wait on tombstone recovery before eno_tombstone_recovery_pending_compositions counts it")
	flag.DurationVar(&namespaceCreationGracePeriod, "ns-creation-grace-period", time.Second, "A namespace is assumed to be missing if it doesn't exist once one of its resources has existed for this long")
	flag.BoolVar(&namespaceCleanup, "namespace-cleanup", true, "Clean up orphaned resources caused by namespace force-deletions")
	flag.BoolVar(&recOpts.FailOpen, "fail-open", false, "Report that resources are reconciled once they've been seen, even if reconciliation failed. Overridden by individual resources with 'eno.azure.io/fail-open: true|false'")
	flag.StringVar(&migratingFieldManagers, "migrating-field-managers", os.Getenv("MIGRATING_FIELD_MANAGERS"), "Comma-separated list of Kubernetes SSA field manager names to take ownership from during migrations")
	flag.StringVar(&migratingFields, "migrating-fields", os.Getenv("MIGRATING_FIELDS"), "Comma-seperated list of fields Kubernetes fields(metadata.labels, spec, stringData...) to migrate the ownership to eno")
	flag.IntVar(&recOpts.MaxConcurrentReconciles, "max-concurrent-reconciles", 1, "Maximum number of concurrent reconciles for the reconciliation controller")
	mgrOpts.Bind(flag.CommandLine)
	flag.Parse()

	zapCfg := zap.NewProductionConfig()
	if debugLogging {
		zapCfg.Level = zap.NewAtomicLevelAt(zapcore.DebugLevel)
	}
	zl, err := zapCfg.Build()
	if err != nil {
		return err
	}
	enoBuildVersion = os.Getenv("ENO_BUILD_VERSION")
	logger := logging.NewLoggerWithBuild(zl, enoBuildVersion)

	mgrOpts.CompositionNamespace = compositionNamespace
	if compositionSelector != "" {
		var err error
		mgrOpts.CompositionSelector, err = labels.Parse(compositionSelector)
		if err != nil {
			return fmt.Errorf("invalid composition label selector: %w", err)
		}
	} else {
		mgrOpts.CompositionSelector = labels.Everything()
	}

	if resourceFilter != "" {
		var err error
		recOpts.ResourceFilter, err = cel.Parse(resourceFilter)
		if err != nil {
			return fmt.Errorf("invalid resource filter expression: %w", err)
		}
	}

	mgrOpts.Rest.UserAgent = "eno-reconciler"
	mgr, err := manager.NewReconciler(logger, mgrOpts)
	if err != nil {
		return fmt.Errorf("constructing manager: %w", err)
	}

	if namespaceCleanup {
		err = liveness.NewNamespaceController(mgr, 5, namespaceCreationGracePeriod)
		if err != nil {
			return fmt.Errorf("constructing namespace liveness controller: %w", err)
		}
	}

	remoteConfig := rest.CopyConfig(mgr.GetConfig())
	var remoteKubeconfigHash [32]byte
	if remoteKubeconfigFile != "" {
		if remoteConfig, remoteKubeconfigHash, err = k8s.GetRESTConfig(remoteKubeconfigFile); err != nil {
			return err
		}
	}
	if remoteQPS >= 0 {
		remoteConfig.QPS = float32(remoteQPS)
	}

	// Burst of 1 allows the first write to happen immediately, while subsequent writes are debounced/batched at writeBatchInterval.
	// This provides quick feedback in cases where only a few resources have changed.
	writeBuffer := flowcontrol.NewResourceSliceWriteBufferForManager(mgr)

	recOpts.Manager = mgr
	recOpts.WriteBuffer = writeBuffer
	recOpts.Downstream = remoteConfig

	if migratingFieldManagers != "" {
		recOpts.MigratingFieldManagers = strings.Split(migratingFieldManagers, ",")
		for i := range recOpts.MigratingFieldManagers {
			recOpts.MigratingFieldManagers[i] = strings.TrimSpace(recOpts.MigratingFieldManagers[i])
		}
	}

	if migratingFields != "" {
		recOpts.MigratingFields = strings.Split(migratingFields, ",")
		for i := range recOpts.MigratingFields {
			recOpts.MigratingFields[i] = strings.TrimSpace(recOpts.MigratingFields[i])
		}
	}

	var recoveryOpts tombstonerecovery.Options
	if recOpts.EnableTombstoneRecovery {
		recoveryOpts, err = validateTombstoneRecoveryOptions(recOpts.EnableTombstoneRecovery, compositionNamespace)
		if err != nil {
			return err
		}
		recoveryOpts.CompositionSelector = mgrOpts.CompositionSelector
		recoveryOpts.Downstream = remoteConfig
		recoveryOpts.PendingThreshold = recoveryPendingThreshold
		err = tombstonerecovery.NewController(mgr, recoveryOpts)
		if err != nil {
			return fmt.Errorf("constructing tombstone recovery controller: %w", err)
		}
	}

	err = reconciliation.New(mgr, recOpts)
	if err != nil {
		return fmt.Errorf("constructing reconciliation controller: %w", err)
	}

	logger.Info("reconciler configuration",
		"debugLogging", debugLogging,
		"remoteKubeconfigFile", remoteKubeconfigFile,
		"remoteQPS", remoteQPS,
		"timeout", recOpts.Timeout,
		"readinessPollInterval", recOpts.ReadinessPollInterval,
		"minReconcileInterval", recOpts.MinReconcileInterval,
		"defaultReconcileInterval", recOpts.DefaultReconcileInterval,
		"disableServerSideApply", recOpts.DisableServerSideApply,
		"compositionLabelSelector", compositionSelector,
		"compositionNamespace", compositionNamespace,
		"resourceFilter", resourceFilter,
		"enableTombstoneRecovery", recoveryOpts.Enabled,
		"recoveryCompositionNamespace", recoveryOpts.Namespace,
		"recoveryPendingThreshold", recoveryOpts.PendingThreshold,
		"namespaceCreationGracePeriod", namespaceCreationGracePeriod,
		"namespaceCleanup", namespaceCleanup,
		"failOpen", recOpts.FailOpen,
		"migratingFieldManagers", migratingFieldManagers,
		"migratingFields", migratingFields,
		"maxConcurrentReconciles", recOpts.MaxConcurrentReconciles,
		"enoBuildVersion", enoBuildVersion,
		"remoteKubeconfigPollInterval", remoteKubeconfigPollInterval,
	)

	// The remote client is built once from the kubeconfig, so exit when it changes to let the kubelet restart the container with the new credentials.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var remoteKubeconfigChanged atomic.Bool
	if remoteKubeconfigFile != "" && remoteKubeconfigPollInterval > 0 {
		go func() {
			onError := func(err error) {
				logger.Error(err, "failed to read remote kubeconfig while checking for changes", "remoteKubeconfigFile", remoteKubeconfigFile)
			}
			if k8s.WaitForFileChange(ctx, remoteKubeconfigFile, remoteKubeconfigHash, remoteKubeconfigPollInterval, onError) {
				logger.Info("remote kubeconfig changed, shutting down so the container restarts with the new credentials", "remoteKubeconfigFile", remoteKubeconfigFile)
				remoteKubeconfigChanged.Store(true)
				cancel()
			}
		}()
	}

	if err := mgr.Start(ctx); err != nil {
		return err
	}
	if remoteKubeconfigChanged.Load() {
		return fmt.Errorf("remote kubeconfig %q changed", remoteKubeconfigFile)
	}
	return nil
}

func validateTombstoneRecoveryOptions(enabled bool, compositionNamespace string) (tombstonerecovery.Options, error) {
	opts := tombstonerecovery.Options{Enabled: enabled}
	if !enabled {
		return opts, nil
	}
	opts.Namespace = os.Getenv("POD_NAMESPACE")
	if opts.Namespace == "" {
		return opts, fmt.Errorf("POD_NAMESPACE is required when --enable-tombstone-recovery is enabled")
	}
	if compositionNamespace != opts.Namespace {
		return opts, fmt.Errorf("--composition-namespace must match POD_NAMESPACE when tombstone recovery is enabled: got %q, want %q", compositionNamespace, opts.Namespace)
	}
	return opts, nil
}
