package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"fazel/internal/build"
	"fazel/internal/cache"
)

type options struct {
	quiet, verbose, noProgress, showProgress, stats bool
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fazel:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: fazel {build|run|test|serve|gc} [flags] [targets]")
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	var store cache.Store
	var cli options
	flags := flag.NewFlagSet(args[0], flag.ExitOnError)
	flags.StringVar(&store.Dir, "cache-dir", filepath.Join(dir, "fazel"), "cache directory")
	cli.progressFlags(flags)
	flags.Var(flags.Lookup("quiet").Value, "q", "hide progress and summaries")
	flags.Var(flags.Lookup("verbose").Value, "v", "log actions and timings")
	if args[0] == "gc" {
		age := flags.Duration("older-than", 0, "minimum age of unused execution trees")
		flags.Parse(args[1:])
		if *age < 0 || flags.NArg() != 0 {
			return fmt.Errorf("usage: fazel gc [--older-than=24h]")
		}
		p := cli.progress("Removing unused execution trees")
		n, err := store.Collect(time.Now().Add(-*age))
		p.stop()
		if err == nil && !cli.quiet {
			fmt.Printf("Removed %d execution %s\n", n, plural(n, "tree"))
		}
		return err
	}
	if args[0] == "serve" {
		listen := flags.String("listen", "127.0.0.1:8077", "cache server address")
		flags.Parse(args[1:])
		server := http.Server{Addr: *listen, Handler: store.Handler(), ReadHeaderTimeout: 5 * time.Second}
		return server.ListenAndServe()
	}
	flags.StringVar(&store.Remote, "remote-cache", "", "trusted Fazel cache URL")
	flags.BoolVar(&store.Upload, "remote-upload", false, "publish new cache entries")
	flags.BoolVar(&cli.stats, "stats", false, "print JSON build statistics")
	opts := build.Options{Command: args[0]}
	switch opts.Command {
	case "build", "run", "test":
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
	flags.StringVar(&opts.Strategy, "spawn_strategy", "local", "execution tree: local or isolated")
	flags.StringVar(&opts.ShellExecutable, "shell_executable", "", "absolute shell path for genrule and run_shell")
	flags.BoolVar(&opts.DisableDownloads, "repository_disable_download", false, "use only local repository downloads")
	flags.StringVar(&opts.Cleanup, "cleanup", "deferred", "local execution tree cleanup: deferred or immediate")
	flags.IntVar(&opts.Jobs, "jobs", runtime.GOMAXPROCS(0), "maximum concurrent actions")
	flags.IntVar(&opts.Jobs, "j", runtime.GOMAXPROCS(0), "maximum concurrent actions")
	flags.StringVar(&opts.Mode, "compilation_mode", "fastbuild", "fastbuild, opt or dbg")
	flags.StringVar(&opts.Mode, "c", "fastbuild", "fastbuild, opt or dbg")
	flags.Func("features", "Request or disable a toolchain `FEATURE` (repeatable)", opts.AddFeature)
	flags.Func("cxxopt", "Pass an `OPTION` to C++ compilations (repeatable)", func(value string) error {
		opts.Cxxopts = append(opts.Cxxopts, value)
		return nil
	})
	flags.Parse(args[1:])
	if flags.NArg() == 0 {
		return fmt.Errorf("expected at least one target")
	}
	targets := flags.Args()
	if opts.Command == "run" {
		opts.Args = targets[1:]
		if len(opts.Args) > 0 && opts.Args[0] == "--" {
			opts.Args = opts.Args[1:]
		}
		targets = targets[:1]
	}
	p := cli.progress("Resolving targets")
	if p != nil {
		opts.Progress = p
	}
	result, err := build.Run(targets, store, opts)
	p.stop()
	if err != nil {
		return err
	}
	if p != nil {
		p.summary(opts.Command, result)
	}
	if cli.stats {
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	return nil
}
