package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"k8s.io/client-go/kubernetes"
	"log"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/krateo-platformops/unstructured-runtime/pkg/controller/builder"
	"github.com/krateo-platformops/unstructured-runtime/pkg/telemetry"

	"github.com/go-logr/logr"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/auditrec"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/authn"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/chartinspector"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/checkedcharts"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/composition"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/health"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/manager"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/metrics"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/ownership"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/rbacgrant"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/snowplow"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/archive"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/dynamic"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/pullsecret"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/rbac"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/secretstatus"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/tools/writegate"
	"github.com/krateo-platformops/composition-dynamic-controller/internal/writtenby"
	"github.com/krateo-platformops/plumbing/env"
	"github.com/krateo-platformops/plumbing/kubeutil/event"
	"github.com/krateo-platformops/plumbing/kubeutil/eventrecorder"
	"github.com/krateo-platformops/plumbing/ptr"

	"github.com/krateo-platformops/unstructured-runtime/pkg/logging"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/saturation"
	"github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	serviceName               = "composition-dynamic-controller"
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

// writtenBy is the stamp this binary puts on every composition status it writes (core-provider#669):
// its build version and commit as the build carries them.
func writtenBy() writtenby.Stamp {
	return writtenby.Stamp{Version: buildVersion, Commit: buildCommit}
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

// main exits with run's code. It is the only place that ends the process: run and what it calls return a code
// instead, so that run's deferred exit steps (auditrec.Exit) always run.
func main() { os.Exit(run()) }

func run() int {
	// Flags
	kubeconfig := flag.String("kubeconfig", env.String("KUBECONFIG", ""),
		"absolute path to the kubeconfig file")
	debug := flag.Bool("debug",
		env.Bool("COMPOSITION_CONTROLLER_DEBUG", false), "dump verbose output")
	// The literal defaults below are NOT what runs on a cluster. core-provider's own chart ships
	// cdc.env with COMPOSITION_CONTROLLER_WORKERS=10 and _RESYNC_INTERVAL=60s
	// (helm/core-provider/values.yaml, rationale in docs/configuration.md); the per-controller
	// configmap is templated from cdc.env (assets/cdc/configmap.yaml) and reached through
	// envFrom.configMapRef (assets/cdc/deployment.yaml). Both values therefore land on EVERY
	// chart install, not as a cluster-local override — 1 worker and 3m only ever apply to a
	// hand-run binary.
	//
	// Precedence, because it is the opposite way round from most flag/env wiring: the env var is
	// the flag's DEFAULT, so an explicit -workers/-resync-interval arg WINS over the configmap and
	// the configmap wins otherwise. A per-composition override is therefore an arg on the spawned
	// Deployment, not an env edit.
	//
	// Read the configmap, not this line, when reasoning about reconcile concurrency or tick rate.
	workers := flag.Int("workers", env.Int("COMPOSITION_CONTROLLER_WORKERS", 1), "number of workers")
	resyncInterval := flag.Duration("resync-interval",
		env.Duration("COMPOSITION_CONTROLLER_RESYNC_INTERVAL", time.Minute*3), "resync interval")
	resourceGroup := flag.String("group",
		env.String("COMPOSITION_CONTROLLER_GROUP", ""), "resource api group")
	resourceVersion := flag.String("version",
		env.String("COMPOSITION_CONTROLLER_VERSION", ""), "resource api version")
	resourceName := flag.String("resource",
		env.String("COMPOSITION_CONTROLLER_RESOURCE", ""), "resource plural name")
	namespace := flag.String("namespace",
		env.String("COMPOSITION_CONTROLLER_NAMESPACE", ""), "namespace to watch, empty for all namespaces")
	chart := flag.String("chart",
		env.String("COMPOSITION_CONTROLLER_CHART", ""), "chart")
	urlChartInspector := flag.String("urlChartInspector",
		env.String("URL_CHART_INSPECTOR", "http://chart-inspector.krateo-system.svc.cluster.local:8081/"), "url chart inspector")
	saName := flag.String("saName",
		env.String("COMPOSITION_CONTROLLER_SA_NAME", ""), "service account name")
	saNamespace := flag.String("saNamespace",
		env.String("COMPOSITION_CONTROLLER_SA_NAMESPACE", ""), "service account namespace")
	statusDataTemplate := flag.String("status-data-template",
		env.String("COMPOSITION_CONTROLLER_STATUS_DATA_TEMPLATE", ""),
		"JSON-encoded statusDataTemplate ([{forPath,expression}]) shipped by core-provider from the CompositionDefinition")
	apiRefName := flag.String("api-ref-name",
		env.String("COMPOSITION_CONTROLLER_API_REF_NAME", ""),
		"name of the RESTAction resolved (via snowplow) for the .api status-projection source; empty disables apiRef resolution")
	apiRefNamespace := flag.String("api-ref-namespace",
		env.String("COMPOSITION_CONTROLLER_API_REF_NAMESPACE", ""),
		"namespace of the apiRef RESTAction")
	apiRefExtras := flag.String("api-ref-extras",
		env.String("COMPOSITION_CONTROLLER_API_REF_EXTRAS", ""),
		"JSON object of static extras merged into the apiRef resolution (snowplow spec.apiRef.extras)")
	snowplowURL := flag.String("snowplow-url",
		env.String("URL_SNOWPLOW", "http://snowplow.krateo-system.svc.cluster.local:8081"),
		"snowplow base URL for resolving RESTActions (.api status source)")
	authnURL := flag.String("authn-url",
		env.String("URL_AUTHN", "http://authn.krateo-system.svc.cluster.local:8082"),
		"authn base URL for exchanging the projected ServiceAccount token for a service JWT")
	saTokenPath := flag.String("serviceaccount-token-path",
		env.String("COMPOSITION_CONTROLLER_SERVICEACCOUNT_TOKEN_PATH", authn.DefaultTokenPath),
		"path to the projected (authn-audience) ServiceAccount token used to authenticate to authn")
	maxErrorRetryInterval := flag.Duration("max-error-retry-interval",
		env.Duration("COMPOSITION_CONTROLLER_MAX_ERROR_RETRY_INTERVAL", 60*time.Second), "The maximum interval between retries when an error occurs. This should be less than the half of the poll interval.")
	minErrorRetryInterval := flag.Duration("min-error-retry-interval",
		env.Duration("COMPOSITION_CONTROLLER_MIN_ERROR_RETRY_INTERVAL", 1*time.Second), "The minimum interval between retries when an error occurs. This should be less than max-error-retry-interval.")
	maxErrorRetry := flag.Int("max-error-retries",
		env.Int("COMPOSITION_CONTROLLER_MAX_ERROR_RETRIES", 5), "How many times to retry the processing of a resource when an error occurs before giving up and dropping the resource.")
	metricsServerPort := flag.Int("metrics-server-port",
		env.Int("COMPOSITION_CONTROLLER_METRICS_SERVER_PORT", 0), "The address to bind the metrics server to. If empty, metrics server is disabled.")
	// The probe port is a contract with the per-version Deployment template
	// (helm/core-provider/assets/cdc/deployment.yaml, cdc.healthProbe.port), whose readiness and
	// liveness probes point here. It is on by default because the template probes it by default.
	healthProbePort := flag.Int("health-probe-port",
		env.Int("COMPOSITION_CONTROLLER_HEALTH_PROBE_PORT", 8081),
		"The port serving /healthz (liveness: the process answers) and /readyz (readiness: the informer has completed its first successful list). 0 disables both.")
	// CPU-saturation gating (#66), OFF BY DEFAULT. With it on, the controller bounds its own
	// reconciles by its container's CPU pressure, so a saturated controller slows itself down before
	// its probes fail.
	saturationEnabled := flag.Bool("saturation-enabled",
		env.Bool("COMPOSITION_CONTROLLER_SATURATION_ENABLED", false),
		"Bound reconciles by this controller's own CPU pressure (cgroup v2 cpu.pressure). Off by default.")
	cpuPressureThreshold := flag.Float64("cpu-pressure-threshold",
		env.Float64("COMPOSITION_CONTROLLER_CPU_PRESSURE_THRESHOLD", 0),
		"CPU pressure percentage (the share of the last 10s window in which some task waited for CPU, from cpu.pressure \"some total\") above which the controller counts as saturated. 0 = the runtime default (50, provisional). Read only with -saturation-enabled.")
	gracefulShutdownTimeout := flag.Duration("graceful-shutdown-timeout",
		env.Duration("COMPOSITION_CONTROLLER_GRACEFUL_SHUTDOWN_TIMEOUT", 30*time.Second),
		"Max time to let in-flight reconciles finish after SIGTERM before the process exits. Must be set below the pod's terminationGracePeriodSeconds. 0 disables the drain (abrupt shutdown); negative waits indefinitely.")
	safeReleaseName := flag.Bool("safe-release-name",
		env.Bool("COMPOSITION_CONTROLLER_SAFE_RELEASE_NAME", true), "If disabled the randmom suffix is not appended in the Helm release name. This can be useful for avoid having problems with complex helm charts. The use of this option is highly discouraged, as it can lead to release name collisions.")
	rbacGrant := flag.String("rbac-grant",
		env.String(rbacgrant.EnvMode, rbacgrant.ModeSelf),
		"Who grants this controller's derived RBAC (core-provider#812 stage 2): 'self' (default) derives and applies it here; 'wait' applies none and installs or upgrades only once core-provider's granter has recorded the grant. core-provider renders 'wait' per target and never for a remote one.")
	otelEnabled := flag.Bool("otel-enabled", env.Bool("OTEL_ENABLED", false), "Enable OTLP metrics export for provider-runtime telemetry.")
	otelTracingEnabled := flag.Bool("otel-tracing-enabled", env.Bool("OTEL_TRACING_ENABLED", false), "Enable OTLP trace export (distributed reconcile traces).")
	otelLogsEnabled := flag.Bool("otel-logs-enabled", env.Bool("OTEL_LOGS_ENABLED", false), "Enable OTLP log export (logs as a first-class OTel signal, in addition to the stderr JSON stream).")
	otelAuditLogsEnabled := flag.Bool("otel-audit-logs-enabled", env.Bool("OTEL_AUDIT_LOGS_ENABLED", false), "Export ONLY controller audit records over OTLP, on a dedicated logger provider; the log stream stays on stderr.")
	otelServiceName := flag.String("otel-service-name", serviceName, "The service name attached to exported OTLP metrics/traces.")
	otelExportInterval := flag.Duration("otel-export-interval", env.Duration("OTEL_EXPORT_INTERVAL", defaultOtelExportInterval), "The interval used to export OTLP metrics.")
	deploymentName := flag.String("deployment-name", env.String("DEPLOYMENT_NAME", ""), "The deployment name for stable resource identification in metrics.")
	leaseName := flag.String("lease-name", env.String("COMPOSITION_CONTROLLER_LEASE_NAME", ""), "The coordination.k8s.io Lease, in the pod's namespace, this controller must hold to reconcile (core-provider renders it). Empty: no Lease.")
	poolWorkers := flag.Int("pool-workers", env.Int("COMPOSITION_CONTROLLER_POOL_WORKERS", 0), "Pool mode only: the process TOTAL of concurrent reconciles across every member (core-provider#561), distinct from -workers, which stays each member's own default. Required in pool mode.")
	poolIndex := flag.String("pool-index", env.String("COMPOSITION_CONTROLLER_POOL_INDEX", ""), "Pool mode (core-provider docs/design/cdc-pooling.md §5c): the membership index ConfigMap, in the pod's namespace, naming the members this process runs. Empty: a dedicated controller for the GVR in the flags.")
	// service.version prefers the binary's own build stamp over the SERVICE_VERSION the chart injects
	// (chart-set cdc.image.tag): the stamp describes the image actually running, the env var describes
	// what the chart believes it deployed, and they diverge whenever a tag is moved or an image is
	// pinned by digest. SERVICE_VERSION stays the fallback for unstamped (local/dev) builds (#105).
	serviceVersion := env.String("SERVICE_VERSION", "")
	if buildVersion != "dev" && buildVersion != "" {
		serviceVersion = buildVersion
	}

	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Flags:")
		flag.PrintDefaults()
	}

	flag.Parse()

	// Read again at every refused render, so this is only what somebody who looks for a missing sentence needs.
	checkedChartsFile := env.String(composition.CheckedChartsFileEnvvar, "")
	checked, unreadable := checkedcharts.FromFile(checkedChartsFile)
	log.Printf("charts whose own sentences are shown when they refuse values: %d entries", checked.Len())
	for _, e := range unreadable {
		log.Printf("an entry of the list of checked charts does not count: %v", e)
	}

	// #814: the stale-rule removal switch. Anything but off, report or on is refused here, before any
	// controller starts, so a typo can never be read as "on" (or silently as "off").
	rbacPrune, err := rbac.ParsePruneMode(env.String(composition.RBACPruneEnvvar, "off"))
	if err != nil {
		log.Printf("invalid %s: %v", composition.RBACPruneEnvvar, err)
		return 1
	}

	// Which Secrets a definition may name for its chart (chart values secretReferences.namespace and .server).
	if err := pullsecret.Configure(os.Getenv); err != nil {
		log.Print(err)
		return 1
	}

	go func() {
		log.Println(http.ListenAndServe("localhost:6060", nil))
	}()

	logLevel := slog.LevelInfo
	if *debug {
		logLevel = slog.LevelDebug
	}

	// Set BEFORE any exporter/handler is built: resource.Default() reads it once, for the metrics, trace, log and
	// audit resources.
	os.Setenv("OTEL_RESOURCE_ATTRIBUTES", resourceAttributes(os.Getenv("OTEL_RESOURCE_ATTRIBUTES"), serviceVersion,
		fmt.Sprintf("%s/%s/%s", *resourceGroup, *resourceVersion, *resourceName)))

	// Install the OTLP LoggerProvider BEFORE building the log handler so its otelslog bridge captures
	// it and log records export over OTLP (gated OTEL_LOGS_ENABLED). No app logger exists yet, so a
	// bootstrap error goes to the stdlib logger.
	logsShutdown, err := telemetry.SetupOTLPLogs(context.Background(), *otelLogsEnabled, *otelServiceName)
	if err != nil {
		log.Printf("cannot initialize OpenTelemetry logs: %v", err)
		return 1
	}

	// JSON logs on stderr in the OTel log model (RFC3339Nano "timestamp", SeverityText +
	// SeverityNumber, trace_id/span_id when a span is in context), compatible with logs-ingester, AND
	// — when OTEL_LOGS_ENABLED — teed to the OTLP pipeline. The shared handler lives in
	// unstructured-runtime (pkg/logging) so every composition controller is consistent.
	stderrHandler := logging.NewOTelHandler(logLevel, os.Stderr, *otelServiceName)
	stderrLog := slog.New(stderrHandler) // the audit export's own lines (#998): stderr, never the audit provider
	log := logging.NewLogrLogger(logr.FromSlogHandler(stderrHandler))

	// Announce the build stamp first: `kubectl logs` alone should answer "which commit is this
	// controller running", without needing an OTel pipeline or a metrics scrape (#105).
	log.Info("starting composition-dynamic-controller", "version", buildVersion, "commit", buildCommit)

	// The health server answers until the process ends, also while the exit below still sends records.
	healthCtx, stopHealth := context.WithCancel(context.Background())
	defer stopHealth()
	signals, release := signal.NotifyContext(context.Background(), []os.Signal{
		os.Interrupt,
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGKILL,
		syscall.SIGHUP,
		syscall.SIGQUIT,
	}...)
	defer release()
	ctx, cancel := context.WithCancel(signals)
	// The exit, whatever ends the process from here on. The signals below are added to it as they are set up. It
	// runs before release: a second signal must not end the process while records are being sent.
	exit := &auditrec.Exit{Limits: auditrec.DefaultExitLimits, Log: stderrLog, Gate: writegate.New(), Logs: logsShutdown}
	defer func() {
		cancel()
		exit.Run()
	}()

	// Parse the declarative status projections shipped from the CompositionDefinition.
	// An invalid value is non-fatal: status projection is simply disabled (baseline status
	// is unaffected).

	// Build the apiRef resolver when an apiRef is declared: the CDC exchanges its projected
	// ServiceAccount token for an authn JWT (authn.Client.Token) and uses it as the Bearer for
	// snowplow's /call endpoint, resolving the RESTAction's status into the ".api" projection
	// source. Absent apiRef → nil resolver (the ".api" source is simply unavailable).
	// One resolver factory for both modes: a dedicated controller's apiRef comes from its flags, a pool
	// member's from its ConfigMap, and both are resolved through the process's authn and snowplow.
	resolverFactory := func(name, ns string, extras map[string]any) composition.APIResolver {
		authnClient := authn.New(*authnURL, *saTokenPath)
		snowplowClient := snowplow.New(*snowplowURL, authnClient.Token).WithRejected(authnClient.Rejected)
		log.Info("apiRef status source enabled", "name", name, "namespace", ns, "snowplow", *snowplowURL)
		return composition.NewSnowplowAPIResolver(snowplowClient, snowplow.ApiRef{Name: name, Namespace: ns}, extras)
	}

	// Kubernetes configuration
	var cfg *rest.Config
	if len(*kubeconfig) > 0 {
		cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		cfg, err = builder.GetConfig()
	}
	if err != nil {
		log.Error(err, "Building kubeconfig.")
		return 1
	}
	// Errors on Secrets and ConfigMaps no longer include details, whichever client sent the request.
	secretstatus.Install(cfg)
	// No client made from cfg changes the cluster any more once the exit has begun or the Lease is lost.
	exit.Gate.Install(cfg)

	rec, err := eventrecorder.Create(ctx, cfg, "composition-dynamic-controller", nil)
	if err != nil {
		log.Error(err, "Creating event recorder.")
		return 1
	}
	pluralizer := pluralizer.New()

	var pig archive.Getter
	if len(*chart) > 0 {
		pig = archive.Static(*chart)
	} else {
		pig, err = archive.Dynamic(cfg, pluralizer)
		if err != nil {
			log.Error(err, "Creating chart url info getter.")
			return 1
		}
	}

	log.WithValues("debug", *debug).
		WithValues("resyncInterval", *resyncInterval).
		WithValues("group", *resourceGroup).
		WithValues("version", *resourceVersion).
		WithValues("resource", *resourceName).
		WithValues("namespace", *namespace).
		WithValues("workers", *workers).
		WithValues("minErrorRetryInterval", *minErrorRetryInterval).
		WithValues("maxErrorRetryInterval", *maxErrorRetryInterval).
		WithValues("maxErrorRetry", *maxErrorRetry).
		WithValues("metricsServerPort", *metricsServerPort).
		WithValues("healthProbePort", *healthProbePort).
		WithValues("safeReleaseName", *safeReleaseName).
		WithValues("rbacGrant", rbacgrant.ParseMode(*rbacGrant)).
		WithValues("saturationEnabled", *saturationEnabled).
		WithValues("cpuPressureThreshold", *cpuPressureThreshold).
		Info("Starting composition dynamic controller.")

	// #660: the ownership Lease's timings, from the chart's cdc.ownershipLease (the env ConfigMap). An
	// invalid set refuses to start, naming the three, before any controller is built: a pool would
	// otherwise fail each member in turn, and client-go only after the informer's first list.
	leaseTimings, err := ownership.TimingsFromEnv(os.LookupEnv)
	if err != nil {
		log.Error(err, "Invalid ownership lease timings.")
		return 1
	}
	log.Info("Ownership lease timings", "leaseDuration", leaseTimings.LeaseDuration.String(),
		"renewDeadline", leaseTimings.RenewDeadline.String(), "retryPeriod", leaseTimings.RetryPeriod.String())

	// Identify this controller to chart-inspector, which puts it in the User-Agent of the API requests it
	// makes for our renders (a measurement aid for the audit log).
	chartinspector.SetCallerIdentity(*deploymentName, serviceVersion)
	log.WithValues("deploymentName", *deploymentName).
		WithValues("otelEnabled", *otelEnabled).
		WithValues("otelServiceName", *otelServiceName).
		WithValues("otelExportInterval", *otelExportInterval).
		Info("[FLAG PARSE DEBUG] Telemetry configuration loaded from flags/env.")

	telemetryEnabled := *otelEnabled
	telemetryExportInterval := *otelExportInterval

	telemetryConfig := telemetry.Config{
		Enabled:        telemetryEnabled,
		TracingEnabled: *otelTracingEnabled,
		ServiceName:    *otelServiceName,
		ExportInterval: telemetryExportInterval,
		DeploymentName: *deploymentName,
		Version:        serviceVersion,
	}

	telemetryMetrics, telemetryShutdown, err := telemetry.Setup(context.Background(), log, telemetryConfig)
	if err != nil {
		log.Error(err, "Cannot initialize OpenTelemetry metrics")
		return 1
	}
	exit.RuntimeMetrics = telemetryShutdown

	// Distributed reconcile traces (gated OTEL_TRACING_ENABLED). Installs the W3C propagator
	// even when disabled so an inbound traceparent is honored; returns a no-op shutdown.
	tracingShutdown, err := telemetry.SetupTracing(context.Background(), log, telemetryConfig)
	if err != nil {
		log.Error(err, "Cannot initialize OpenTelemetry tracing")
		return 1
	}
	exit.Traces = tracingShutdown

	// Initialize CDC-specific metrics
	if exit.Metrics, err = metrics.InitMetrics(context.Background(), log, telemetryEnabled, *otelServiceName, telemetryExportInterval, *deploymentName); err != nil {
		log.Warn("Cannot initialize CDC metrics, continuing without metrics", "error", err)
	}
	metrics.DebugStatus()

	// Periodic metrics status logging for monitoring during stress tests
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				metrics.DebugStatus()
			}
		}
	}()

	mapper, err := dynamic.NewRESTMapper(cfg)
	if err != nil {
		log.Error(err, "Creating RESTMapper.")
		return 1
	}
	// Keep the RESTMapper's cached discovery fresh: watch CustomResourceDefinition events
	// and invalidate on any change, so newly-registered CRDs/versions (e.g. component CRDs
	// generated mid-rollout, or the `inst.crdExists` Pass-B gate) are visible without a
	// controller restart. Non-fatal: IsNamespaced still reactively resets on lookup miss.
	// The same watch's cache tells the health rollup which CRDs rest-dynamic-controller generated (#751).
	crdIndex, err := dynamic.StartCRDWatch(ctx, cfg, mapper, log)
	if err != nil {
		log.Error(err, "Starting CustomResourceDefinition watch for discovery invalidation; continuing without it.")
	}
	apiRecorder := event.NewAPIRecorder(rec)
	if apiRecorder == nil {
		log.Error(fmt.Errorf("creating API recorder"), "API recorder is nil, events will not be recorded.")
		return 1
	}

	// core-provider#423: one controller audit record per child each helm operation writes, as this
	// controller's ServiceAccount (the same one core-provider sets serviceAccountName from).
	// OTEL_AUDIT_LOGS_ENABLED gives the records their own OTLP provider, so they reach krateo_audit
	// without exporting the whole log stream (Diego, 2026-11-14).
	queueBytes := auditrec.AuditQueueBytes
	if *poolIndex != "" {
		queueBytes = auditrec.AuditPoolQueueBytes
	}
	auditLogs, auditExport, err := auditrec.NewAuditLoggerProvider(context.Background(), *otelAuditLogsEnabled, *otelServiceName, queueBytes, stderrLog)
	if err != nil {
		log.Error(err, "Creating the audit OTLP logger provider")
		return 1
	}
	exit.Audit = auditExport
	if auditrec.Actor(*saNamespace, *saName) == "" {
		log.Info("COMPOSITION_CONTROLLER_SA_NAME or _NAMESPACE is unset: audit records will name no actor and be marked incomplete")
	}

	gov, err := saturation.NewGovernor(*saturationEnabled, *cpuPressureThreshold, *workers, log)
	if err != nil {
		log.Error(err, "Invalid CPU-saturation configuration")
		return 1
	}

	metricsBindAddress := ""
	if ptr.Deref(metricsServerPort, 0) != 0 {
		metricsBindAddress = fmt.Sprintf(":%d", *metricsServerPort)
		log.Info("Metrics server enabled", "bindAddress", metricsBindAddress)
	} else {
		log.Info("Metrics server disabled")
	}

	// Pool step 4 (core-provider docs/design/cdc-pooling.md): what the process shares, and the
	// members it hosts. Today exactly one member, from this controller's flags.
	process := manager.Process{
		Config:                  cfg,
		Gate:                    exit.Gate,
		Log:                     log,
		ProviderName:            serviceName,
		Pluralizer:              pluralizer,
		PackageInfoGetter:       pig,
		EventRecorder:           *apiRecorder,
		Mapper:                  mapper,
		CRDs:                    crdIndex,
		ChartInspectorURL:       *urlChartInspector,
		SAName:                  *saName,
		SANamespace:             *saNamespace,
		SafeReleaseName:         *safeReleaseName,
		RBACGrantWait:           rbacgrant.ParseMode(*rbacGrant) == rbacgrant.ModeWait,
		RBACPrune:               rbacPrune,
		CheckedChartsFile:       checkedChartsFile,
		AuditLogs:               auditLogs,
		TelemetryMetrics:        telemetryMetrics,
		Governor:                gov,
		Namespace:               *namespace,
		ResyncInterval:          *resyncInterval,
		MinErrorRetryInterval:   *minErrorRetryInterval,
		MaxErrorRetryInterval:   *maxErrorRetryInterval,
		MaxErrorRetries:         *maxErrorRetry,
		GracefulShutdownTimeout: *gracefulShutdownTimeout,
		Workers:                 *workers,
		PodNamespace:            os.Getenv("POD_NAMESPACE"),
		PodName:                 os.Getenv("POD_NAME"),
		OwnershipTimings:        leaseTimings,
		MetricsBindAddress:      metricsBindAddress,
		WrittenBy:               writtenBy(),
		Image:                   env.String("COMPOSITION_CONTROLLER_IMAGE", ""),
	}
	if *poolIndex != "" {
		// The members share ONE governor, Shared, whose ceiling is the pool's total (#561). The
		// dedicated controller's governor above (nil with saturation off) is not used: unshared, an
		// idle member's worker would hold a slot another member needs, and every member's Run would
		// start a sampler of its own on it.
		poolGov, err := saturation.NewPoolGovernor(*saturationEnabled, *cpuPressureThreshold, *poolWorkers, log)
		if err != nil {
			log.Error(err, "Invalid pool configuration")
			return 1
		}
		process.Governor = poolGov
		return runPool(ctx, healthCtx, log, process, cfg, *poolIndex, resolverFactory, *healthProbePort)
	}
	// The dedicated member is read through the same parser a pool uses for each of its members, so
	// one configuration cannot be parsed two ways. Workers and resync stay the process's (its flags).
	member, err := manager.MemberFromConfig(map[string]string{
		manager.KeyGroup:              *resourceGroup,
		manager.KeyVersion:            *resourceVersion,
		manager.KeyResource:           *resourceName,
		manager.KeyLeaseName:          *leaseName,
		manager.KeyStatusDataTemplate: *statusDataTemplate,
		manager.KeyAPIRefName:         *apiRefName,
		manager.KeyAPIRefNamespace:    *apiRefNamespace,
		manager.KeyAPIRefExtras:       *apiRefExtras,
	}, resolverFactory, func(msg string, err error) { log.Info(msg, "error", err.Error()) })
	if err != nil {
		log.Error(err, "Reading the controller's configuration.")
		return 1
	}
	members := []manager.Member{member}
	if *leaseName != "" {
		log.Info("Ownership lease enabled", "lease", process.PodNamespace+"/"+*leaseName, "identity", process.PodName)
	} else {
		log.Info("Ownership lease disabled: COMPOSITION_CONTROLLER_LEASE_NAME is unset")
	}

	built, err := manager.Build(ctx, process, members)
	if err != nil {
		log.Error(err, "Creating controller.")
		return 1
	}

	return runController(ctx, healthCtx, log, process, built, *healthProbePort)
}

