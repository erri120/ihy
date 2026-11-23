// Service: the API-facing half of offline exports. Exports are
// per-user durable resources; the content store is shared and
// deduplicated. Owner-only writes; admins may delete any export. All
// policies of record live in docs/STREAMING.md phase 3.
package export

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"ihy/internal/jobs"
	"ihy/internal/transcode"
)

// Sentinel errors the API maps to status codes.
var (
	ErrNotFound       = errors.New("unknown export")
	ErrForbidden      = errors.New("not the export's owner")
	ErrUnknownProfile = errors.New("unknown profile")
	ErrUnknownScope   = errors.New("unknown scope target")
	ErrBadScope       = errors.New("invalid scope")
	ErrNotReady       = errors.New("output not ready")
)

// Detail is one export row plus derived progress counts.
type Detail struct {
	ID          int64
	UserID      int64
	Name        string
	ScopeType   string
	ScopeMBID   string
	ProfileName string
	Status      string
	Error       string
	DoneFiles   int
	TotalFiles  int
	Downloaded  *time.Time
	Created     *time.Time
	Updated     *time.Time
}

// ManifestEntry is one delta-sync manifest row.
type ManifestEntry struct {
	FileID      int64
	Recording   string
	Release     string
	SourceMtime time.Time
	Size        int64
	SHA256      string
	DurationMS  int
}

// Input is the create/patch payload; nil fields mean "unchanged" for
// patches.
type Input struct {
	Name        *string
	ScopeType   *string
	ScopeMBID   *string
	ProfileName *string
}

// Service owns the export API operations.
type Service struct {
	db     *sql.DB
	pool   *pgxpool.Pool // transactional enqueue
	runner *jobs.Runner
	store  *Store
}

func NewService(db *sql.DB, pool *pgxpool.Pool, runner *jobs.Runner, store *Store) *Service {
	return &Service{db: db, pool: pool, runner: runner, store: store}
}

// Create inserts the export row and enqueues its job in one
// transaction: the job exists iff the row commits (River's core
// guarantee).
func (s *Service) Create(ctx context.Context, userID int64, name, scopeType, scopeMBID, profileName string) (int64, error) {
	if err := s.validate(ctx, scopeType, scopeMBID, profileName); err != nil {
		return 0, err
	}
	var mbID any
	if scopeMBID != "" {
		mbID = scopeMBID
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var id int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO offline_export (user_id, name, scope_type, scope_mbid, profile_name)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		userID, name, scopeType, mbID, profileName).Scan(&id); err != nil {
		return 0, err
	}
	if _, err := s.runner.River.InsertTx(ctx, tx, ExportArgs{ExportID: id}, nil); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return id, nil
}

