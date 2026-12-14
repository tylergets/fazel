package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"fazel/internal/build"
	"fazel/internal/cache"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fazel:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || (args[0] != "build" && args[0] != "serve") {
		return fmt.Errorf("usage: fazel build [flags] //pkg:target ... | fazel serve [flags]")
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	var store cache.Store
	flags := flag.NewFlagSet(args[0], flag.ExitOnError)
	flags.StringVar(&store.Dir, "cache-dir", filepath.Join(dir, "fazel"), "cache directory")
	if args[0] == "serve" {
		listen := flags.String("listen", "127.0.0.1:8077", "cache server address")
		flags.Parse(args[1:])
		server := http.Server{Addr: *listen, Handler: store.Handler(), ReadHeaderTimeout: 5 * time.Second}
		return server.ListenAndServe()
	}
	flags.StringVar(&store.Remote, "remote-cache", "", "trusted Fazel cache URL")
	flags.BoolVar(&store.Upload, "remote-upload", false, "publish new cache entries")
	stats := flags.Bool("stats", false, "print JSON build statistics")
	flags.Parse(args[1:])
	if flags.NArg() == 0 {
		return fmt.Errorf("expected at least one target")
	}
	result, err := build.Run(flags.Args(), store)
	if err != nil {
		return err
	}
	if *stats {
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	return nil
}
