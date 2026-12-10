package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/hashicorp/consul/api"
	"go.universe.tf/netboot/dhcp4"
	"golang.org/x/sync/errgroup"

	"github.com/zinrai/fleet-dhcpd/internal/config"
	"github.com/zinrai/fleet-dhcpd/internal/dhcp"
	"github.com/zinrai/fleet-dhcpd/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

const dhcpListenAddr = "0.0.0.0:67"

func run() error {
	kvPrefix := flag.String("kv-prefix", "", "Consul KV prefix containing config and leases (required)")
	showVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	if *showVersion {
		printVersion()
		os.Exit(0)
	}

	if *kvPrefix == "" {
		return fmt.Errorf("-kv-prefix is required")
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	consulClient, err := api.NewClient(api.DefaultConfig())
	if err != nil {
		return fmt.Errorf("consul client: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loader := config.NewLoader(consulClient, *kvPrefix, log)
	holder, initialIndex, err := loader.LoadInitial(ctx)
	if err != nil {
		return fmt.Errorf("initial config load: %w", err)
	}

	cfg := holder.Get()
	log.Info("initial config loaded",
		"subnets", len(cfg.Subnets),
		"lease_time", cfg.LeaseTime.String(),
		"boot_url", cfg.BootURL,
	)

	consulStore := store.NewConsulStore(consulClient, *kvPrefix, log)
	handler := dhcp.NewHandler(consulStore, holder, log)

	// Every address, not one chosen by a flag: a DHCP request is broadcast,
	// to no address of the server's, so an address cannot select which
	// requests arrive. The configured subnets select which are answered.
	conn, err := dhcp4.NewConn(dhcpListenAddr)
	if err != nil {
		return fmt.Errorf("DHCP listen on %s: %w", dhcpListenAddr, err)
	}
	server := dhcp.NewServer(handler, conn, log)

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		return server.Serve(gctx)
	})

	g.Go(func() error {
		return loader.Watch(gctx, initialIndex)
	})

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case s := <-sig:
			log.Info("shutting down", "signal", s.String())
			cancel()
		case <-gctx.Done():
		}
	}()

	if err := g.Wait(); err != nil && err != context.Canceled {
		return err
	}
	return nil
}