// resourceAttributes appends to existing (OTEL_RESOURCE_ATTRIBUTES as it was set) what every signal of this process
// says about it: the program's version, when it is known, and the composition type it manages.
func resourceAttributes(existing, version, gvr string) string {
	var attrs []string
	if existing != "" {
		attrs = append(attrs, existing)
	}
	if version != "" {
		attrs = append(attrs, "service.version="+version)
	}
	return strings.Join(append(attrs, "krateo.io/composition-gvr="+gvr), ",")
}

// runController runs the dedicated controller until it stops, and returns the process exit code. The health server
// outlives it, until healthCtx ends.
func runController(ctx, healthCtx context.Context, log logging.Logger, process manager.Process, built []manager.Built, healthProbePort int) int {
	// Probes start BEFORE Run, because Run begins by waiting for the informers' first list, and
	// that wait is exactly the window /readyz exists to report (#333). The process is ready only
	// when every member is. The server outlives the SIGTERM ctx so liveness keeps answering
	// through the graceful drain and the exit.
	if healthProbePort != 0 {
		addr, err := health.Serve(healthCtx, fmt.Sprintf(":%d", healthProbePort), manager.Readiness(built),
			func(err error) { log.Error(err, "Health probe server failed.") })
		if err != nil {
			log.Error(err, "Starting health probe server.")
			return 1
		}
		log.Info("Health probe server enabled", "bindAddress", addr.String(),
			"liveness", health.LivenessPath, "readiness", health.ReadinessPath)
	} else {
		log.Info("Health probe server disabled")
	}

	err := manager.Run(ctx, process, built)
	if ownership.Lost(err) {
		// Exiting restarts the container, which then waits for the Lease again.
		log.Error(err, "Lost the ownership lease; exiting so the restarted controller waits for it again.")
		return 1
	}
	if err != nil {
		log.Error(err, "Running controller.")
		return 1
	}
	return 0
}

