// Command tagnudge sweeps image tags and nudges opted-in HelmReleases.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/postmaxin/tagnudge/internal/controller"
	"github.com/postmaxin/tagnudge/internal/health"
	"github.com/postmaxin/tagnudge/internal/inventory"
	"github.com/postmaxin/tagnudge/internal/metrics"
	"github.com/postmaxin/tagnudge/internal/nudge"
	"github.com/postmaxin/tagnudge/internal/registry"
	"github.com/postmaxin/tagnudge/internal/sweep"
)

func main() {
	var (
		resolveTO  = flag.Duration("resolve-timeout", 30*time.Second, "time limit for each image tag lookup")
		interval   = flag.Duration("interval", 5*time.Minute, "time between sweeps")
		listen     = flag.String("listen", ":8080", "address for /metrics, /healthz and /readyz")
		hrVersion  = flag.String("helmrelease-version", "v2", "HelmRelease API version in helm.toolkit.fluxcd.io")
		dryRun     = flag.Bool("dry-run", false, "server-side dry-run the nudges instead of applying them")
		kubeconfig = flag.String("kubeconfig", "", "kubeconfig path; empty means in-cluster")
	)
	newResolver := resolverFlags(flag.CommandLine)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if *resolveTO <= 0 {
		log.Error("--resolve-timeout must be positive", "timeout", resolveTO.String())
		os.Exit(2)
	}
	if *interval <= 0 {
		log.Error("--interval must be positive", "interval", interval.String())
		os.Exit(2)
	}

	cfg, err := restConfig(*kubeconfig)
	if err != nil {
		log.Error("kubernetes config", "err", err)
		os.Exit(1)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Error("kubernetes client", "err", err)
		os.Exit(1)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		log.Error("dynamic client", "err", err)
		os.Exit(1)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	gvr := nudge.HelmReleaseGVR
	gvr.Version = *hrVersion

	ctrl := &controller.Controller{
		Sweeper: &sweep.Sweeper{
			Lister:         &inventory.Kube{Client: kube},
			Resolver:       newResolver(),
			ResolveTimeout: *resolveTO,
		},
		Metrics:     metrics.New(reg),
		Releases:    &nudge.Client{Dynamic: dyn, GVR: gvr, DryRun: *dryRun},
		Log:         log,
		NudgeResult: controller.NewNudgeResult(reg),
		Changes:     controller.NewChanges(reg),
		DryRun:      *dryRun,
	}
	tracker := &health.Tracker{MaxAge: 3 * *interval}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{Addr: *listen, Handler: health.Handler(tracker, reg), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
	serverFailed := make(chan struct{})
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server", "err", err)
			close(serverFailed)
			stop()
		}
	}()

	log.Info("starting", "interval", interval.String(), "mirror", flag.Lookup("mirror").Value.String(), "dryRun", *dryRun)
	pass := func() {
		// A pass must end before the next one is due, so a registry or API
		// server that stops answering cannot stall sweeps forever.
		passCtx, cancel := context.WithTimeout(ctx, *interval)
		defer cancel()
		if err := ctrl.Run(passCtx); err != nil {
			if ctx.Err() == nil {
				log.Error("pass failed", "err", err)
			}
			return
		}
		tracker.Success()
	}
	pass()
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-ticker.C:
			pass()
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	select {
	case <-serverFailed:
		os.Exit(1) // let the supervisor restart us
	default:
	}
}

// resolverFlags registers the registry flags on fs. Call the result after fs
// is parsed.
func resolverFlags(fs *flag.FlagSet) func() *registry.Remote {
	insecure := fs.String("insecure-registries", "", "comma-separated registry hosts to contact over plain HTTP")
	mirror := fs.String("mirror", "", "registry serving other registries as <mirror>/<upstream-host>/<path>; empty means each image's own registry")
	mirrored := fs.String("mirrored-registries", "docker.io,ghcr.io,quay.io,registry.k8s.io,nvcr.io", "upstream registry hosts looked up through --mirror")
	return func() *registry.Remote {
		return &registry.Remote{Insecure: hostSet(*insecure), Mirror: *mirror, Mirrored: hostSet(*mirrored)}
	}
}

// hostSet splits a comma-separated list of registry hosts.
func hostSet(list string) map[string]bool {
	hosts := map[string]bool{}
	for _, h := range strings.Split(list, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts[h] = true
		}
	}
	return hosts
}

func restConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}
