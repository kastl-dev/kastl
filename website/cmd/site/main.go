// Command site builds, checks and serves the kastl website.
//
//	site build [flags]   render site/ and the kastl docs into build/site, check its links
//	site serve [flags]   serve it; rebuilds on reload when a source file changed
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/kastl-dev/kastl/website/internal/site"
)

func main() {
	log.SetFlags(log.Ltime)
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]

	cfg := site.DefaultConfig()
	flags := flag.NewFlagSet(cmd, flag.ExitOnError)
	flags.StringVar(&cfg.SrcDir, "src", cfg.SrcDir, "source directory (templates/, static/)")
	flags.StringVar(&cfg.RepoDir, "repo", cfg.RepoDir, "root of the kastl checkout (docs, logos, release signers)")
	flags.StringVar(&cfg.OutDir, "out", cfg.OutDir, "output directory, replaced by every build")
	flags.StringVar(&cfg.BaseURL, "base-url", cfg.BaseURL, "public origin of the website")

	var err error
	switch cmd {
	case "build":
		_ = flags.Parse(args) // ExitOnError: exits itself
		err = build(cfg)
	case "serve":
		addr := flags.String("addr", "127.0.0.1:8080", "listen address")
		_ = flags.Parse(args) // ExitOnError: exits itself
		log.Printf("serving %s on http://%s/ (rebuilt on reload when a source changed)", cfg.OutDir, *addr)
		err = http.ListenAndServe(*addr, site.Handler(cfg, true))
	default:
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func build(cfg site.Config) error {
	err := site.Build(cfg)
	if err != nil {
		return err
	}
	err = site.Check(cfg.OutDir)
	if err != nil {
		return err
	}
	log.Printf("built %s", cfg.OutDir)
	return nil
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: site build|serve [flags]  (site <command> -h lists the flags)")
	os.Exit(2)
}
