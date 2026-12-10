// health-monitor periodically checks a Cloud Foundry foundation through the
// BOSH Director (and optionally Ops Manager) and emails when it is unhealthy.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	configPath := flag.String("config", "config.json", "path to the JSON config file")
	once := flag.Bool("once", false, "run a single check and exit")
	dryRun := flag.Bool("dry-run", false, "print the email instead of sending it, and do not record it as sent")
	testEmail := flag.Bool("test-email", false, "send a test email with the configured SMTP settings and exit")
	flag.Parse()
	log.SetFlags(log.LstdFlags | log.LUTC)

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("FATAL %v", err)
	}

	if *testEmail {
		now := time.Now()
		body := fmt.Sprintf("This is a test message from the PCF Alerting tile health monitor for %s.\n", cfg.FoundationName)
		if err := SendMail(cfg.SMTP, BuildMessage(cfg.SMTP, SubjectPrefix(cfg)+"TEST - alert email test", body, now)); err != nil {
			log.Fatalf("FATAL %v", err)
		}
		log.Printf("test email sent to %v", cfg.SMTP.Recipients())
		return
	}

	boshClient, err := NewBOSHClient(cfg.BOSH)
	if err != nil {
		log.Fatalf("FATAL %v", err)
	}
	checker := &Checker{cfg: cfg, bosh: boshClient}
	if cfg.OpsMan.URL != "" {
		checker.opsman = NewOpsManClient(cfg.OpsMan)
	} else {
		log.Printf("Ops Manager is not configured: the Director tile's resurrector switch will not be checked (BOSH resurrection configs still are)")
	}

	state, err := LoadState(cfg.StateFile)
	if err != nil {
		log.Printf("WARN could not load state from %s, starting clean: %v", cfg.StateFile, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Printf("health monitor started: foundation=%q director=%s interval=%s cpu>%.0f%% mem>%.0f%% swap>%.0f%% disk>%.0f%% inodes>%.0f%% email=%v",
		cfg.FoundationName, cfg.BOSH.URL, cfg.CheckInterval(), cfg.CPUThresholdPercent, cfg.MemoryThresholdPercent,
		cfg.SwapThresholdPercent, cfg.DiskThresholdPercent, cfg.InodeThresholdPercent, cfg.EmailOn())

	for {
		runOnce(ctx, cfg, checker, state, *dryRun)
		if *once {
			return
		}
		select {
		case <-ctx.Done():
			log.Printf("shutting down")
			return
		case <-time.After(cfg.CheckInterval()):
		}
	}
}

func runOnce(ctx context.Context, cfg *Config, checker *Checker, state *State, dryRun bool) {
	// A pass must finish before the next one is due.
	passCtx, cancel := context.WithTimeout(ctx, max(cfg.CheckInterval(), 5*time.Minute))
	defer cancel()

	started := time.Now()
	res := checker.Run(passCtx)
	if ctx.Err() != nil {
		return // interrupted mid-pass; the partial result is meaningless
	}
	now := time.Now()
	n := state.Plan(cfg, res, now)
	log.Printf("check finished in %s: %d issue(s) detected, %d new, %d ongoing, %d resolved",
		now.Sub(started).Round(time.Millisecond), len(res.Issues), len(n.New), len(n.Active), len(n.Resolved))
	for _, i := range res.Issues {
		log.Printf("  issue: [%s] %s", i.Type, i.Summary)
	}
	for _, t := range n.Resolved {
		log.Printf("  resolved: [%s] %s", t.Issue.Type, t.Issue.Summary)
	}

	if n.ShouldSend() {
		subject, body := Subject(cfg, n), Body(cfg, n)
		if !cfg.EmailOn() {
			log.Printf("email alerts are disabled; not sending: %s", subject)
			if !dryRun {
				// Committed so the alert state advances as if it had been sent.
				state.Commit(n)
			}
		} else if dryRun {
			fmt.Fprintf(os.Stdout, "\n--- email (dry run) ---\nTo: %v\nSubject: %s\n\n%s--- end ---\n\n", cfg.SMTP.Recipients(), subject, body)
		} else if err := SendMail(cfg.SMTP, BuildMessage(cfg.SMTP, subject, body, now)); err != nil {
			// Not committed, so the same notification is retried next pass.
			log.Printf("ERROR sending alert email (will retry next check): %v", err)
		} else {
			log.Printf("alert email sent to %v: %s", cfg.SMTP.Recipients(), subject)
			state.Commit(n)
		}
	}
	if dryRun {
		return
	}
	if err := state.Save(cfg.StateFile); err != nil {
		log.Printf("ERROR saving state to %s: %v", cfg.StateFile, err)
	}
}
