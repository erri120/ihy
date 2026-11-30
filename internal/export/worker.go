// The export River worker: transcodes a scope into the store, keeping
// export_file rows as the manifest and reference ledger.
package export

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/riverqueue/river"

	"ihy/internal/artwork"
	"ihy/internal/stream"
	"ihy/internal/transcode"
)

// ExportArgs runs one export's reconcile+transcode pass.
type ExportArgs struct {
	ExportID int64
}

func (ExportArgs) Kind() string { return "export_run" }

func (ExportArgs) InsertOpts() river.InsertOpts {
	// No unique opts by design: a finished pass must not dedupe the
	// next reconcile into silence, and River's unique key covers
	// completed jobs regardless of ByState (the state list can only
	// be widened). Duplicates are harmless instead: the queue runs
	// one worker at a time and Work is idempotent (done rows and
	// existing outputs are skipped).
	return river.InsertOpts{Queue: "exports"}
}

// Compile-time interface assertion, per project convention. Embedding
// WorkerDefaults supplies Middleware/NextRetry/Timeout.
type Worker struct {
	river.WorkerDefaults[ExportArgs]
	db     *sql.DB
	store  *Store
	stream *stream.Service
	enc    transcode.Encoder
	// idleTTL, when positive, deletes exports with no downloads for
	// this long after each successful pass (the opt-in safety valve
	// for abandoned exports; 0 disables it entirely).
	idleTTL time.Duration
	// now is injectable for tests.
	now func() time.Time
}

var _ river.Worker[ExportArgs] = (*Worker)(nil)

// NewWorker builds the export worker. The encoder is the shared
// instance from main: on-demand transcode and exports serialize on the
// same global ffmpeg concurrency.
func NewWorker(db *sql.DB, store *Store, enc transcode.Encoder, idleTTL time.Duration) *Worker {
	return &Worker{db: db, store: store, stream: stream.NewService(db), enc: enc, idleTTL: idleTTL, now: time.Now}
}

// Work runs the export pass. Errors return to River for retry with
// backoff; done rows are skipped on re-run, so retries are cheap. The
// export row's status/error columns track progress either way.
func (w *Worker) Work(ctx context.Context, job *river.Job[ExportArgs]) error {
	var (
		scopeType   string
		scopeMBID   *string
		profileName string
	)
	err := w.db.QueryRowContext(ctx,
		`SELECT scope_type, scope_mbid, profile_name FROM offline_export WHERE id = $1`,
		job.Args.ExportID).Scan(&scopeType, &scopeMBID, &profileName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // deleted while queued
	}
	if err != nil {
		return fmt.Errorf("export %d: load: %w", job.Args.ExportID, err)
	}

	var p transcode.Profile
	err = w.db.QueryRowContext(ctx, `
		SELECT id, name, container, codec, bitrate_kbps
		FROM transcode_profile WHERE name = $1`, profileName).
		Scan(&p.ID, &p.Name, &p.Container, &p.Codec, &p.BitrateKbps)
	if errors.Is(err, sql.ErrNoRows) {
		return w.fail(ctx, job.Args.ExportID, fmt.Errorf("profile %q no longer exists", profileName))
	}
	if err != nil {
		return fmt.Errorf("export %d: load profile: %w", job.Args.ExportID, err)
	}

	var scopeMBIDArg any
	if scopeMBID != nil {
		scopeMBIDArg = *scopeMBID
	}
	fileIDs, err := w.scopeFiles(ctx, scopeType, scopeMBIDArg)
	if err != nil {
		return fmt.Errorf("export %d: %w", job.Args.ExportID, err)
	}

	if _, err := w.db.ExecContext(ctx,
		`UPDATE offline_export SET status = 'running', error = '', updated_at = now() WHERE id = $1`,
		job.Args.ExportID); err != nil {
		return fmt.Errorf("export %d: mark running: %w", job.Args.ExportID, err)
	}

	for _, fileID := range fileIDs {
		if err := w.transcodeFile(ctx, job.Args.ExportID, fileID, p); err != nil {
			failErr := w.fail(ctx, job.Args.ExportID, err)
			if failErr != nil {
				return fmt.Errorf("export %d: %v (also failed to record error: %w)", job.Args.ExportID, err, failErr)
			}
			// Return the original failure so River retries with
			// backoff; done rows are skipped on re-run.
			return fmt.Errorf("export %d: %w", job.Args.ExportID, err)
		}
	}

	// Artwork manifest rows: the bundle's covers, content-addressed
	// like the rest of the store. Cheap (no transcode), so a failure
	// here is a pass failure like any other.
	if err := w.syncArtwork(ctx, job.Args.ExportID, scopeType, scopeMBIDArg); err != nil {
		return fmt.Errorf("export %d: %w", job.Args.ExportID, err)
	}
	if _, err := w.db.ExecContext(ctx,
		`UPDATE offline_export SET status = 'ready', error = '', updated_at = now() WHERE id = $1`,
		job.Args.ExportID); err != nil {
		return fmt.Errorf("export %d: mark ready: %w", job.Args.ExportID, err)
	}
	// The opt-in idle sweep runs BEFORE the store sweep: deleted
	// exports cascade their manifest rows, and the store sweep then
	// removes the outputs they orphaned.
	if w.idleTTL > 0 {
		cutoff := w.now().Add(-w.idleTTL)
		if _, err := w.db.ExecContext(ctx, `
			DELETE FROM offline_export
			WHERE coalesce(last_download_at, created_at) < $1`, cutoff); err != nil {
			log.Printf("export %d: idle sweep: %v", job.Args.ExportID, err)
		}
	}
	if err := w.store.Sweep(ctx, w.db); err != nil {
		log.Printf("export %d: sweep: %v", job.Args.ExportID, err)
	}
	return nil
}

