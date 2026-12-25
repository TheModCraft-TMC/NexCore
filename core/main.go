// nexcore is NexCore's control plane.
//
//	nexcore master   receive GitHub webhooks, build with Bun, sign and serve packages
//	nexcore replica  verify and serve signed packages (static + SSR via OpenResty)
//	nexcore keygen   print a release signing key pair
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	switch command {
	case "master", "serve":
		if err := serve(); err != nil {
			log.Fatalf("[master] %v", err)
		}
	case "builder":
		if err := builder(); err != nil {
			log.Fatalf("[builder] %v", err)
		}
	case "scaler":
		if err := scaler(); err != nil {
			log.Fatalf("[scaler] %v", err)
		}
	case "replica":
		if err := replica(); err != nil {
			log.Fatalf("[replica] %v", err)
		}
	case "keygen":
		private, public, err := GenerateKeys()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("# Master only (secret):\nRELEASE_SIGNING_KEY=%s\n\n# Every replica (public):\nRELEASE_PUBLIC_KEY=%s\n", private, public)
	case "pubkey":
		key, err := ParsePrivateKey(os.Getenv("RELEASE_SIGNING_KEY"))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("RELEASE_PUBLIC_KEY=%s\n", PublicKeyB64(key))
	default:
		fmt.Fprintf(os.Stderr, "usage: nexcore master|builder|scaler|replica|keygen|pubkey\n")
		os.Exit(2)
	}
}

func builder() error {
	cfg, err := LoadBuilderConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return NewBuildAgent(cfg).Run(ctx)
}

func scaler() error {
	cfg, err := LoadScalerConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return NewScaler(cfg).Run(ctx)
}

func replica() error {
	cfg, err := LoadReplicaConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("[replica] serving %s from %s", cfg.Target.Key(), cfg.MasterURL)
	return NewReplica(cfg).Run(ctx)
}

func serve() error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	deploys := NewHub("deploy", cfg.HistorySize)
	releases := NewHub("release", 0)
	store, err := OpenStore(filepath.Join(cfg.DataDir, "releases"), cfg.Retention)
	if err != nil {
		return err
	}

	var orchestrator *Orchestrator
	if len(cfg.Targets) > 0 {
		// Release packages can be large: allow up to 2 GiB per builder upload.
		orchestrator = NewOrchestrator(cfg, store, releases, NewDispatcher(cfg.BuilderToken, store, 2<<30))
		orchestrator.Start(ctx)
		keys := make([]string, 0, len(cfg.Targets))
		for key := range cfg.Targets {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		log.Printf("[master] releasing %v for %v via external builders", keys, cfg.Platforms)
		log.Printf("[master] replicas must pin RELEASE_PUBLIC_KEY=%s", PublicKeyB64(cfg.SigningKey))
	} else {
		log.Printf("[master] BUILD_TARGETS is empty: relaying deploy events only")
	}

	server := &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.Port),
		Handler:           NewServer(cfg, deploys, releases, store, orchestrator).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(shutdown)
	}()
	log.Printf("[master] listening on :%d (webhook: POST /webhooks/github)", cfg.Port)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
