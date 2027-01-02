package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/krateo-platformops/core-provider/internal/tools/auditrec"
	"io"
	"log"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/go-logr/logr"

	"github.com/krateo-platformops/core-provider/internal/controllers/compositiondefinitions"
	"github.com/krateo-platformops/core-provider/internal/controllers/compositionmirror"
	"github.com/krateo-platformops/core-provider/internal/controllers/inspectorkinds"
	"github.com/krateo-platformops/core-provider/internal/controllers/kubernetestargets"
	"github.com/krateo-platformops/core-provider/internal/tools/crdcheck"
	"github.com/krateo-platformops/core-provider/internal/tools/deploy"
	"github.com/krateo-platformops/core-provider/internal/tools/pluralizer"
	"github.com/krateo-platformops/core-provider/internal/tools/secretstatus"
	"github.com/krateo-platformops/core-provider/internal/tools/writegate"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/plumbing/env"
	"github.com/krateo-platformops/plumbing/ptr"
	coordinationv1 "k8s.io/api/coordination/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/krateo-platformops/core-provider/apis"
	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/tools/writtenby"
	"github.com/krateo-platformops/provider-runtime/pkg/controller"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/ratelimiter"
	"github.com/krateo-platformops/provider-runtime/pkg/telemetry"

	"github.com/krateo-platformops/core-provider/internal/tools/health"
	"github.com/krateo-platformops/core-provider/internal/tools/servedkinds"
	coretelemetry "github.com/krateo-platformops/core-provider/internal/tools/telemetry"
	"github.com/stoewer/go-strcase"
)

const (
	providerName              = "Core"
	defaultOtelExportInterval = 30 * time.Second
)

// Build stamp, injected at image build time with -ldflags -X (see this module's Dockerfile and the
// build_args in .github/workflows/release-{tag,pullrequest}.yaml). Without it an incident can only
// be traced to a release version, never to a commit (#105).
//
// The defaults are deliberately non-empty so an unstamped build says so out loud instead of
// reporting a convincing-looking blank.
var (
	buildVersion = "dev"
	buildCommit  = "unknown"
)

// writtenBy is the stamp this binary puts on every CompositionDefinition status it writes
// (core-provider#669): its build version and commit as the build carries them.
func writtenBy() compositiondefinitionsv1alpha1.WrittenBy {
	return writtenby.New(buildVersion, buildCommit)
}

// Heap-profile sampling is OFF by default (core-provider #900).
//
// Go samples allocations for /debug/pprof/heap (runtime.MemProfileRate, 512 KiB by default).
// Every distinct allocation stack becomes a profile bucket that is never freed, and every GC
// walks all buckets in runtime.mProf_FlushLocked. Measured on the demo cluster's kyverno
// composition controller (90 s CPU profile, 2026-12-12): 150 CPU-s in 90 s, of which
// handler.Observe was 12.5 s; gcBgMarkWorker 59% cumulative, mProf_Flush 25% (33.6 s flat in
// (*bucket).mp), unlock2 10%; 103,667 heap-profile buckets (short-lived kind pods: 11-13k);
// NumGC 1,230,861 in about 17 h with GOMEMLIMIT 128Mi. The cost grows with process age and
// with the variety of allocation stacks (deeply recursive YAML/JSON parsing of a 3 MiB manifest).
//
// Only heap allocation sampling is switched off. pprof CPU, goroutine, block and mutex profiles
// are unaffected. To re-enable it, set GODEBUG=memprofilerate=524288 (any value the runtime
// accepts) on the container; the standard Go knob is honoured and no new flag exists.
func init() {
	if rate, ok := memProfileRateFor(os.Getenv("GODEBUG")); ok {
		runtime.MemProfileRate = rate
	}
}

