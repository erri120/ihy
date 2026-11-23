// Package export implements durable offline exports (docs/STREAMING.md
// phase 3): a River worker that transcodes a scope of the library into
// a content-addressed store, plus the store itself.
//
// Store files are named <key>.<container> with the same content key as
// the transcode cache (source path | mtime | profile), so identical
// outputs exist once no matter how many exports or users reference
// them. Reference rows live in export_file; the sweep deletes store
// files no row references. Rows are inserted in transcoding state
// BEFORE the encode renames its output into place, so the sweep can
// never race an in-flight encode.
package export

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"ihy/internal/transcode"
)

// Store owns the export output directory.
type Store struct {
	dir string
}

// NewStore creates the export directory.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("export store dir %s: %w", dir, err)
	}
	return &Store{dir: dir}, nil
}

// Names returns the final output path and the in-progress temp path
// for a content key and container.
func (s *Store) Names(key, container string) (out, part string) {
	return filepath.Join(s.dir, key+"."+container), filepath.Join(s.dir, key+".part")
}

// OutputKey builds the content key for one source and profile; the
// scheme matches the transcode cache so identities agree.
func OutputKey(srcPath string, mtime time.Time, p transcode.Profile) string {
	return transcode.WarmItem{SrcPath: srcPath, Mtime: mtime, Profile: p}.Key()
}

// Sweep deletes store files not referenced by any export_file row (any
// state: transcoding rows pin their upcoming output). A missing
// directory is not an error.
func (s *Store) Sweep(ctx context.Context, db *sql.DB) error {
	referenced := map[string]bool{}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT output_key FROM export_file`)
	if err != nil {
		return fmt.Errorf("export sweep: %w", err)
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return fmt.Errorf("export sweep: %w", err)
		}
		referenced[key] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("export sweep: %w", err)
	}

	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("export sweep: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() || referenced[e.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("export sweep: remove %s: %w", e.Name(), err)
		}
	}
	return nil
}

// hashFile streams a file's SHA-256 and size.
func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
