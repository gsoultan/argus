package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/gsoultan/argus/internal/control"
)

// runServicesPlan prints, for each organization, which services the upgrade
// switches on and why. It opens the database without migrating it, so it can
// be run with the new binary before the upgrade, and changes nothing.
func runServicesPlan(configPath string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	store, err := control.OpenWithoutMigrating(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	plans, err := store.PlanServices(control.PlatformContext(ctx))
	if err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	printServicesPlan(os.Stdout, plans)
	return nil
}

func printServicesPlan(w io.Writer, plans []control.ServicePlan) {
	fmt.Fprintln(w, "Assets stays on for every organization. Services each organization keeps:")
	for _, p := range plans {
		fmt.Fprintf(w, "\n%s (%s)", p.Tenant.Name, p.Tenant.Slug)
		if p.Done {
			fmt.Fprint(w, "  already upgraded: nothing changes")
		}
		fmt.Fprintln(w)
		if p.Err != "" {
			fmt.Fprintf(w, "  could not check what is in use (%s): every service will be on\n", p.Err)
		}
		if len(p.On) == 0 {
			fmt.Fprintln(w, "  Assets only")
			continue
		}
		for _, svc := range p.On {
			fmt.Fprintf(w, "  %-15s %s\n", svc.Title(), strings.TrimSpace(p.Reasons[svc]))
		}
	}
}