// Patch updates present fields, resets the lifecycle, and re-enqueues
// the reconcile pass.
func (s *Service) Patch(ctx context.Context, userID int64, admin bool, id int64, in Input) (Detail, error) {
	if err := s.authorize(ctx, userID, admin, id); err != nil {
		return Detail{}, err
	}
	var name, scopeType, scopeMBID, profileName string
	err := s.db.QueryRowContext(ctx, `
		SELECT name, scope_type, coalesce(scope_mbid::text, ''), profile_name
		FROM offline_export WHERE id = $1`, id).
		Scan(&name, &scopeType, &scopeMBID, &profileName)
	if errors.Is(err, sql.ErrNoRows) {
		return Detail{}, ErrNotFound
	}
	if err != nil {
		return Detail{}, err
	}
	if in.Name != nil {
		name = *in.Name
	}
	if in.ScopeType != nil {
		scopeType = *in.ScopeType
		if scopeType != "all" && in.ScopeMBID == nil && scopeMBID == "" {
			return Detail{}, fmt.Errorf("%w: changing scope type requires scope_mbid", ErrBadScope)
		}
	}
	if in.ScopeMBID != nil {
		scopeMBID = *in.ScopeMBID
	}
	if in.ProfileName != nil {
		profileName = *in.ProfileName
	}
	if err := s.validate(ctx, scopeType, scopeMBID, profileName); err != nil {
		return Detail{}, err
	}
	var mbID any
	if scopeType != "all" {
		mbID = scopeMBID
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE offline_export
		SET name = $2, scope_type = $3, scope_mbid = $4, profile_name = $5,
		    status = 'pending', error = '', updated_at = now()
		WHERE id = $1`, id, name, scopeType, mbID, profileName); err != nil {
		return Detail{}, err
	}
	if _, err := s.runner.River.Insert(ctx, ExportArgs{ExportID: id}, nil); err != nil {
		return Detail{}, err
	}
	return s.Get(ctx, userID, admin, id)
}

func (s *Service) List(ctx context.Context, userID int64) ([]Detail, error) {
	rows, err := s.db.QueryContext(ctx, detailQuery+` WHERE o.user_id = $1 ORDER BY o.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDetails(rows)
}

func (s *Service) Get(ctx context.Context, userID int64, admin bool, id int64) (Detail, error) {
	if err := s.authorize(ctx, userID, admin, id); err != nil {
		return Detail{}, err
	}
	rows, err := s.db.QueryContext(ctx, detailQuery+` WHERE o.id = $1`, id)
	if err != nil {
		return Detail{}, err
	}
	defer rows.Close()
	details, err := scanDetails(rows)
	if err != nil {
		return Detail{}, err
	}
	if len(details) == 0 {
		return Detail{}, ErrNotFound
	}
	return details[0], nil
}

// Delete removes the export (cascading its manifest rows) and sweeps
// store outputs no other export references.
func (s *Service) Delete(ctx context.Context, userID int64, admin bool, id int64) error {
	if err := s.authorize(ctx, userID, admin, id); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM offline_export WHERE id = $1`, id); err != nil {
		return err
	}
	return s.store.Sweep(ctx, s.db)
}

// Manifest builds the delta-sync manifest and its ETag (a hash over
// the serialized entries, stable while the manifest is unchanged).
func (s *Service) Manifest(ctx context.Context, userID int64, admin bool, id int64) ([]ManifestEntry, string, error) {
	if err := s.authorize(ctx, userID, admin, id); err != nil {
		return nil, "", err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT ef.file_id, f.recording_mbid, f.release_mbid, f.mtime, ef.size_bytes, ef.sha256, rec.length_ms
		FROM export_file ef
		JOIN file f ON f.id = ef.file_id
		LEFT JOIN recording rec ON rec.mbid = f.recording_mbid
		WHERE ef.export_id = $1 AND ef.state = 'done'
		ORDER BY ef.file_id`, id)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var entries []ManifestEntry
	for rows.Next() {
		var e ManifestEntry
		var recording, release sql.NullString
		var duration sql.NullInt32
		if err := rows.Scan(&e.FileID, &recording, &release, &e.SourceMtime, &e.Size, &e.SHA256, &duration); err != nil {
			return nil, "", err
		}
		e.Recording, e.Release = recording.String, release.String
		e.DurationMS = int(duration.Int32)
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return entries, hex.EncodeToString(sum[:]), nil
}

// OpenFile opens a done output for download and stamps the export's
// idle clock. The manifest row is the gate: only listed files serve.
// Returns the file, its info and the content hash (for the ETag).
func (s *Service) OpenFile(ctx context.Context, userID int64, admin bool, id, fileID int64) (*os.File, os.FileInfo, string, error) {
	if err := s.authorize(ctx, userID, admin, id); err != nil {
		return nil, nil, "", err
	}
	var key, sha string
	err := s.db.QueryRowContext(ctx, `
		SELECT output_key, sha256 FROM export_file
		WHERE export_id = $1 AND file_id = $2 AND state = 'done'`, id, fileID).Scan(&key, &sha)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, "", fmt.Errorf("%w: file %d not ready", ErrNotReady, fileID)
	}
	if err != nil {
		return nil, nil, "", err
	}
	f, err := os.Open(filepath.Join(s.store.dir, key))
	if err != nil {
		return nil, nil, "", err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, "", err
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE offline_export SET last_download_at = now() WHERE id = $1`, id); err != nil {
		f.Close()
		return nil, nil, "", err
	}
	return f, st, sha, nil
}

// ProfileOf returns an export's profile name.
func (s *Service) ProfileOf(ctx context.Context, id int64) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx,
		`SELECT profile_name FROM offline_export WHERE id = $1`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

// LoadProfile resolves a profile row for the download Content-Type.
func (s *Service) LoadProfile(ctx context.Context, name string) (transcode.Profile, error) {
	var p transcode.Profile
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, container, codec, bitrate_kbps
		FROM transcode_profile WHERE name = $1`, name).
		Scan(&p.ID, &p.Name, &p.Container, &p.Codec, &p.BitrateKbps)
	if errors.Is(err, sql.ErrNoRows) {
		return p, fmt.Errorf("%w: %s", ErrUnknownProfile, name)
	}
	return p, err
}

