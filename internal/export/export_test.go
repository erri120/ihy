// Real-Postgres export worker tests: run the River job over hand-seeded
// library rows with a fake encoder, asserting scope selection, manifest
// rows, content-addressed sharing and reference-counted sweeping.
// Skips without IHY_TEST_DSN.
package export

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/riverqueue/river"

	"ihy/internal/db"
	"ihy/internal/dbtest"
	"ihy/internal/jobs"
	"ihy/internal/transcode"
)

type fakeEnc struct{ calls int }

func (f *fakeEnc) Encode(ctx context.Context, srcPath string, p transcode.Profile, outPath string) error {
	f.calls++
	return os.WriteFile(outPath, []byte("encoded:"+p.Name), 0o644)
}

// Seed data: two files, one artist credit on file 1's recording, one
// release (in a release-group) linking both files.
var (
	artistMBID = "11111111-1111-4111-8111-111111111111"
	relMBID    = "22222222-2222-4222-8222-222222222222"
	rgMBID     = "33333333-3333-4333-8333-333333333333"
	recMBID1   = "44444444-4444-4444-8444-444444444441"
	recMBID2   = "44444444-4444-4444-8444-444444444442"
)

// testHarness owns the databases, a started runner with the export
// worker registered, and the fake encoder call counter.
type testHarness struct {
	pool   *pgxpool.Pool
	db     *sql.DB
	runner *jobs.Runner
	worker *Worker
	enc    *fakeEnc
	dir    string
}

