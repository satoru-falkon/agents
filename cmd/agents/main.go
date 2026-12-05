package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/dash"
	"github.com/satoru-falkon/agents/internal/scan"
	"github.com/satoru-falkon/agents/internal/sched"
	"github.com/satoru-falkon/agents/internal/store"
	"github.com/satoru-falkon/agents/internal/work"
	"golang.org/x/term"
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

		// Once the first Ctrl-C/SIGTERM cancels ctx and graceful shutdown
		// starts below, release the signal notification registered by
		// NotifyContext so a second Ctrl-C hits the default Go runtime
		// behavior (immediate exit) instead of being captured again and
		// swallowed while shutdown is still in progress.
		go func() {
			<-ctx.Done()
			stop()
		}()

		env, closeEnv, err := scan.BuildEnv(ctx, dep)
		if err != nil {
			fatal(err)
		}
		defer closeEnv()

		sc := sched.New(env)
		srv, err := dash.New(env.Store, dep, sc)
		if err != nil {
			fatal(err)
		}

		// gctx is shared by both goroutines so a failure in either one
		// cancels the other: without this, if e.g. the dashboard fails to
		// bind its port, the scheduler goroutine keeps running against
		// the original (never-canceled) ctx and wg.Wait below blocks
		// forever, leaving the process silently degraded (scheduler up,
		// dashboard down) instead of exiting with the error that caused it.
		gctx, gcancel := context.WithCancel(ctx)
		defer gcancel()

		var wg sync.WaitGroup
		errCh := make(chan error, 3)

		var workInterval time.Duration
		if dep.Config.WorkEnabled() {
			wc := dep.Config.Work()
			if err := env.GH.EnsureLabels(gctx, workLabels(wc)); err != nil {
				fmt.Fprintf(os.Stderr, "work labels: %v (continuing)\n", err)
			}
			worker, err := work.New(env)
			if err != nil {
				fatal(err)
			}
			workInterval = time.Duration(wc.PollMinutes) * time.Minute
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer gcancel()
				if err := worker.Loop(gctx, workInterval); err != nil && gctx.Err() == nil {
					errCh <- fmt.Errorf("work: %w", err)
				}
			}()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer gcancel()
			if err := sc.Start(gctx); err != nil {
				errCh <- fmt.Errorf("scheduler: %w", err)
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer gcancel()
			if err := srv.ListenAndServe(gctx); err != nil {
				errCh <- fmt.Errorf("dashboard: %w", err)
			}
		}()

		fmt.Printf("agents serve: %d scan group(s), work mode %v, dashboard on http://%s:%d, Ctrl-C to stop\n",
			len(dep.Config.Schedules), dep.Config.WorkEnabled(), dep.Config.Dashboard.Host, dep.Config.Dashboard.Port)

		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				fatal(err)
			}
		}
	case "work":
		fs := flag.NewFlagSet("work", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		once := fs.Bool("once", false, "process at most one queued issue and exit")
		issueNumber := fs.Int("issue", 0, "process exactly this issue number and exit")
		fresh := fs.Bool("fresh", false, "with --issue: discard the stored job checkpoint and start over")
		from := fs.String("from", "", "with --issue: resume at this state (queued|planning|reviewing_plan|implementing|validating|reviewing_change|publishing)")
		var validate stringList
		fs.Var(&validate, "validate", "override the deployment validation command for this run (repeatable)")
		fs.Parse(os.Args[2:])
		dep := mustLoad(*dir)
		if !dep.Config.WorkEnabled() {
			fatal(fmt.Errorf("work mode is not enabled in %s/config.json", *dir))
		}
		env, closeEnv, err := scan.BuildEnv(ctx, dep)
		if err != nil {
			fatal(err)
		}
		defer closeEnv()
		wc := dep.Config.Work()
		if err := env.GH.EnsureLabels(ctx, workLabels(wc)); err != nil {
			fmt.Fprintf(os.Stderr, "work labels: %v (continuing)\n", err)
		}
		worker, err := work.New(env)
		if err != nil {
			fatal(err)
		}
		if len(validate) > 0 {
			worker.SetValidationCommands(validate)
		}
		if *issueNumber > 0 {
			if *fresh {
				if err := env.Store.ResetJob(*issueNumber); err != nil {
					fatal(err)
				}
			}
			if *from != "" {
				if err := env.Store.SetJobState(*issueNumber, *from); err != nil {
					fatal(err)
				}
			}
			if err := worker.ProcessIssue(ctx, *issueNumber); err != nil {
				fatal(err)
			}
			fmt.Printf("issue #%d finished\n", *issueNumber)
			return
		}
		if *once {
			issue, err := worker.RunOnce(ctx)
			if err != nil {
				fatal(err)
			}
			if issue == nil {
				fmt.Println("queue empty")
			} else {
				fmt.Printf("issue #%d finished\n", issue.Number)
			}
			return
		}
		if err := worker.Loop(ctx, time.Duration(wc.PollMinutes)*time.Minute); err != nil && ctx.Err() == nil {
			fatal(err)
		}
	case "validate":
		fs := flag.NewFlagSet("validate", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		fs.Parse(os.Args[2:])
		mustLoad(*dir)
		fmt.Println("configuration valid")
	case "admin":
		if len(os.Args) < 3 || os.Args[2] != "create" {
			usage()
		}
		// Extract positional username before flag parsing (supports both orders)
		// Skip flag values while looking for a positional argument
		args := os.Args[3:]
		var username string
		var flagArgs []string
		skipNext := false
		for i, arg := range args {
			if skipNext {
				skipNext = false
				continue
			}
			if strings.HasPrefix(arg, "-") {
				// It's a flag; check if it takes a value
				if !strings.Contains(arg, "=") {
					// Flag value is the next argument
					skipNext = true
				}
			} else if username == "" {
				// First non-flag, non-flag-value arg is the username
				username = arg
				// Build flagArgs without this username
				flagArgs = append(args[:i], args[i+1:]...)
				break
			}
		}
		if flagArgs == nil {
			// No positional arg found, all are flags
			flagArgs = args
		}
		if username == "" {
			fatal(fmt.Errorf("admin create requires a username argument"))
		}
		fs := flag.NewFlagSet("admin create", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		fs.Parse(flagArgs)
		if *dir == "" {
			fatal(fmt.Errorf("--deployment is required"))
		}
		// Get password from env or prompt
		pw := os.Getenv("AGENTS_ADMIN_PASSWORD")
		if pw == "" {
			// Prompt if stdin is a terminal
			if !term.IsTerminal(int(os.Stdin.Fd())) {
				fatal(fmt.Errorf("AGENTS_ADMIN_PASSWORD not set and stdin is not a terminal"))
			}
			fmt.Print("Password: ")
			pwBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
			if err != nil {
				fatal(err)
			}
			fmt.Println() // newline after password prompt
			pw = string(pwBytes)
		}
		// Hash password (includes 12-char validation)
		pwHash, err := dash.HashPassword(pw)
		if err != nil {
			fatal(err)
		}
		// Open store
		st, err := store.Open(filepath.Join(*dir, "var", "agents.sqlite"))
		if err != nil {
			fatal(err)
		}
		defer st.Close()
		// Create admin
		if err := st.CreateAdmin(username, pwHash); err != nil {
			fatal(err)
		}
		fmt.Printf("administrator %q created\n", username)
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func workLabels(wc *config.WorkConfig) []string {
	labels := []string{wc.QueueLabel, wc.InProgressLabel, wc.NeedsInfoLabel, wc.BlockedLabel}
	if r := wc.Retrospective; r != nil && r.Enabled {
		labels = append(labels, r.Label)
	}
	return labels
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ", ") }

func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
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
	fmt.Fprintln(os.Stderr, `usage: agents <scan|work|serve|validate|admin|version> [flags]
  scan     --deployment <dir> [--group g] [--scope diff|full] [--agent name]
  work     --deployment <dir> [--once] [--issue N [--fresh|--from state]] [--validate cmd]
  serve    --deployment <dir>
  validate --deployment <dir>
  admin    create <username> --deployment <dir>
  version`)
	os.Exit(2)
}
