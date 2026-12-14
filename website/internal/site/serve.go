package site

import (
	"fmt"
	"hash/fnv"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// Handler serves the website built into cfg.OutDir like GitHub Pages does (directory index,
// 404.html). With rebuild set, every request first rebuilds the website if a source file changed
// (cfg.SrcDir and the files read from cfg.RepoDir), so a browser reload shows the edit; a failed
// build is shown as the response.
func Handler(cfg Config, rebuild bool) http.Handler {
	b := &rebuilder{cfg: cfg}
	files := http.FileServer(http.Dir(cfg.OutDir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rebuild {
			err := b.update()
			if err != nil {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, "build failed:\n\n%v\n", err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
		}

		f := filepath.Join(cfg.OutDir, filepath.FromSlash(path.Clean("/"+r.URL.Path)))
		if strings.HasSuffix(r.URL.Path, "/") {
			f = filepath.Join(f, "index.html")
		}
		_, err := os.Stat(f)
		if err != nil {
			serveNotFound(w, r, cfg.OutDir)
			return
		}
		files.ServeHTTP(w, r)
	})
}

func serveNotFound(w http.ResponseWriter, r *http.Request, dir string) {
	page, err := os.ReadFile(filepath.Join(dir, "404.html"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write(page) // the client went away; nothing left to do
}

// rebuilder rebuilds the website when the signature of its sources changed.
type rebuilder struct {
	cfg Config

	mu      sync.Mutex
	lastSig uint64
	lastErr error
	built   bool
}

func (b *rebuilder) update() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	sig, err := b.signature()
	if err != nil {
		return err
	}
	if b.built && sig == b.lastSig && b.lastErr == nil {
		return nil
	}
	err = Build(b.cfg)
	if err == nil {
		err = Check(b.cfg.OutDir)
	}
	if err != nil {
		log.Printf("build failed: %v", err)
	} else {
		log.Printf("rebuilt %s", b.cfg.OutDir)
	}
	b.lastSig, b.lastErr, b.built = sig, err, true
	return err
}

// signature hashes names, sizes and modification times of all source files.
func (b *rebuilder) signature() (uint64, error) {
	h := fnv.New64a()
	add := func(p string, fi fs.FileInfo) {
		fmt.Fprintf(h, "%s\x00%d\x00%d\n", p, fi.Size(), fi.ModTime().UnixNano())
	}
	err := filepath.WalkDir(b.cfg.SrcDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		add(p, fi)
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, f := range repoInputs() {
		p := filepath.Join(b.cfg.RepoDir, filepath.FromSlash(f))
		fi, err := os.Stat(p)
		if err != nil {
			return 0, err
		}
		add(p, fi)
	}
	return h.Sum64(), nil
}
