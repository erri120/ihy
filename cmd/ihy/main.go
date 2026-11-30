// ihy is the ihy server binary.
//
// Startup: load bootstrap config from environment variables, bring the
// database schema up, scan library roots in the background, serve the
// first-party API on the configured address.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"

	"ihy/internal/api"
	"ihy/internal/api/gen"
	"ihy/internal/artwork"
	"ihy/internal/auth"
	"ihy/internal/config"
	"ihy/internal/db"
	"ihy/internal/export"
	"ihy/internal/jobs"
	"ihy/internal/musicbrainz"
	"ihy/internal/resolver"
	"ihy/internal/scanner"
	"ihy/internal/transcode"
	"ihy/internal/webui"
)

func main() {
	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	// ffmpeg is not optional: the transcoder is a core feature. Fail
	// loudly at boot, before the listener comes up.
	if err := (transcode.FFmpeg{Bin: cfg.FFmpegPath}).Check(context.Background()); err != nil {
		log.Fatalf("startup: %v (set IHY_FFMPEG_PATH to the ffmpeg binary; the deployment image bundles it)", err)
	}
	log.Printf("ffmpeg: %s", cfg.FFmpegPath)

	// The app database is created when missing, so dev resets and
	// first boots just work; production gets the same idempotent path.
	if err := db.EnsureDatabase(context.Background(), cfg.DSN()); err != nil {
		log.Fatalf("ensure database: %v", err)
	}

	schemaVersion, err := db.Migrate(cfg.DSN())
	if err != nil {
		log.Fatalf("migrate: %v", err)
	}
	log.Printf("database schema at version %d", schemaVersion)

	conn, err := sql.Open("pgx", cfg.DSN())
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer conn.Close()

	// Durable background jobs (offline exports today; scans,
	// enrichment, artwork later). River manages its own schema, needs
	// a pgx pool (not database/sql), and runs one exports worker.
	pool, err := pgxpool.New(context.Background(), cfg.DSN())
	if err != nil {
		log.Fatalf("open job pool: %v", err)
	}
	defer pool.Close()

	// One encoder instance shared by the on-demand transcode path and
	// the export worker: their global ffmpeg concurrency cap lives
	// here, so a running export never starves streaming entirely.
	enc := transcode.NewFFmpeg(cfg.FFmpegPath, 1)
	exportStore, err := export.NewStore(cfg.ExportDir)
	if err != nil {
		log.Fatalf("export store: %v", err)
	}

	workers := river.NewWorkers()
	river.AddWorker(workers, export.NewWorker(conn, exportStore, enc, cfg.ExportIdleTTL))
	runner, err := jobs.NewRunner(context.Background(), pool, workers)
	if err != nil {
		log.Fatalf("job runner: %v", err)
	}
	defer runner.Stop()
	if err := runner.Start(context.Background()); err != nil {
		log.Fatalf("start job runner: %v", err)
	}
	log.Printf("job runner: started (queue: exports)")
	exportSvc := export.NewService(conn, pool, runner, exportStore)

	// The MusicBrainz cache lives in its own database, outside the app
	// schema: dev resets and schema folds never re-trigger upstream
	// fetches (see internal/musicbrainz/cachedb.go).
	cacheConn, err := musicbrainz.EnsureCacheDB(context.Background(), cfg.MBCacheDSN)
	if err != nil {
		log.Fatalf("mb cache: %v", err)
	}
	defer cacheConn.Close()
	if cacheName, err := db.DatabaseName(cfg.MBCacheDSN); err == nil {
		log.Printf("mb cache database: %s", cacheName)
	}
	// Bootstrap the single admin account (first boot only).
	created, err := auth.EnsureAdminUser(context.Background(), conn, "admin", cfg.AdminPassword)
	switch {
	case err != nil:
		log.Printf("admin bootstrap: %v", err)
	case created:
		log.Printf("admin account created (set IHY_ADMIN_PASSWORD; log in to create API tokens)")
	case !created && cfg.AdminPassword == "":
		log.Printf("admin account already exists")
	}

	if len(cfg.Libraries) == 0 {
		log.Printf("no library roots configured; set IHY_LIBRARIES or manage them in the web UI later")
	} else {
		// Bootstrap seed (IHY_LIBRARIES); managed roots live in the
		// database and are added via the web UI later. The resolver
		// runs right after the scan, in the same background chain, so
		// startup never blocks.
		log.Printf("library roots: %s", strings.Join(cfg.Libraries, ", "))
		go func() {
			artStore, err := artwork.NewStore(cfg.ArtworkDir)
			if err != nil {
				log.Printf("artwork store: %v", err)
				return
			}
			scanner.RunAll(context.Background(), conn, cfg.Libraries, scanner.DefaultTagReader, artStore, scanner.DefaultPictureReader)
			interval := time.Duration(float64(time.Second) / cfg.MBRateLimit)
			live := musicbrainz.NewLiveTransport(http.DefaultTransport, interval)
			log.Printf("MusicBrainz: %s at %.1f req/s", cfg.MBBaseURL, cfg.MBRateLimit)
			var rt http.RoundTripper = live
			// Replay mode (fixtures, offline dev): serve recorded
			// entities from the replay manifest; misses go live.
			// Writing the corpus is explicit (IHY_MB_RECORD=1):
			// pointing at a replay dir never writes it, so real
			// libraries cannot litter testdata; the MB cache
			// database is the durable store. Production leaves
			// both unset.
			if dir := os.Getenv("IHY_MB_REPLAYS"); dir != "" {
				replay, err := musicbrainz.NewReplayTransport(dir)
				if err != nil {
					log.Printf("replays: %v (falling back to live)", err)
				} else if os.Getenv("IHY_MB_RECORD") == "1" {
					record, err := musicbrainz.NewRecordingTransport(dir, live)
					if err != nil {
						log.Printf("recording transport: %v (falling back to live)", err)
					} else {
						rt = musicbrainz.NewReplayFirstTransport(replay, record)
						log.Printf("MusicBrainz: replay-first from %s (recording)", dir)
					}
				} else {
					rt = musicbrainz.NewReplayFirstTransport(replay, live)
					log.Printf("MusicBrainz: replay-first from %s (read-only)", dir)
				}
			}
			fetcher := musicbrainz.NewClient(
				cfg.MBBaseURL,
				musicbrainz.UserAgent("0.0.1", musicbrainz.DefaultContactURL),
				musicbrainz.NewCachingTransport(cacheConn, rt))
			res := resolver.New(conn, fetcher)
			// Reconcile hook: after every resolve pass, active exports get a
			// reconcile job so manifests live with the library.
			res.PostResolve = func() {
				rctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := export.EnqueueAll(rctx, runner.River, conn); err != nil {
					log.Printf("reconcile exports: %v", err)
				}
			}
			if _, err := res.Resolve(context.Background()); err != nil {
				log.Printf("resolver: %v", err)
			}
		}()
	}
	log.Printf("artwork dir: %s | transcode dir: %s", cfg.ArtworkDir, cfg.TranscodeDir)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"status":         "ok",
			"time":           time.Now().UTC().Format(time.RFC3339),
			"schema_version": schemaVersion,
		})
	})

	// Generated API handlers, wrapped in the auth middleware: the
	// public auth routes (login/logout) pass through, everything else
	// requires a session or API token.
	server, err := api.NewServer(conn, api.Options{
		FFmpegPath:        cfg.FFmpegPath,
		ArtworkDir:        cfg.ArtworkDir,
		TranscodeDir:      cfg.TranscodeDir,
		TranscodeMaxBytes: cfg.TranscodeMaxBytes,
		SpeculativeTTL:    cfg.TranscodeSpeculativeTTL,
		Encoder:           enc,
		Export:            exportSvc,
	})
	if err != nil {
		log.Fatalf("api server: %v", err)
	}
	mux.Handle("/", api.NewAuth(conn).Middleware(gen.Handler(server)))

	// Web UI routes: server-rendered templ pages with htmx. Specific
	// patterns win over the API catch-all above.
	ui := webui.NewServer(conn)
	ui.Dev = cfg.UIDev
	ui.DevStatic = cfg.UIStaticDir
	ui.Register(mux)

	log.Printf("ihy listening on %s", cfg.Addr)
	log.Fatal(http.ListenAndServe(cfg.Addr, mux))
}