// fail records a terminal error message on the export row.
func (w *Worker) fail(ctx context.Context, exportID int64, cause error) error {
	_, err := w.db.ExecContext(ctx,
		`UPDATE offline_export SET status = 'error', error = $2, updated_at = now() WHERE id = $1`,
		exportID, cause.Error())
	if err != nil {
		return err
	}
	return nil
}

// transcodeFile ensures one file's output exists in the store and the
// manifest row is done.
func (w *Worker) transcodeFile(ctx context.Context, exportID, fileID int64, p transcode.Profile) error {
	src, err := w.stream.Resolve(fileID)
	if errors.Is(err, stream.ErrUnknownFile) {
		// The library dropped this file; it leaves the manifest.
		if _, err := w.db.ExecContext(ctx,
			`DELETE FROM export_file WHERE export_id = $1 AND file_id = $2`, exportID, fileID); err != nil {
			return err
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve file %d: %w", fileID, err)
	}

	// Already done and present: nothing to do (re-run and reconcile
	// skip cheaply).
	var state string
	var outputKey string
	err = w.db.QueryRowContext(ctx,
		`SELECT state, output_key FROM export_file WHERE export_id = $1 AND file_id = $2`,
		exportID, fileID).Scan(&state, &outputKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && state == "done" {
		out := filepath.Join(w.store.dir, outputKey)
		if _, err := os.Stat(out); err == nil {
			return nil
		}
	}

	newKey := OutputKey(src.AbsPath, src.ModTime, p)
	out, part := w.store.Names(newKey, p.Container)
	// The manifest row stores the full store file name, so the sweep
	// matches it against the directory listing directly.
	outputKey = filepath.Base(out)

	// Another export may already hold this output: reuse it.
	if st, statErr := os.Stat(out); statErr == nil && st.Mode().IsRegular() {
		return w.markDone(ctx, exportID, fileID, outputKey, out)
	}

	// Pin the output key before encoding so the sweep never races
	// the rename into place.
	if _, err := w.db.ExecContext(ctx, `
		INSERT INTO export_file (export_id, file_id, output_key, state)
		VALUES ($1, $2, $3, 'transcoding')
		ON CONFLICT (export_id, file_id) DO UPDATE SET
			output_key = EXCLUDED.output_key,
			state      = 'transcoding'`,
		exportID, fileID, outputKey); err != nil {
		return err
	}

	if err := w.enc.Encode(ctx, src.AbsPath, p, part); err != nil {
		os.Remove(part)
		return fmt.Errorf("encode file %d: %w", fileID, err)
	}
	if err := os.Rename(part, out); err != nil {
		os.Remove(part)
		return fmt.Errorf("store file %d: %w", fileID, err)
	}
	return w.markDone(ctx, exportID, fileID, outputKey, out)
}

func (w *Worker) markDone(ctx context.Context, exportID, fileID int64, key, out string) error {
	sum, size, err := hashFile(out)
	if err != nil {
		return fmt.Errorf("hash output %s: %w", out, err)
	}
	// Upsert: the reuse path (output already produced by another
	// export) never inserted this export's reference row.
	if _, err := w.db.ExecContext(ctx, `
		INSERT INTO export_file (export_id, file_id, output_key, size_bytes, sha256, state)
		VALUES ($1, $2, $3, $4, $5, 'done')
		ON CONFLICT (export_id, file_id) DO UPDATE SET
			output_key = EXCLUDED.output_key,
			size_bytes = EXCLUDED.size_bytes,
			sha256     = EXCLUDED.sha256,
			state      = 'done'`,
		exportID, fileID, key, size, sum); err != nil {
		return err
	}
	return nil
}

// syncArtwork reconciles the export's artwork manifest rows: every
// release in scope contributes its album cover in the bundle sizes
// (artwork.Bundle: small, medium). Content-addressed like the rest of
// the store: no transcode, manifest rows only, bytes served from the
// artwork endpoint during sync. Rows are rebuilt per pass, so scope
// changes reconcile like the file rows do.
func (w *Worker) syncArtwork(ctx context.Context, exportID int64, scopeType string, scopeMBID any) error {
	releases, err := w.scopeReleases(ctx, scopeType, scopeMBID)
	if err != nil {
		return fmt.Errorf("artwork scope: %w", err)
	}
	tokens := make([]string, 0, len(artwork.Bundle))
	for _, t := range artwork.Bundle {
		tokens = append(tokens, string(t))
	}
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM export_artwork WHERE export_id = $1`, exportID); err != nil {
		return err
	}
	if len(releases) > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO export_artwork (export_id, artwork_sha, token)
			SELECT $1, ra.artwork_sha, t.token
			FROM release rel
			JOIN release_artwork ra ON ra.release_mbid = rel.mbid
			CROSS JOIN unnest($2::text[]) AS t(token)
			WHERE rel.mbid = ANY($3::uuid[])
			ON CONFLICT DO NOTHING`, exportID, tokens, releases); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// scopeReleases lists the distinct release MBIDs in scope (the
// bundle's artwork is per release); standalone files contribute none.
func (w *Worker) scopeReleases(ctx context.Context, scopeType string, scopeMBID any) ([]string, error) {
	var query string
	var args []any
	switch scopeType {
	case "all":
		query = `SELECT DISTINCT release_mbid::text FROM file WHERE release_mbid IS NOT NULL`
	case "release":
		query, args = `SELECT mbid::text FROM release WHERE mbid = $1`, []any{scopeMBID}
	case "release_group":
		query, args = `SELECT DISTINCT f.release_mbid::text FROM file f
			JOIN release r ON r.mbid = f.release_mbid
			WHERE r.release_group_mbid = $1`, []any{scopeMBID}
	case "artist":
		query, args = `SELECT DISTINCT f.release_mbid::text FROM file f
			JOIN credit c ON c.subject_type = 'recording' AND c.subject_mbid = f.recording_mbid
			WHERE c.artist_mbid = $1 AND f.release_mbid IS NOT NULL`, []any{scopeMBID}
	default:
		return nil, fmt.Errorf("unknown scope type %q", scopeType)
	}
	rows, err := w.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var mbid string
		if err := rows.Scan(&mbid); err != nil {
			return nil, err
		}
		out = append(out, mbid)
	}
	return out, rows.Err()
}

// scopeFiles lists the file ids in scope. Unknown scope types are a
// create-time validation error; the worker refuses them loudly too.
func (w *Worker) scopeFiles(ctx context.Context, scopeType string, scopeMBID any) ([]int64, error) {
	var query string
	var args []any
	switch scopeType {
	case "all":
		query = `SELECT id FROM file`
	case "release":
		query, args = `SELECT id FROM file WHERE release_mbid = $1`, []any{scopeMBID}
	case "release_group":
		query, args = `SELECT f.id FROM file f
			JOIN release r ON r.mbid = f.release_mbid
			WHERE r.release_group_mbid = $1`, []any{scopeMBID}
	case "artist":
		// Every recording the artist is credited on, via the credit
		// graph (raw MB relationship types; any credit counts).
		query, args = `SELECT DISTINCT f.id FROM file f
			JOIN credit c ON c.subject_type = 'recording' AND c.subject_mbid = f.recording_mbid
			WHERE c.artist_mbid = $1`, []any{scopeMBID}
	default:
		return nil, fmt.Errorf("unknown scope type %q", scopeType)
	}
	rows, err := w.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