func newHarness(t *testing.T) *testHarness {
	t.Helper()
	dsn := dbtest.Server(t)
	if _, err := db.Migrate(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	enc := &fakeEnc{}
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workers := river.NewWorkers()
	w := NewWorker(conn, store, enc, 0)
	river.AddWorker(workers, w)
	runner, err := jobs.NewRunner(context.Background(), pool, workers)
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	if err := runner.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(runner.Stop)
	return &testHarness{pool: pool, db: conn, runner: runner, worker: w, enc: enc, dir: store.dir}
}

// seed builds the fixture library with real files on disk.
func (h *testHarness) seed(t *testing.T) {
	t.Helper()
	libDir := t.TempDir()
	mustExec(t, h, `INSERT INTO "user" (name, password_hash) VALUES ('u1', 'x')`)
	mustExec(t, h, `INSERT INTO library (root_path) VALUES ($1)`, libDir)
	// The graph rows the files link to, parents before children.
	mustExec(t, h, `INSERT INTO release_group (mbid, title, primary_type) VALUES ($1, 'G', 'album')`, rgMBID)
	mustExec(t, h, `INSERT INTO release (mbid, release_group_mbid, title) VALUES ($1, $2, 'R')`, relMBID, rgMBID)
	mustExec(t, h, `INSERT INTO recording (mbid, title) VALUES ($1, 'Rec 1'), ($2, 'Rec 2')`, recMBID1, recMBID2)
	mustExec(t, h, `INSERT INTO file (library_id, path, mtime, size_bytes, format, recording_mbid)
		VALUES (1, 'a.flac', now(), 10, 'flac', $1)`, recMBID1)
	mustExec(t, h, `INSERT INTO file (library_id, path, mtime, size_bytes, format, release_mbid, recording_mbid)
		VALUES (1, 'b.flac', now(), 10, 'flac', $1, $2)`, relMBID, recMBID2)
	for _, name := range []string{"a.flac", "b.flac"} {
		if err := os.WriteFile(filepath.Join(libDir, name), make([]byte, 10), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, h, `INSERT INTO artist (mbid, name, sort_name) VALUES ($1, 'A', 'A')`, artistMBID)
	mustExec(t, h, `INSERT INTO credit (subject_type, subject_mbid, artist_mbid, role, position, display_name)
		VALUES ('recording', $1, $2, 'artist-credit', 0, 'A')`, recMBID1, artistMBID)
}

func mustExec(t *testing.T, h *testHarness, query string, args ...any) {
	t.Helper()
	if _, err := h.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (h *testHarness) createExport(t *testing.T, scopeType string, scopeMBID any, profile string) int64 {
	t.Helper()
	var id int64
	if err := h.db.QueryRow(
		`INSERT INTO offline_export (user_id, scope_type, scope_mbid, profile_name)
		 VALUES (1, $1, $2, $3) RETURNING id`, scopeType, scopeMBID, profile).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// run enqueues the export job and waits deterministically for its
// completion via the River event subscription (never by polling).
func (h *testHarness) run(t *testing.T, exportID int64) string {
	t.Helper()
	events, stop := h.runner.River.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer stop()
	if _, err := h.runner.River.Insert(context.Background(), ExportArgs{ExportID: exportID}, nil); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	for {
		var event *river.Event
		select {
		case event = <-events:
		case <-time.After(10 * time.Second):
			t.Fatalf("export %d job neither completed nor failed", exportID)
		}
		if event.Job.Kind != "export_run" {
			continue
		}
		var args ExportArgs
		if err := json.Unmarshal(event.Job.EncodedArgs, &args); err != nil {
			t.Fatal(err)
		}
		if args.ExportID != exportID {
			continue
		}
		if event.Kind == river.EventKindJobFailed {
			last := event.Job.Errors[len(event.Job.Errors)-1]
			t.Fatalf("export %d job failed permanently: %s: %s", exportID, last.At.Format(time.RFC3339), last.Error)
		}
		break
	}
	var status string
	var err error
	err = h.db.QueryRow(
		`SELECT status FROM offline_export WHERE id = $1`, exportID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		// The pass's own idle sweep removed it: also a terminal state.
		return "deleted"
	}
	if err != nil {
		t.Fatalf("status after pass: %v", err)
	}
	return status
}

func (h *testHarness) errorOf(t *testing.T, id int64) string {
	t.Helper()
	var msg string
	if err := h.db.QueryRow(`SELECT error FROM offline_export WHERE id = $1`, id).Scan(&msg); err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestExportRunAll(t *testing.T) {
	h := newHarness(t)
	h.seed(t)
	id := h.createExport(t, "all", nil, "opus-96")
	if status := h.run(t, id); status != "ready" {
		t.Fatalf("status = %s (error: %s)", status, h.errorOf(t, id))
	}

	var n int
	if err := h.db.QueryRow(
		`SELECT count(*) FROM export_file WHERE export_id = $1 AND state = 'done' AND sha256 <> ''`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("done rows = %d, want 2", n)
	}
	if h.enc.calls != 2 {
		t.Errorf("encoder calls = %d, want 2", h.enc.calls)
	}
	if keys := storeKeys(t, h.dir); len(keys) != 2 {
		t.Errorf("store files = %v, want 2", keys)
	}
}

func TestExportScopeArtist(t *testing.T) {
	h := newHarness(t)
	h.seed(t)
	id := h.createExport(t, "artist", artistMBID, "opus-96")
	if status := h.run(t, id); status != "ready" {
		t.Fatalf("status = %s (error: %s)", status, h.errorOf(t, id))
	}
	var n int
	if err := h.db.QueryRow(
		`SELECT count(*) FROM export_file WHERE export_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("manifest rows = %d, want 1 (only the credited recording's file)", n)
	}
}

func TestExportsShareStoreAndSweepByReference(t *testing.T) {
	h := newHarness(t)
	h.seed(t)
	id1 := h.createExport(t, "release", relMBID, "opus-96")
	id2 := h.createExport(t, "release", relMBID, "opus-96")
	for _, id := range []int64{id1, id2} {
		if status := h.run(t, id); status != "ready" {
			t.Fatalf("export %d status = %s", id, status)
		}
	}
	if h.enc.calls != 1 {
		t.Errorf("encoder calls = %d, want 1 (content-addressed sharing)", h.enc.calls)
	}
	if keys := storeKeys(t, h.dir); len(keys) != 1 {
		t.Fatalf("store files = %v, want 1", keys)
	}

	// Deleting one export keeps the output; deleting both sweeps it.
	mustExec(t, h, `DELETE FROM offline_export WHERE id = $1`, id1)
	store := &Store{dir: h.dir}
	if err := store.Sweep(context.Background(), h.db); err != nil {
		t.Fatal(err)
	}
	if len(storeKeys(t, h.dir)) != 1 {
		t.Error("output deleted while still referenced by another export")
	}
	mustExec(t, h, `DELETE FROM offline_export WHERE id = $1`, id2)
	if err := store.Sweep(context.Background(), h.db); err != nil {
		t.Fatal(err)
	}
	if len(storeKeys(t, h.dir)) != 0 {
		t.Error("orphaned output survived the sweep")
	}
}

func TestExportProfileFKBlocksUnknownProfile(t *testing.T) {
	h := newHarness(t)
	h.seed(t)
	// The doc's rule: profiles referenced by exports cannot be
	// deleted; conversely, exports cannot reference missing profiles.
	// The FK enforces both at insert time.
	if _, err := h.db.Exec(
		`INSERT INTO offline_export (user_id, scope_type, profile_name)
		 VALUES (1, 'all', 'gone')`); err == nil {
		t.Error("unknown profile accepted; want FK rejection")
	}
	// The worker's defensive branch (profile row gone while queued)
	// stays untestable through the FK; it exists for resilience only.
}

func TestIdleSweepRemovesUntouchedExports(t *testing.T) {
	dsn := dbtest.Server(t)
	if _, err := db.Migrate(dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	enc := &fakeEnc{}
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workers := river.NewWorkers()
	// A one-hour TTL with an injectable clock: tests advance the clock
	// instead of sleeping out real time.
	base := time.Now()
	w := NewWorker(conn, store, enc, time.Hour)
	w.now = func() time.Time { return base }
	river.AddWorker(workers, w)
	runner, err := jobs.NewRunner(context.Background(), pool, workers)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.Stop)

	h := &testHarness{pool: pool, db: conn, runner: runner, worker: w, enc: enc, dir: store.dir}
	h.seed(t)
	id := h.createExport(t, "all", nil, "opus-96")
	if status := h.run(t, id); status != "ready" {
		t.Fatalf("status = %s", status)
	}
	if keys := storeKeys(t, h.dir); len(keys) == 0 {
		t.Fatal("no outputs to sweep")
	}

	// Advance the clock past the TTL and run a second pass (any later
	// reconcile): the never-downloaded export and its outputs go away
	// during that pass, which reports the deleted terminal state.
	base = base.Add(2 * time.Hour)
	if status := h.run(t, id); status != "deleted" {
		t.Fatalf("second pass status = %s, want deleted", status)
	}
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM offline_export`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("idle export survived the sweep (%d left)", n)
	}
	if keys := storeKeys(t, h.dir); len(keys) != 0 {
		t.Errorf("outputs survived their export's removal: %v", keys)
	}
}

func TestEnqueueAllReconcilesEveryExport(t *testing.T) {
	h := newHarness(t)
	h.seed(t)
	id1 := h.createExport(t, "all", nil, "opus-96")
	id2 := h.createExport(t, "all", nil, "opus-96")
	if err := EnqueueAll(context.Background(), h.runner.River, h.db); err != nil {
		t.Fatal(err)
	}
	// Both exports must have a queued pass (states available/scheduled
	// for the same kind+args).
	var n int
	if err := h.db.QueryRow(`
		SELECT count(DISTINCT (args->>'ExportID'))
		FROM river_job WHERE kind = 'export_run'
		  AND args->>'ExportID' IN ($1::text, $2::text)`,
		strconv.FormatInt(id1, 10), strconv.FormatInt(id2, 10)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("reconcile enqueued %d/2 exports", n)
	}
}

func storeKeys(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}
