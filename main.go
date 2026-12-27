package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

func newHTTPHandler(srv *Server) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", srv.health)
	mux.HandleFunc("GET /metrics", srv.metrics)

	mux.HandleFunc("GET /api/v1/libraries", srv.requireReadAuth(srv.listLibraries))
	mux.HandleFunc("GET /api/v1/tags", srv.requireReadAuth(srv.listTags))
	mux.HandleFunc("GET /api/v1/models", srv.requireReadAuth(srv.listModels))
	mux.HandleFunc("POST /api/v1/models", srv.requireWriteAuth(srv.createModel))
	mux.HandleFunc("GET /api/v1/models/{id}", srv.requireReadAuth(srv.getModel))
	mux.HandleFunc("PATCH /api/v1/models/{id}", srv.requireWriteAuth(srv.patchModel))
	mux.HandleFunc("DELETE /api/v1/models/{id}", srv.requireWriteAuth(srv.deleteModel))
	mux.HandleFunc("POST /api/v1/models/{id}/files", srv.requireWriteAuth(srv.addModelFiles))
	mux.HandleFunc("GET /api/v1/models/{id}/files/{fid}/raw", srv.requireReadAuth(srv.rawFile))
	mux.HandleFunc("POST /api/v1/scan", srv.requireWriteAuth(srv.scanNow))

	webRoot, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("embed web: %v", err)
	}
	indexBytes, err := fs.ReadFile(webRoot, "index.html")
	if err != nil {
		log.Fatalf("embed index.html: %v", err)
	}
	mux.HandleFunc("GET /models/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexBytes)
	})
	fileSrv := http.FileServer(http.FS(webRoot))
	// Vendored libraries carry their version in the path, so browsers can keep them.
	mux.HandleFunc("GET /vendor/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		fileSrv.ServeHTTP(w, r)
	})
	mux.Handle("GET /", fileSrv)
	return mux
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "import-manyfold":
			runImportManyfold(os.Args[2:])
			return
		case "scan":
			cfg := loadConfig()
			store, err := openStore(cfg.DBPath)
			if err != nil {
				log.Fatalf("open db: %v", err)
			}
			defer store.Close()
			if err := store.SyncLibraries(context.Background(), cfg.Libraries); err != nil {
				log.Fatalf("sync libraries: %v", err)
			}
			rep, err := NewScanner(store, NewLocalStorage()).ScanAll(context.Background())
			if err != nil {
				log.Fatalf("scan: %v", err)
			}
			fmt.Printf("scan complete: libraries=%d added=%d updated=%d files_added=%d files_removed=%d\n",
				rep.LibrariesScanned, rep.ModelsAdded, rep.ModelsUpdated, rep.FilesAdded, rep.FilesRemoved)
			return
		case "-h", "--help", "help":
			fmt.Println(`modelfold — lightweight Go + SQLite 3D model vault (Manyfold replacement)

Usage:
  modelfold                               run HTTP server (default)
  modelfold import-manyfold [flags]       read-only import from manyfold.sqlite3
  modelfold scan                          one-shot library filesystem scan`)
			return
		}
	}

	cfg := loadConfig()
	if err := cfg.validate(); err != nil {
		log.Fatalf("config: %v", err)
	}

	store, err := openStore(cfg.DBPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer store.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if len(cfg.Libraries) > 0 {
		if err := store.SyncLibraries(ctx, cfg.Libraries); err != nil {
			log.Fatalf("sync libraries: %v", err)
		}
	}

	storage := NewLocalStorage()
	scanner := NewScanner(store, storage)

	// Initial startup scan (fast, incremental) + background ticker for externally added files.
	if rep, err := scanner.ScanAll(ctx); err != nil {
		log.Printf("startup scan warning: %v", err)
	} else {
		log.Printf("startup scan: libraries=%d models_added=%d updated=%d files_added=%d removed=%d",
			rep.LibrariesScanned, rep.ModelsAdded, rep.ModelsUpdated, rep.FilesAdded, rep.FilesRemoved)
	}

	if cfg.ScanInterval > 0 {
		go func() {
			tk := time.NewTicker(cfg.ScanInterval)
			defer tk.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
					rep, err := scanner.ScanAll(ctx)
					if err != nil {
						log.Printf("periodic scan error: %v", err)
					} else if rep.ModelsAdded > 0 || rep.ModelsUpdated > 0 || rep.ModelsMissing > 0 || rep.ModelsRestored > 0 {
						log.Printf("periodic scan: added=%d updated=%d files_added=%d removed=%d missing=%d restored=%d",
							rep.ModelsAdded, rep.ModelsUpdated, rep.FilesAdded, rep.FilesRemoved, rep.ModelsMissing, rep.ModelsRestored)
					}
				}
			}
		}()
	}

	srv := &Server{cfg: cfg, store: store, storage: storage, scanner: scanner}
	httpSrv := &http.Server{
		Handler:           newHTTPHandler(srv),
		ReadHeaderTimeout: 15 * time.Second,
	}

	var listeners []net.Listener
	for _, addr := range cfg.ListenAddrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Fatalf("listen %s: %v", addr, err)
		}
		listeners = append(listeners, ln)
		log.Printf("modelfold listening on http://%s (db=%s)", ln.Addr().String(), cfg.DBPath)
		go func(l net.Listener) {
			if err := httpSrv.Serve(l); err != nil && err != http.ErrServerClosed {
				log.Printf("serve %s: %v", l.Addr(), err)
			}
		}(ln)
	}

	<-ctx.Done()
	log.Printf("shutting down modelfold...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutCtx)
	for _, ln := range listeners {
		_ = ln.Close()
	}
}