// Kept in main.go, not a second file: the image builds `go build ./main.go` (Dockerfile), which
// compiles main.go alone (#370).
// runPool runs this process in pool mode (core-provider docs/design/cdc-pooling.md §5c): the members
// come from the membership index in the pod's namespace, not from this process's flags. It returns
// the process exit code.
func runPool(ctx, healthCtx context.Context, log logging.Logger, process manager.Process, cfg *rest.Config, index string,
	resolver manager.ResolverFactory, healthProbePort int) int {
	if process.PodNamespace == "" {
		log.Error(errors.New("POD_NAMESPACE is unset"), "Pool mode needs the pod's namespace: the index and the member configurations live there.")
		return 1
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Error(err, "Building the Kubernetes client for the pool.")
		return 1
	}
	pool := &manager.Pool{Process: process, Client: cs, Namespace: process.PodNamespace, Index: index, Resolver: resolver}
	if healthProbePort != 0 {
		addr, err := health.Serve(healthCtx, fmt.Sprintf(":%d", healthProbePort), pool,
			func(err error) { log.Error(err, "Health probe server failed.") })
		if err != nil {
			log.Error(err, "Starting health probe server.")
			return 1
		}
		log.Info("Health probe server enabled", "bindAddress", addr.String(), "liveness", health.LivenessPath, "readiness", health.ReadinessPath)
	}
	log.Info("Pool mode: running the members of the index", "index", process.PodNamespace+"/"+index)
	if err := pool.Run(ctx); err != nil {
		log.Error(err, "Running the pool.")
		return 1
	}
	return 0
}