// memProfileRateFor decides the heap-profile sampling rate to install. It returns ok=false when
// godebug (the GODEBUG value) carries a memprofilerate setting, in which case the runtime has
// already applied it and must be left alone. Otherwise it returns (0, true): sampling off.
// GODEBUG is a comma-separated list of key=value pairs, so the key is matched exactly:
// "xmemprofilerate=1" is some other setting and does not count.
func memProfileRateFor(godebug string) (rate int, ok bool) {
	for _, kv := range strings.Split(godebug, ",") {
		key, _, _ := strings.Cut(strings.TrimSpace(kv), "=")
		if key == "memprofilerate" {
			return 0, false
		}
	}
	return 0, true
}

// runSubcommand runs an offline subcommand when args (os.Args[1:]) names one, and reports whether it
// did. main calls it BEFORE any flag is defined or parsed and before the manager is set up: a
// subcommand never reads a kubeconfig, never contacts a cluster and never starts the controller manager.
// It lives in main.go because the Dockerfile builds `main.go` alone.
func runSubcommand(args []string, stdout, stderr io.Writer) (code int, handled bool) {
	if len(args) > 0 && args[0] == crdcheck.Name {
		return crdcheck.Main(args[1:], stdout, stderr, buildVersion), true
	}
	return 0, false
}

