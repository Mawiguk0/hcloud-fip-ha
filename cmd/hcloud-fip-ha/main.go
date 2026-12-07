// Command hcloud-fip-ha keeps a group of Hetzner Cloud Floating IPs on a healthy Kubernetes node.
//
// It runs as a DaemonSet on the nodes that may carry the IPs. See docs/design.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/Mawiguk0/hcloud-fip-ha/internal/agent"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/config"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/health"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/hetzner"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/kubeclient"
	"github.com/Mawiguk0/hcloud-fip-ha/internal/metrics"
)

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

func main() {
	cfg, err := config.Parse(os.Args[1:], os.Getenv, os.Stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return
	case err != nil:
		fmt.Fprintln(os.Stderr, "hcloud-fip-ha: invalid configuration:")
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	case cfg.ShowVersion:
		fmt.Println(version)
		return
	}

	logger := newLogger(cfg)
	slog.SetDefault(logger)
	klog.SetSlogLogger(logger.With("component", "client-go"))

	if err := run(cfg, logger); err != nil {
		logger.Error("hcloud-fip-ha failed", "error", err)
		os.Exit(1)
	}
}

func newLogger(cfg *config.Config) *slog.Logger {
	level := map[string]slog.Level{
		"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError,
	}[cfg.LogLevel]
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

func run(cfg *config.Config, logger *slog.Logger) error {
	logger.Info("starting hcloud-fip-ha", "version", version, "node", cfg.NodeName)
	met := metrics.New(version)

	selection := hetzner.Selection{LabelSelector: cfg.FloatingIPSelector, Names: cfg.FloatingIPs}
	hc, err := hetzner.New(hetzner.Options{
		TokenFile: cfg.TokenFile,
		Token:     cfg.Token,
		Endpoint:  cfg.HCloudEndpoint,
		Selection: selection,
		Version:   version,
		Observer:  met,
	})
	if err != nil {
		return err
	}

	checks := make([]health.Check, 0, len(cfg.HealthChecks))
	for _, spec := range cfg.HealthChecks {
		check, err := health.ParseCheck(spec, cfg.HostIP, health.HTTPOptions{ExpectedStatus: cfg.HealthHTTPStatus})
		if err != nil {
			return err
		}
		checks = append(checks, check)
	}
	if len(checks) == 0 {
		logger.Warn("no health check configured: the node counts as healthy as long as the agent runs")
	}

	kube, leaseKube, err := kubeClients(cfg)
	if err != nil {
		return err
	}

	ag, err := agent.New(agent.Config{
		Kube:                 kube,
		LeaseKube:            leaseKube,
		Hetzner:              hc,
		Selection:            selection,
		NodeName:             cfg.NodeName,
		LeaseName:            cfg.LeaseName,
		LeaseNamespace:       cfg.LeaseNamespace,
		LeaseDuration:        cfg.LeaseDuration,
		RenewDeadline:        cfg.RenewDeadline,
		RetryPeriod:          cfg.RetryPeriod,
		Checks:               checks,
		HealthInterval:       cfg.HealthInterval,
		HealthTimeout:        cfg.HealthTimeout,
		HealthUnhealthyAfter: cfg.HealthUnhealthyAfter,
		HealthHealthyAfter:   cfg.HealthHealthyAfter,
		ReconcileInterval:    cfg.ReconcileInterval,
		RetryMin:             250 * time.Millisecond,
		RetryMax:             10 * time.Second,
		RateLimitReserve:     cfg.RateLimitReserve,
		HandoverTimeout:      cfg.HandoverTimeout,
		ReleaseOnCordon:      cfg.ReleaseOnCordon,
		Logger:               logger,
		Metrics:              met,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	server := &http.Server{
		Addr:              cfg.ListenAddress,
		Handler:           newHandler(ag, met),
		ReadHeaderTimeout: 5 * time.Second,
	}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.ListenAndServe() }()

	agentDone := make(chan error, 1)
	go func() { agentDone <- ag.Run(ctx) }()

	select {
	case err := <-serverErr:
		// Without the HTTP server the kubelet would restart the pod anyway. Stop cleanly instead.
		stop()
		return errors.Join(fmt.Errorf("HTTP server: %w", err), <-agentDone)
	case err = <-agentDone:
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	return err
}

func newHandler(ag *agent.Agent, met *metrics.Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ag.Ready() {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(met.Registry, promhttp.HandlerOpts{}))
	return mux
}

// kubeClients returns one client for general use and one for the lease. The second has a request timeout, so a
// hanging request cannot outlive the lease; the first must not have one, because it would cut off the watch.
func kubeClients(cfg *config.Config) (general, lease kubernetes.Interface, err error) {
	var restCfg *rest.Config
	if cfg.Kubeconfig != "" {
		restCfg, err = clientcmd.BuildConfigFromFlags("", cfg.Kubeconfig)
	} else {
		restCfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, nil, fmt.Errorf("kubernetes client configuration: %w", err)
	}
	restCfg.UserAgent = "hcloud-fip-ha/" + version

	general, err = kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, nil, err
	}
	_ = kubeclient.LeaseConfig
	leaseCfg := rest.CopyConfig(restCfg)
	leaseCfg.Timeout = cfg.RenewDeadline / 2
	lease, err = kubernetes.NewForConfig(leaseCfg)
	if err != nil {
		return nil, nil, err
	}
	return general, lease, nil
}