// EnqueueAll enqueues a reconcile pass for every export; wired to the
// resolver's post-resolve hook so exports live with the library.
func EnqueueAll(ctx context.Context, client *river.Client[pgx.Tx], db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id FROM offline_export`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		// Unique by args across active states: if a pass is already
		// queued or running for this export, this call is a no-op.
		if _, err := client.Insert(ctx, ExportArgs{ExportID: id}, nil); err != nil {
			return err
		}
	}
	return nil
}

// detailQuery selects one export row plus derived progress counts.
const detailQuery = `
	SELECT o.id, o.user_id, o.name, o.scope_type, coalesce(o.scope_mbid::text, ''),
	       o.profile_name, o.status, o.error,
	       (SELECT count(*) FROM export_file ef WHERE ef.export_id = o.id),
	       (SELECT count(*) FROM export_file ef WHERE ef.export_id = o.id AND ef.state = 'done'),
	       o.last_download_at, o.created_at, o.updated_at
	FROM offline_export o`

func scanDetails(rows *sql.Rows) ([]Detail, error) {
	var out []Detail
	for rows.Next() {
		var d Detail
		var status, scopeType, profileName string
		var scopeMBID, name, errCol string
		if err := rows.Scan(&d.ID, &d.UserID, &name, &scopeType, &scopeMBID, &profileName,
			&status, &errCol, &d.TotalFiles, &d.DoneFiles,
			&d.Downloaded, &d.Created, &d.Updated); err != nil {
			return nil, err
		}
		d.Name, d.ScopeType, d.ScopeMBID, d.ProfileName, d.Status, d.Error =
			name, scopeType, scopeMBID, profileName, status, errCol
		out = append(out, d)
	}
	return out, rows.Err()
}

// authorize resolves ownership: owner-only writes; admins may delete
// any export but read their own like everyone else (exports are
// per-user resources).
func (s *Service) authorize(ctx context.Context, userID int64, admin bool, id int64) error {
	var owner int64
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id FROM offline_export WHERE id = $1`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if owner != userID && !admin {
		return ErrForbidden
	}
	return nil
}

// validate checks scope/profile consistency and existence.
func (s *Service) validate(ctx context.Context, scopeType, scopeMBID, profileName string) error {
	switch scopeType {
	case "all":
		if scopeMBID != "" {
			return fmt.Errorf("%w: scope all takes no mbid", ErrBadScope)
		}
	case "artist", "release_group", "release":
		if scopeMBID == "" {
			return fmt.Errorf("%w: scope %s requires scope_mbid", ErrBadScope, scopeType)
		}
		table := map[string]string{
			"artist": "artist", "release_group": "release_group", "release": "release",
		}[scopeType]
		var one int
		if err := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM `+table+` WHERE mbid = $1`, scopeMBID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s %s", ErrUnknownScope, scopeType, scopeMBID)
		}
	default:
		return fmt.Errorf("%w: unknown scope type %q", ErrBadScope, scopeType)
	}
	var one int
	if err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM transcode_profile WHERE name = $1`, profileName).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrUnknownProfile, profileName)
	}
	return nil
}
