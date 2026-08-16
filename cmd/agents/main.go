package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/scan"
	"github.com/satoru-falkon/agents/internal/sched"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch os.Args[1] {
	case "scan":
		fs := flag.NewFlagSet("scan", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		group := fs.String("group", "regular", "schedule group to run")
		scope := fs.String("scope", "", "override scope: diff or full")
		only := fs.String("agent", "", "run a single agent by name")
		fs.Parse(os.Args[2:])
		dep := mustLoad(*dir)
		env, closeEnv, err := scan.BuildEnv(ctx, dep)
		if err != nil {
			fatal(err)
		}
		defer closeEnv()
		runID, err := scan.Run(ctx, env, *group, *scope, *only)
		if err != nil {
			fatal(fmt.Errorf("run #%d: %w", runID, err))
		}
		fmt.Printf("run #%d finished\n", runID)
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		fs.Parse(os.Args[2:])
		dep := mustLoad(*dir)
		env, closeEnv, err := scan.BuildEnv(ctx, dep)
		if err != nil {
			fatal(err)
		}
		defer closeEnv()
		fmt.Printf("agents serve: scheduler running (%d groups), Ctrl-C to stop\n", len(dep.Config.Schedules))
		if err := sched.New(env).Start(ctx); err != nil {
			fatal(err)
		}
	case "validate":
		fs := flag.NewFlagSet("validate", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		fs.Parse(os.Args[2:])
		mustLoad(*dir)
		fmt.Println("configuration valid")
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func mustLoad(dir string) *config.Deployment {
	if dir == "" {
		fatal(fmt.Errorf("--deployment is required"))
	}
	dep, err := config.Load(dir)
	if err != nil {
		fatal(err)
	}
	return dep
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: agents <scan|serve|validate|version> [flags]
  scan     --deployment <dir> [--group g] [--scope diff|full] [--agent name]
  serve    --deployment <dir>
  validate --deployment <dir>
  version`)
	os.Exit(2)
}