// main exits with run's code. run returns rather than calling os.Exit, so its deferred telemetry
// and log shutdowns always run and flush buffered spans, metrics and log records; os.Exit inside it
// skipped every defer (provider-runtime's review of #434, L3).
func main() {
	// Offline subcommands (`crdcheck`) are detected before flag.Parse and before any manager setup, so
	// the controller path below is unchanged for every other invocation.
	if code, handled := runSubcommand(os.Args[1:], os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	os.Exit(run())
}

// managerDrain is how long the manager waits for the reconciles in flight after SIGTERM. The chart's sum beside
// terminationGracePeriodSeconds counts it.
const managerDrain = 30 * time.Second

func run() int {
	envVarPrefix := fmt.Sprintf("%s_PROVIDER", strcase.UpperSnakeCase(providerName))

	debug := flag.Bool("debug", env.Bool(fmt.Sprintf("%s_DEBUG", envVarPrefix), false), "Run with debug logging.")
	// SyncPeriod is the controller-runtime cache re-list interval. The CD reconcile reads the
	// CompositionDefinition from this informer cache; if a watch event for a spec.chart.version bump
	// is missed/late, the engine keeps reconciling the stale version (regenerating the OLD generated
	// CRD version) and only self-heals at the next full re-list -- so a 1h default meant a live
	// installer/component version upgrade could hang for up to an hour and in practice needed a manual
	// engine restart to force a re-list (D3, "nudges must not exist", 2026-07-08). Default to 10m so a
	// missed watch self-heals within minutes without any manual nudge; the CD population is small
	// (dozens), so the extra re-list load is negligible. Still overridable via KRATEO_CORE_PROVIDER_SYNC.
	syncPeriod := flag.Duration("sync", env.Duration(fmt.Sprintf("%s_SYNC", envVarPrefix), time.Minute*10), "Controller manager cache re-list period such as 300ms, 1.5h, or 2h45m")
	pollInterval := flag.Duration("poll", env.Duration(fmt.Sprintf("%s_POLL_INTERVAL", envVarPrefix), time.Minute*3), "Poll interval controls how often an individual resource should be checked for drift.")
	maxReconcileRate := flag.Int("max-reconcile-rate", env.Int(fmt.Sprintf("%s_MAX_RECONCILE_RATE", envVarPrefix), 5), "The global maximum rate per second at which resources may checked for drift from the desired state.")
	// #414: off = dry run (dangling controller bindings are logged, not deleted).
	removeDanglingRBAC := flag.Bool("remove-dangling-controller-rbac", env.Bool(fmt.Sprintf("%s_REMOVE_DANGLING_CONTROLLER_RBAC", envVarPrefix), false),
		"Delete RoleBindings/ClusterRoleBindings whose only subject is a retired composition controller's absent ServiceAccount (#414). Off: log them only.")
	leaderElection := flag.Bool("leader-election", env.Bool(fmt.Sprintf("%s_LEADER_ELECTION", envVarPrefix), false), "Use leader election for the controller manager.")
	metricsEnabled := flag.Bool("otel-enabled", env.Bool("OTEL_ENABLED", false), "Enable OTLP metrics export for provider-runtime telemetry.")
	tracingEnabled := flag.Bool("otel-tracing-enabled", env.Bool("OTEL_TRACING_ENABLED", false), "Enable OTLP trace export (distributed reconcile traces).")
	logsEnabled := flag.Bool("otel-logs-enabled", env.Bool("OTEL_LOGS_ENABLED", false), "Enable OTLP log export (logs as a first-class OTel signal, in addition to the stderr JSON stream).")
	auditLogsEnabled := flag.Bool("otel-audit-logs-enabled", env.Bool("OTEL_AUDIT_LOGS_ENABLED", false), "Export ONLY controller audit records over OTLP, on a dedicated logger provider; the log stream stays on stderr.")
	metricsServiceName := flag.String("otel-service-name", fmt.Sprintf("%s-provider", strcase.KebabCase(providerName)), "The service name attached to exported OTLP metrics/traces.")
	metricsExportInterval := flag.Duration("otel-export-interval", env.Duration("OTEL_EXPORT_INTERVAL", defaultOtelExportInterval), "The interval used to export OTLP metrics.")
	maxErrorRetryInterval := flag.Duration("max-error-retry-interval", env.Duration(fmt.Sprintf("%s_MAX_ERROR_RETRY_INTERVAL", envVarPrefix), 1*time.Minute), "The maximum interval between retries when an error occurs. This should be less than the half of the poll interval.")
	minErrorRetryInterval := flag.Duration("min-error-retry-interval", env.Duration(fmt.Sprintf("%s_MIN_ERROR_RETRY_INTERVAL", envVarPrefix), 1*time.Second), "The minimum interval between retries when an error occurs. This should be less than max-error-retry-interval.")

	// The chart's livenessProbe/readinessProbe reach this port by the container port name "health"
	// (helm/core-provider, healthProbe.port), and render it into this env var, so the two move together.
	healthProbePort := flag.Int("health-probe-port", env.Int(fmt.Sprintf("%s_HEALTH_PROBE_PORT", envVarPrefix), 8081),
		"The port serving /healthz (liveness: the process answers) and /readyz (readiness: the manager's informers have completed their first successful list). 0 disables both.")

	rbacGranterMode := flag.String("rbac-granter-mode", env.String(fmt.Sprintf("%s_RBAC_GRANTER_MODE", envVarPrefix), "off"),
		"The RBAC granter (#812 stage 2): off (default), shadow or write. Shadow computes what core-provider would grant each composition and compares it with what its controller self-granted; it writes nothing. Write also writes the grant (union-only), the commit marker and the heartbeat Lease, and revokes by owner label when a composition is deleted.")
	rbacGranterPrune := flag.String("rbac-granter-prune", env.String(fmt.Sprintf("%s_RBAC_GRANTER_PRUNE", envVarPrefix), "off"),
		"Stale-rule removal of the RBAC granter (#814): off (default), report or on. Report computes, logs and counts what it would remove from a composition's derived roles and writes nothing; on writes per-owner provenance and removes a rule no owner claims, only once the cdc has recorded status.rbacDeployedDigest equal to the grant's digest. Anything else is refused at startup. Only write mode acts on it.")
	rbacGranterExceptions := flag.String("rbac-granter-exceptions", env.String(fmt.Sprintf("%s_RBAC_GRANTER_EXCEPTIONS", envVarPrefix), ""),
		"JSON array of the approved clamp exceptions: the chart value cdcRBACPolicy.exceptions, the same list the ValidatingAdmissionPolicy renders.")
	inspectorKindsMode := flag.String("inspector-kinds-mode", env.String(fmt.Sprintf("%s_INSPECTOR_KINDS_MODE", envVarPrefix), "off"),
		"The chart value chartInspector.kinds.mode: off (default), report or on. With report and on core-provider keeps the ClusterRole that lets chart-inspector read the kinds of the cluster's CRDs.")
	inspectorKindsRole := flag.String("inspector-kinds-role", env.String(fmt.Sprintf("%s_INSPECTOR_KINDS_ROLE", envVarPrefix), ""),
		"The name of that ClusterRole, and of the chart's ClusterRoleBinding to it.")
	flag.Parse()

	log.Default().SetOutput(os.Stderr)

	logLevel := slog.LevelInfo
	if *debug {
		logLevel = slog.LevelDebug
	}

	// Identify ALL OTel signal pipelines (metrics, traces, logs) via the standard OTel env BEFORE any
	// exporter/handler is built. OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES are the one source
	// every pipeline reads (provider-runtime has honoured cfg.ServiceName too since v1.9.1, unless
	// OTEL_SERVICE_NAME is set), so metrics, traces and logs carry the same service.name/version. core-provider is the engine/operator, so it carries no composition-id.
	os.Setenv("OTEL_SERVICE_NAME", *metricsServiceName)
	// service.version prefers the binary's own build stamp over the SERVICE_VERSION the chart injects:
	// the stamp describes the image that is actually running, whereas the env var describes what the
	// chart believes it deployed, and the two diverge whenever a tag is moved or an image is pinned by
	// digest. SERVICE_VERSION remains the fallback for unstamped (local/dev) builds so nothing that
	// reads service.version today loses it. service.build.commit is added alongside rather than folded
	// into service.version, so dashboards keyed on the release version keep working while an incident
	// can still be attributed to an exact commit (#105).
	var attrPairs []string
	if buildVersion != "dev" && buildVersion != "" {
		attrPairs = append(attrPairs, "service.version="+buildVersion)
	} else if sv := os.Getenv("SERVICE_VERSION"); sv != "" {
		attrPairs = append(attrPairs, "service.version="+sv)
	}
	attrPairs = append(attrPairs, "service.build.commit="+buildCommit)
	attrs := strings.Join(attrPairs, ",")
	if existing := os.Getenv("OTEL_RESOURCE_ATTRIBUTES"); existing != "" {
		attrs = existing + "," + attrs
	}
	os.Setenv("OTEL_RESOURCE_ATTRIBUTES", attrs)

	// Install the OTLP LoggerProvider BEFORE building the log handler, so logging.NewOTelHandler's
	// otelslog bridge captures it and log records export over OTLP (gated OTEL_LOGS_ENABLED). No app
	// logger exists yet, so a bootstrap error goes to the stdlib logger.
	logsShutdown, err := coretelemetry.SetupOTLPLogs(context.Background(), *logsEnabled, *metricsServiceName)
	if err != nil {
		log.Default().Printf("cannot initialize OpenTelemetry logs: %v", err)
		return 1
	}

	// Emit logs as one JSON object per line in the OTel log model (RFC3339Nano UTC `timestamp`,
	// SeverityNumber, service.name, trace correlation) for logs-ingester, AND — when OTEL_LOGS_ENABLED
	// — tee them to the OTLP pipeline. Shared handler from provider-runtime; see
	// docs/log-ingester-compatibility.md.
	// slog-backed, not logr-backed: only a slog Logger can carry a context, so logging.WithContext(log,
	// ctx) at the reconcile sites adds trace_id/span_id to their records (provider-runtime v1.13.0;
	// review of #434, L1). The logr-backed form silently ignored WithContext.
	stderrLog := slog.New(logging.NewOTelHandler(logLevel, os.Stderr, *metricsServiceName))
	log := logging.NewSlogLogger(*stderrLog)

	// Announce the build stamp first: `kubectl logs` alone should answer "which commit is this pod
	// running", without needing an OTel pipeline or a metrics scrape (#105).
	log.Info("starting core-provider", "version", buildVersion, "commit", buildCommit)

	// controller-runtime logger at INFO (our logger above handles debug).
	ctrl.SetLogger(logr.FromSlogHandler(logging.NewOTelHandler(slog.LevelInfo, os.Stderr, *metricsServiceName)))

	// The exit, whatever ends the process from here on. The signals below are added to it as they are set up.
	exit := &coretelemetry.Exit{Limits: coretelemetry.DefaultExitLimits, Log: stderrLog, Gate: writegate.Process, Logs: logsShutdown}
	defer exit.Run()

	log.Debug("Starting",
		"sync-period", syncPeriod.String(),
		"poll-interval", pollInterval.String(),
		"max-reconcile-rate", *maxReconcileRate,
		"leader-election", *leaderElection,
		"max-error-retry-interval", maxErrorRetryInterval.String(),
		"min-error-retry-interval", minErrorRetryInterval.String(),
		"otel-enabled", *metricsEnabled,
		"otel-service-name", *metricsServiceName,
		"otel-export-interval", metricsExportInterval.String())

	// Which Secrets a definition or a target may name (chart values secretReferences.namespace and .server). An
	// unknown value refuses to start. Before any controller, since the readers ask for it.
	if err := pullsecret.Configure(os.Getenv); err != nil {
		log.Error(err, "Invalid setting for Secret references")
		return 1
	}
	log.Info("Rules for the Secrets that definitions and targets name",
		"namespace", string(pullsecret.NamespaceRule.Mode()), "server", string(pullsecret.ServerRule.Mode()))

	// #660: the composition controllers' ownership Lease timings, from the chart value they read too
	// (cdc.ownershipLease, rendered into this pod's ConfigMap under the controllers' env names). Every
	// wait on those Leases is measured by them. An invalid set refuses to start, naming the three.
	leaseTimings, err := deploy.OwnershipLeaseTimingsFromEnv(os.LookupEnv)
	if err != nil {
		log.Error(err, "Invalid ownership lease timings")
		return 1
	}
	log.Info("Composition controllers' ownership lease timings", "duration", leaseTimings.Duration.String(),
		"renewDeadline", leaseTimings.RenewDeadline.String(), "retryPeriod", leaseTimings.RetryPeriod.String())

	telemetryEnabled := *metricsEnabled
	telemetryExportInterval := *metricsExportInterval

	// Metrics AND traces come from provider-runtime's telemetry.Setup since v1.14 (#395, its
	// design-tracing §11.4): one TracerProvider owns the global, and the reconciler's reconcile /
	// observe / create / update / delete spans parent core-provider's own
	// compositiondefinition.observe span (coretelemetry.Tracer() uses the global). Setup installs the
	// W3C propagator on every call, tracing on or off, which core-provider's SetupTracing did before.
	// Tracing exports OTLP/HTTP only: with OTEL_TRACING_ENABLED and protocol grpc, Setup refuses to
	// start rather than send HTTP to a gRPC port.
	telemetryMetrics, telemetryShutdown, err := telemetry.Setup(context.Background(), log, telemetry.Config{
		Enabled:        telemetryEnabled,
		TracingEnabled: *tracingEnabled,
		ServiceName:    *metricsServiceName,
		ExportInterval: telemetryExportInterval,
	})
	if err != nil {
		log.Error(err, "Cannot initialize OpenTelemetry telemetry")
		return 1
	}
	exit.Metrics = telemetryShutdown

	cfg, err := ctrl.GetConfig()
	if err != nil {
		log.Error(err, "Cannot get API server rest config")
		return 1
	}
	// Errors on Secrets and ConfigMaps no longer include details, whichever client sent the request.
	secretstatus.Install(cfg)
	// A lost Lease ends mgr.Start without waiting for the reconciles in flight. No client made from cfg changes the
	// cluster any more once the exit has begun.
	writegate.Process.Install(cfg)

	// "0" is controller-runtime's value for "no probe server".
	healthProbeBindAddress := "0"
	if *healthProbePort != 0 {
		healthProbeBindAddress = fmt.Sprintf(":%d", *healthProbePort)
	}

	// core-provider hosts no admission webhooks (None conversion + an in-apiserver
	// MutatingAdmissionPolicy), so there is no webhook server or serving certificate.
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		HealthProbeBindAddress: healthProbeBindAddress,
		LeaderElection:         *leaderElection,
		LeaderElectionID:       fmt.Sprintf("leader-election-%s-provider", strcase.KebabCase(providerName)),
		// Hand the Lease over on shutdown, after the in-flight reconciles drain, instead of making the
		// next pod of a rolling update wait out the lease duration (#382). Safe because run returns
		// as soon as mgr.Start does, and its exit changes nothing in the cluster: it shuts the write gate first.
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       ptr.To(managerDrain),
		Cache: cache.Options{
			SyncPeriod: syncPeriod,
			// #653: pool members' ownership Leases are watched, in the management namespace only. Every
			// node's Lease (kube-node-lease) renews every 10s and is none of this process's business.
			ByObject: map[client.Object]cache.ByObject{
				&coordinationv1.Lease{}: {Namespaces: map[string]cache.Config{compositiondefinitions.ManagementNamespace: {}}},
				// #885 b: ApiRefRBACComplete reads the apiRef Roles and RoleBindings that exist. Only the ones
				// core-provider labels as such are cached, never every Role in the cluster.
				&rbacv1.Role{}:        {Label: apiRefRBACSelector},
				&rbacv1.RoleBinding{}: {Label: apiRefRBACSelector},
			},
		},
		Metrics: metricsserver.Options{
			BindAddress: ":8080",
		},
		Controller: config.Controller{
			UsePriorityQueue: ptr.To(true),
		},
	})
	if err != nil {
		log.Error(err, "Cannot create controller manager")
		return 1
	}

	// #589. The Kinds this engine reconciles are CRDs from the separate core-provider-crds chart.
	// Without them the manager would start and fail only at the cache-sync timeout, with a message
	// naming neither the chart nor the version. Ask the manager's own RESTMapper first and refuse to
	// start with one error that names both. A restart after the CRDs are installed recovers.
	if err := servedkinds.Check(mgr.GetRESTMapper(), servedkinds.Required, buildVersion); err != nil {
		log.Error(err, "Cannot start: required CRDs are not served")
		return 1
	}

	// Probes (#333). Liveness answers from the probe server alone, so a slow or failing reconcile
	// never restarts the engine. Readiness reports whether the engine can SEE what it reconciles:
	// not ready until the manager's informers have completed their first successful list. The chart
	// used to TCP-probe the always-bound metrics port instead, which a process that had never listed
	// anything satisfied.
	if err := health.Register(mgr); err != nil {
		log.Error(err, "Cannot register health probes")
		return 1
	}

	o := controller.Options{
		Logger:                  log,
		MaxConcurrentReconciles: *maxReconcileRate,
		PollInterval:            *pollInterval,
		GlobalRateLimiter:       ratelimiter.NewGlobalExponential(*minErrorRetryInterval, *maxErrorRetryInterval),
		UsePriorityQueue:        ptr.To(true),
		QueueWaitRecorder:       telemetryMetrics,
	}

	if err := apis.AddToScheme(mgr.GetScheme()); err != nil {
		log.Error(err, "Cannot add APIs to scheme")
		return 1
	}
	// core-provider#423: one controller audit record per write that changed what an object holds.
	// OTEL_AUDIT_LOGS_ENABLED gives the records their own OTLP provider, so they reach krateo_audit
	// without exporting the whole log stream (Diego, 2026-11-14).
	auditLogs, auditExport, err := coretelemetry.NewAuditLoggerProvider(context.Background(), *auditLogsEnabled, *metricsServiceName, stderrLog)
	if err != nil {
		log.Error(err, "Cannot initialize the audit OTLP logger provider")
		return 1
	}
	exit.Audit = auditExport
	auditRecorder, hasActor, err := auditrec.New(mgr.GetConfig(), auditLogs)
	if err != nil {
		log.Error(err, "Cannot create the audit recorder")
		return 1
	}
	if !hasActor {
		log.Info("POD_NAMESPACE or POD_SERVICE_ACCOUNT is unset: audit records will name no actor and be marked incomplete")
	}
	kindsMode, err := inspectorkinds.ParseMode(*inspectorKindsMode)
	if err != nil {
		log.Error(err, "Invalid setting for the kinds chart-inspector may read")
		return 1
	}
	inspectorKinds, err := inspectorkinds.Setup(mgr, inspectorkinds.Options{Mode: kindsMode, Role: *inspectorKindsRole, Audit: auditRecorder}, log)
	if err != nil {
		log.Error(err, "Cannot setup the keeper of the kinds chart-inspector may read")
		return 1
	}
	if err := compositiondefinitions.Setup(mgr, compositiondefinitions.Options{
		InspectorKinds:     inspectorKinds,
		LeaseTimings:       leaseTimings,
		Audit:              auditRecorder,
		ControllerOptions:  o,
		Metrics:            telemetryMetrics,
		Pluralizer:         pluralizer.New(false),
		RemoveDanglingRBAC: *removeDanglingRBAC,
		WrittenBy:          writtenBy(),
	}); err != nil {
		log.Error(err, "Cannot setup controllers")
		return 1
	}
	// #393. The scale-to-zero reconciler gets ONE live client, built once, as provider-runtime's
	// scaletozero helper requires: it lists metadata-only with pagination, which the manager's cached
	// client cannot do, and reading through the cache would start a metadata informer per Kind, the
	// memory scale-to-zero exists to save. It shares the manager's scheme (client-go's, which has
	// apps/v1 and autoscaling/v1 for the Deployment scale) and RESTMapper (lazy, so a Kind created
	// after startup resolves on first use).
	live, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		log.Error(err, "Cannot create the scale-to-zero client")
		return 1
	}
	if err := compositiondefinitions.SetupScaleToZero(mgr, live, log, compositiondefinitions.CDCtemplateDeploymentPath, writtenBy()); err != nil {
		log.Error(err, "Cannot setup the scale-to-zero controller")
		return 1
	}
	// #691. The apiRef Roles reconciler: the namespaced reads of a definition's apiRef are Roles in the
	// namespaces its compositions' reads land in. It shares the definition reconciler's planner.
	if err := compositiondefinitions.SetupApiRefRoles(mgr, dynamic.NewForConfigOrDie(mgr.GetConfig()), log); err != nil {
		log.Error(err, "Cannot setup the apiRef Roles controller")
		return 1
	}
	// #812 stage 2, PR 2. The RBAC granter in SHADOW mode: computes the grant each composition would
	// get from chart-inspector and compares it with the live roles. Writes nothing. Off registers
	// nothing (no controller, no watch, no call).
	if err := compositiondefinitions.SetupRBACGranterFromConfig(mgr, auditRecorder, *rbacGranterMode, *rbacGranterPrune, *rbacGranterExceptions, log); err != nil {
		log.Error(err, "Cannot setup the RBAC granter")
		return 1
	}
	if err := kubernetestargets.Setup(mgr, kubernetestargets.Options{
		ControllerOptions: o,
		ChartInspector: func() (deploy.ChartInspectorCoords, error) {
			return deploy.ChartInspectorCoordsFromConfigmapTemplate(compositiondefinitions.CDCtemplateConfigmapPath)
		},
	}); err != nil {
		log.Error(err, "Cannot setup KubernetesTarget controller")
		return 1
	}
	if err := compositionmirror.Setup(mgr, compositionmirror.Options{
		Audit:             auditRecorder,
		ControllerOptions: o,
	}); err != nil {
		log.Error(err, "Cannot setup composition mirror controller")
		return 1
	}
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "Cannot start controller manager")
		return 1
	}
	return 0
}

// apiRefRBACSelector selects the Roles and RoleBindings core-provider writes for a definition's apiRef
// (#691): the ones carrying deploy.ApiRefRBACLabel, whatever its value.
var apiRefRBACSelector = func() labels.Selector {
	req, err := labels.NewRequirement(deploy.ApiRefRBACLabel, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	return labels.NewSelector().Add(*req)
}()
