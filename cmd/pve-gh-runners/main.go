// Command pve-gh-runners runs ephemeral GitHub Actions runners as Proxmox LXC containers.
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

	"github.com/ephemeralrunners/pve-gh-runners/internal/config"
	"github.com/ephemeralrunners/pve-gh-runners/internal/github"
	"github.com/ephemeralrunners/pve-gh-runners/internal/orchestrator"
	"github.com/ephemeralrunners/pve-gh-runners/internal/proxmox"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", "/etc/pve-gh-runners/config.yaml", "path to config file")
	debug := flag.Bool("debug", false, "debug logging")
	check := flag.Bool("check", false, "validate config and connectivity, then exit")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	lvl := slog.LevelInfo
	if *debug {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	if err := run(*cfgPath, *check, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(cfgPath string, check bool, log *slog.Logger) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	pve, err := proxmox.New(proxmox.Options{
		URL: cfg.Proxmox.URL, TokenID: cfg.Proxmox.TokenID, TokenSecret: cfg.Proxmox.TokenSecret,
		InsecureTLS: cfg.Proxmox.InsecureTLS, CAFile: cfg.Proxmox.CAFile,
	})
	if err != nil {
		return err
	}
	gh, err := github.New(github.Options{
		APIURL: cfg.GitHub.APIURL, Org: cfg.GitHub.Org, Repo: cfg.GitHub.Repo, User: cfg.GitHub.User, Token: cfg.GitHub.Token,
		AppID: cfg.GitHub.AppID, InstallationID: cfg.GitHub.InstallationID, PrivateKeyFile: cfg.GitHub.PrivateKeyFile,
	})
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := preflight(ctx, cfg, pve, gh, log); err != nil {
		return err
	}
	if check {
		log.Info("configuration and connectivity OK")
		return nil
	}

	o := orchestrator.New(cfg, pve, gh, log)
	servers := []*http.Server{orchestrator.NewServer(cfg.RunnerListen, o.RunnerHandler())}
	if *cfg.StatusListen != "" {
		servers = append(servers, orchestrator.NewServer(*cfg.StatusListen, o.StatusHandler()))
	}
	if cfg.GitHub.WebhookSecret != "" {
		servers = append(servers, orchestrator.NewServer(cfg.WebhookListen, o.WebhookHandler()))
	}
	errc := make(chan error, len(servers))
	for _, s := range servers {
		log.Info("listening", "addr", s.Addr)
		go func() {
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- fmt.Errorf("listen %s: %w", s.Addr, err)
			}
		}()
	}

	done := make(chan struct{})
	go func() { o.Run(ctx); close(done) }()

	select {
	case <-ctx.Done():
	case err = <-errc:
		stop()
	}
	log.Info("shutting down; existing runner containers are left running and re-adopted on start")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
	<-done
	return err
}

// preflight checks credentials and that every profile's template exists.
func preflight(ctx context.Context, cfg *config.Config, pve *proxmox.Client, gh *github.Client, log *slog.Logger) error {
	guests, err := pve.ClusterGuests(ctx)
	if err != nil {
		return fmt.Errorf("proxmox: %w", err)
	}
	byID := map[int]proxmox.Resource{}
	for _, g := range guests {
		byID[g.VMID] = g
	}
	for _, p := range cfg.Profiles {
		g, ok := byID[p.Template]
		switch {
		case !ok:
			return fmt.Errorf("profile %q: template %d not found (or token lacks VM.Audit on it)", p.Name, p.Template)
		case g.Type != "lxc":
			return fmt.Errorf("profile %q: %d is not an LXC container", p.Name, p.Template)
		case g.Template != 1:
			return fmt.Errorf("profile %q: %d is not a template (run: pct template %d)", p.Name, p.Template, p.Template)
		case g.Node != p.Node:
			return fmt.Errorf("profile %q: template %d is on node %q, not %q", p.Name, p.Template, g.Node, p.Node)
		}
	}
	if *cfg.VerifySourceIP {
		v, err := pve.Version(ctx)
		if err != nil {
			return fmt.Errorf("proxmox: get version: %w", err)
		}
		var major, minor int
		fmt.Sscanf(v, "%d.%d", &major, &minor)
		switch {
		case major < 8 || (major == 8 && minor < 1):
			return fmt.Errorf("proxmox %s has no container interfaces API (needs 8.1+): set verify_source_ip: false", v)
		case major == 8 && minor < 3:
			log.Warn("on Proxmox < 8.3 the interfaces API only works when proxmox.url points at the node running the runner containers", "version", v)
		}
	}
	if err := gh.CheckAccess(ctx); err != nil {
		return fmt.Errorf("github: credentials check failed (check token permissions): %w", err)
	}
	if cfg.GitHub.PollAllRepos {
		repos, err := gh.ListRepos(ctx, cfg.GitHub.AllowPublicRepos)
		if err != nil {
			return fmt.Errorf("github: cannot list repositories to poll: %w", err)
		}
		log.Info("polling all repositories", "count", len(repos))
	}
	log.Info("preflight OK", "profiles", len(cfg.Profiles), "guests_visible", len(guests))
	return nil
}
