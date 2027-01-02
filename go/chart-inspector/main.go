package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	_ "github.com/krateo-platformops/chart-inspector/docs"
	"github.com/krateo-platformops/chart-inspector/internal/checkedcharts"
	"github.com/krateo-platformops/chart-inspector/internal/discoverycache"
	"github.com/krateo-platformops/chart-inspector/internal/handlers"
	"github.com/krateo-platformops/chart-inspector/internal/handlers/health"
	getresources "github.com/krateo-platformops/chart-inspector/internal/handlers/resources/get"
	"github.com/krateo-platformops/chart-inspector/internal/kindlist"
	"github.com/krateo-platformops/chart-inspector/internal/telemetry"
	"github.com/krateo-platformops/chart-inspector/internal/tools/secretstatus"
	"github.com/krateo-platformops/chart-inspector/internal/useragent"
	"github.com/krateo-platformops/core-provider/pkg/pullsecret"
	"github.com/krateo-platformops/plumbing/env"
	"github.com/krateo-platformops/plumbing/helm/getter/cache"
	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	"github.com/krateo-platformops/plumbing/logger"
	plurals "github.com/krateo-platformops/unstructured-runtime/pkg/pluralizer"
	httpSwagger "github.com/swaggo/http-swagger"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var (
	serviceName = "chart-inspector"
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

// @title 		 Chart Inspector API
// @version         1.0
// @description   This is the API for the Chart Inspector service. It provides endpoints for inspecting Helm charts.
// @BasePath		/
func main() {
	debugOn := flag.Bool("debug", env.Bool("DEBUG", false), "dump verbose output")
	port := flag.Int("port", env.Int("PLUGIN_PORT", 8081), "port to listen on")
	kubeconfig := flag.String("kubeconfig", env.String("KUBECONFIG", ""),
		"absolute path to the kubeconfig file")
	krateoNamespace := env.String("KRATEO_NAMESPACE", "krateo-system")
	checkedChartsFile := env.String(checkedChartsFileEnv, "")

	flag.Parse()

	mux := http.NewServeMux()

	// Telemetry is gated and defaults to OFF: when disabled, Setup registers
	// nothing and the behaviour below is byte-identical to a build without it.
	telCtx := context.Background()
	telCfg := telemetry.ConfigFromEnv()
	tel, err := telemetry.Setup(telCtx, telCfg)
	if err != nil {
		// Fall back to the no-op provider; never fail startup on telemetry.
		logger.New(serviceName, *debugOn).Error("setting up telemetry", slog.Any("error", err))
		tel = &telemetry.Provider{}
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tel.Shutdown(shutCtx)
	}()

	// Build the request logger. Default-off path is the unchanged plumbing
	// logger (byte-identical, incl. the debug env dump). When tracing is on,
	// wrap the same JSON handler to enrich records with trace_id/span_id so
	// OTel-JSON logs correlate with spans.
	log := logger.New(serviceName, *debugOn)
	if tel.TracingEnabled() {
		log = slog.New(tel.WithTraceCorrelation(logger.NewHandler(*debugOn, os.Stderr))).
			With(slog.String("service", serviceName))
	}

	// Announce the build stamp first: `kubectl logs` alone should answer "which commit is this pod
	// running", without needing an OTel pipeline or a metrics scrape (#105).
	log.Info("starting chart-inspector",
		slog.String("version", buildVersion), slog.String("commit", buildCommit))

	go func() {
		if err := http.ListenAndServe("localhost:6060", nil); err != nil {
			log.Error("pprof server stopped", slog.Any("error", err))
		}
	}()

	// Which Secrets a definition may name for its chart (chart values secretReferences.namespace and .server).
	if err := pullsecret.Configure(os.Getenv); err != nil {
		log.Error("invalid setting for Secret references", slog.Any("error", err))
		os.Exit(1)
	}

	// Which kinds the chart's role names (chart value chartInspector.kinds).
	kinds, err := kindlist.FromEnv(os.Getenv)
	if err != nil {
		log.Error("invalid setting for the kinds chart-inspector may read", slog.Any("error", err))
		os.Exit(1)
	}
	if kinds != nil {
		log.Info("kinds chart-inspector may read", slog.Bool("on", kinds.On()), slog.Int("listed", kinds.Len()))
	}

	// Kubernetes configuration
	var cfg *rest.Config
	if len(*kubeconfig) > 0 {
		cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		log.Error("Building kubeconfig.", "error", err)
		os.Exit(1)
	}
	// Errors on Secrets and ConfigMaps no longer include details, whichever client sent the request.
	secretstatus.Install(cfg)

	cfg.QPS = -1 // rely on k8s api server rate limiting

	// Everything built from this config is process-lifetime work: the shared discovery client and
	// RESTMapper helm reuses across renders, and the CRD informer. Their reads follow a CRD event or a
	// stale-mapping retry, not the composition being rendered, so they are labelled "(shared)" and
	// each render builds its own labelled copy (handlers/resources/get). See internal/useragent.
	cfg.UserAgent = useragent.Shared(buildVersion)

	crdAlso, err := setupDiscoveryCache(cfg, log)
	if err != nil {
		log.Error("Installing the discovery cache.", "error", err)
		os.Exit(1)
	}

	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		log.Error("Creating dynamic client.", "error", err)
		os.Exit(1)
	}

	pluralizer := plurals.New()

	// Initialize Helm client with global cache and CRD informer
	helmClient, err := helmv3.NewClient(cfg, helmClientOptions(cfg, log, crdAlso)...)
	if err != nil {
		log.Error("Creating helm client.", "error", err)
		os.Exit(1)
	}

	// Read again at every refused render, so this is only what somebody who looks for a missing sentence needs.
	checked, unreadable := checkedcharts.FromFile(checkedChartsFile)
	log.Info("charts whose own sentences are shown when they refuse values", slog.Int("entries", checked.Len()))
	for _, e := range unreadable {
		log.Warn("an entry of the list of checked charts does not count", slog.Any("error", e))
	}

	opts := handlers.HandlerOptions{
		Log:               log,
		DynamicClient:     dyn,
		KrateoNamespace:   krateoNamespace,
		RestConfig:        cfg,
		Plurarizer:        pluralizer,
		HelmClient:        helmClient,
		Version:           buildVersion,
		CheckedChartsFile: checkedChartsFile,
		Kinds:             kinds,
		DynamicFor: func(c *rest.Config) (dynamic.Interface, error) {
			return dynamic.NewForConfig(c)
		},
	}

	healthy := int32(0)

	// Health probes are registered unwrapped (otelhttp/metrics filter them
	// anyway). The /resources inspection — the cdc's chart-inspection
	// dependency and the heavy endpoint — is instrumented so its server span
	// parents off the cdc's inbound traceparent, completing the
	// cdc -> chart-inspector trace chain.
	mux.Handle("/healthz", health.Live())
	mux.Handle("/readyz", health.Ready(&healthy))
	mux.Handle("/resources", tel.Instrument("/resources", getresources.GetResources(opts)))
	mux.Handle("/swagger/", httpSwagger.WrapHandler)

	server := &http.Server{
		Addr: fmt.Sprintf(":%d", *port),
		// Every response carries the build version, which the cdc keys its derived-RBAC cache on (#697).
		Handler:     handlers.WithVersionHeader(buildVersion, mux),
		ReadTimeout: 10 * time.Second,
		// Rendering a large umbrella (e.g. the installer) is a helm dry-run install plus a Pass-B
		// `lookup` sweep over the whole cluster; on a fully-deployed cluster that response takes ~1 min
		// to produce and write. At 50s the server closed the connection mid-write ("write ... i/o
		// timeout"), and the cdc saw EOF -> the version upgrade wedged (D9, 2026-07-08). 300s gives
		// headroom for large clusters. (The cdc's client read timeout is raised to match.)
		WriteTimeout: 300 * time.Second,
		IdleTimeout:  30 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), []os.Signal{
		os.Interrupt,
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGKILL,
		syscall.SIGHUP,
		syscall.SIGQUIT,
	}...)
	defer stop()

	go func() {
		atomic.StoreInt32(&healthy, 1)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("could not listen", slog.String("addr", server.Addr), slog.Any("error", err))
			os.Exit(1)
		}
	}()

	// Listen for the interrupt signal.
	log.Info("server is ready to handle requests", slog.Any("port", *port))
	<-ctx.Done()

	// Restore default behavior on the interrupt signal and notify user of shutdown.
	stop()
	log.Info("server is shutting down gracefully, press Ctrl+C again to force")
	atomic.StoreInt32(&healthy, 0)

	// Clean up helm client resources
	if helmClient != nil {
		if err := helmClient.Close(); err != nil {
			log.Error("closing helm client", "error", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout())
	defer cancel()

	server.SetKeepAlivesEnabled(false)
	if err := server.Shutdown(ctx); err != nil {
		log.Error("server forced to shutdown", slog.Any("error", err))
		os.Exit(1)
	}

	log.Info("server gracefully stopped")
}

// setupDiscoveryCache (#534) installs the discovery cache on cfg, BEFORE any client is built from it
// (every per-render rest.CopyConfig of cfg inherits it), and returns the caches the CRD informer must
// reset: the cache itself, or nothing when DISCOVERY_CACHE_TTL is 0.
func setupDiscoveryCache(cfg *rest.Config, log *slog.Logger) ([]interface{ Reset() }, error) {
	ttl := env.Duration(discoveryCacheTTLEnv, discoverycache.DefaultTTL)
	if ttl == 0 {
		return nil, nil
	}
	dcache := discoverycache.New(ttl, discoverycache.DefaultMaxEntries, telemetry.NewDiscoveryCacheObserver(log))
	if err := dcache.Install(cfg); err != nil {
		return nil, err
	}
	return []interface{ Reset() }{dcache}, nil
}

// helmClientOptions is how main builds its helm client: a global cache and the CRD informer, which
// resets helm's RESTMapper and then each of crdAlso on a CRD add, spec change, delete or served-state
// change (plumbing v1.117.0).
func helmClientOptions(cfg *rest.Config, log *slog.Logger, crdAlso []interface{ Reset() }) []helmv3.ClientOption {
	return []helmv3.ClientOption{
		helmv3.WithLogger(func(format string, v ...interface{}) {
			log.Debug(checkedcharts.HelmLine(format, v...))
		}),
		helmv3.WithCache(
			cache.WithCleanupInterval(5*time.Minute),
			cache.WithTTL(1*time.Hour),
		),
		helmv3.WithCRDInformer(cfg, 30*time.Minute, crdAlso...),
	}
}

// discoveryCacheTTLEnv bounds how stale cached API discovery can be for changes no CRD event
// announces (#534). Clamped to [10s, 1h]; "0" disables the cache.
const discoveryCacheTTLEnv = "DISCOVERY_CACHE_TTL"

// shutdownTimeoutEnv names the drain deadline the chart derives from the pod's termination budget
// (#582): terminationGracePeriodSeconds minus the preStop sleep minus 5 s, so Shutdown gives up
// before the kubelet's SIGKILL rather than being cut by it. A CONTRACT with the chart
// (templates/chart-inspector/deployment.yaml); each side pins the literal in a test.
const shutdownTimeoutEnv = "SHUTDOWN_TIMEOUT"

// checkedChartsFileEnv names the mounted list of charts whose own `fail` sentences may be shown
// (internal/checkedcharts). A CONTRACT with the chart; each side pins the literal in a test.
const checkedChartsFileEnv = "CHECKED_CHARTS_FILE"

// shutdownTimeout is how long Shutdown waits for in-flight renders. 30 s when the chart does not
// set it (an older chart), which is what this process always used.
func shutdownTimeout() time.Duration {
	return env.Duration(shutdownTimeoutEnv, 30*time.Second)
}
