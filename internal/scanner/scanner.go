// Package scanner walks read-only library roots and records the files
// it finds together with their raw tags.
//
// The library is immutable input: the scanner only reads (WalkDir does
// lstat-only traversal, tags are read non-destructively). The raw tag
// map is stored as evidence; linking files into the graph is the
// resolver's job, not the scanner's. Artwork is extracted on the same
// pass (embedded pictures, Picard-style folder images) and reduced to
// derived thumbnails in the artwork store; the library is never
// written.
package scanner

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.senan.xyz/taglib"

	"ihy/internal/artwork"
)

// TagReader reads the raw tag map of an audio file. Production uses
// the TagLib WASM build (pure Go, no cgo); tests can inject fakes.
type TagReader func(path string) (map[string][]string, error)

// DefaultTagReader reads tags via go-taglib, preserving multi-valued
// tags as multiple entries per key.
func DefaultTagReader(path string) (map[string][]string, error) {
	return taglib.ReadTags(path)
}

// PictureReader reads the embedded picture bytes of an audio file;
// empty bytes mean the file carries no picture (taglib's contract).
type PictureReader func(path string) ([]byte, error)

// DefaultPictureReader reads the first embedded picture via go-taglib.
var DefaultPictureReader PictureReader = taglib.ReadImage

// folderArtRe matches the local cover art filenames Picard writes
// (cover.jpg, folder.png, albumart-front.jpg, ...), case-insensitive:
// real libraries carry both cases.
var folderArtRe = regexp.MustCompile(`(?i)^(?:cover|folder|albumart)(.*)\.(?:jpe?g|png|gif|tiff?|webp)$`)

var audioExts = map[string]bool{
	".flac": true, ".mp3": true, ".ogg": true, ".opus": true,
	".m4a": true, ".m4b": true, ".wav": true, ".wma": true,
	".aiff": true, ".aif": true,
}

// Result summarizes one scan pass over a library root.
type Result struct {
	Added     int
	Updated   int
	Removed   int
	Unchanged int
	TagErrors int
	FolderArt int // folder art rows written this pass
	ArtErrors int // picture extraction or persistence failures, non-fatal
}

// existingFile is the scanner-owned slice of a file row.
type existingFile struct {
	mtime time.Time
	size  int64
}

// Scan walks root, reads tags (and artwork) for new or changed audio
// files, and upserts file and folder-art rows. It never writes to the
// library.
func Scan(ctx context.Context, db *sql.DB, root string, readTags TagReader, store *artwork.Store, readPicture PictureReader) (Result, error) {
	var res Result

	libID, err := upsertLibrary(ctx, db, root)
	if err != nil {
		return res, fmt.Errorf("register library root: %w", err)
	}

	existing, err := loadExisting(ctx, db, libID)
	if err != nil {
		return res, fmt.Errorf("load existing files: %w", err)
	}

	type record struct {
		rel    string
		mtime  time.Time
		size   int64
		format string
	}
	var records []record
	seen := map[string]bool{}
	// audioDirs is every directory holding audio; artCands collects
	// folder-art candidates by directory, keyed by the image's dir.
	audioDirs := map[string]bool{}
	artCands := map[string][]artCandidate{}

	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("walk %s: %w", p, err)
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			res.TagErrors++
			log.Printf("scanner: stat %s: %v", p, err)
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return fmt.Errorf("rel path for %s: %w", p, err)
		}
		dir := filepath.Dir(rel)
		ext := strings.ToLower(filepath.Ext(p))
		if audioExts[ext] {
			records = append(records, record{
				rel:    rel,
				mtime:  info.ModTime().Truncate(time.Microsecond),
				size:   info.Size(),
				format: strings.TrimPrefix(ext, "."),
			})
			seen[rel] = true
			audioDirs[dir] = true
			return nil
		}
		if folderArtRe.MatchString(filepath.Base(p)) {
			artCands[dir] = append(artCands[dir], artCandidate{
				abs:   p,
				mtime: info.ModTime().Truncate(time.Microsecond),
			})
		}
		return nil
	})
	if err != nil {
		return res, err
	}

	for _, r := range records {
		if e, ok := existing[r.rel]; ok && e.mtime.Equal(r.mtime) && e.size == r.size {
			res.Unchanged++
			continue
		}
		tags, err := readTags(filepath.Join(root, r.rel))
		if err != nil {
			res.TagErrors++
			log.Printf("scanner: read tags %s: %v", r.rel, err)
			continue
		}
		// Embedded artwork: extracted on the same pass, reduced to
		// derived thumbnails. Failure is non-fatal: the file row
		// lands with artwork_sha NULL, like a file without a picture.
		var artSHA string
		picture, err := readPicture(filepath.Join(root, r.rel))
		if err != nil {
			res.ArtErrors++
			log.Printf("scanner: read picture %s: %v", r.rel, err)
		}
		if len(picture) > 0 {
			sha, err := store.Persist(ctx, db, picture)
			if err != nil {
				res.ArtErrors++
				log.Printf("scanner: persist picture %s: %v", r.rel, err)
			} else {
				artSHA = sha
			}
		}
		if err := upsertFile(ctx, db, libID, r.rel, r.mtime, r.size, r.format, tags, artSHA); err != nil {
			return res, fmt.Errorf("upsert %s: %w", r.rel, err)
		}
		if _, ok := existing[r.rel]; ok {
			res.Updated++
		} else {
			res.Added++
		}
	}

	for rel := range existing {
		if seen[rel] {
			continue
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM file WHERE library_id = $1 AND path = $2`, libID, rel); err != nil {
			return res, fmt.Errorf("delete %s: %w", rel, err)
		}
		res.Removed++
	}

	res.FolderArt, err = syncFolderArt(ctx, db, libID, audioDirs, artCands, store)
	if err != nil {
		return res, fmt.Errorf("folder art: %w", err)
	}
	return res, nil
}

// RunAll scans every given library root sequentially in the calling
// goroutine. Intended to be started in the background right after
// boot so startup never blocks on a large library. Later triggers
// (schedule, web UI) enqueue the same work as River jobs. After all
// roots, the artwork store is swept: entries whose file, folder, and
// release references are all gone (deleted files, replaced pictures)
// leave the store.
func RunAll(ctx context.Context, db *sql.DB, roots []string, readTags TagReader, store *artwork.Store, readPicture PictureReader) {
	for _, root := range roots {
		if _, err := os.Stat(root); err != nil {
			log.Printf("scanner: library root %s unavailable: %v", root, err)
			continue
		}
		res, err := Scan(ctx, db, root, readTags, store, readPicture)
		if err != nil {
			log.Printf("scanner: scan %s failed: %v", root, err)
			continue
		}
		log.Printf("scanner: %s: %d added, %d updated, %d removed, %d unchanged, %d tag errors, %d folder art, %d art errors",
			root, res.Added, res.Updated, res.Removed, res.Unchanged, res.TagErrors, res.FolderArt, res.ArtErrors)
	}
	if n, err := store.Sweep(ctx, db); err != nil {
		log.Printf("artwork sweep: %v", err)
	} else if n > 0 {
		log.Printf("artwork sweep: removed %d unreferenced entries", n)
	}
}

func upsertLibrary(ctx context.Context, db *sql.DB, root string) (int64, error) {
	var id int64
	err := db.QueryRowContext(ctx, `
		INSERT INTO library (root_path) VALUES ($1)
		ON CONFLICT (root_path) DO UPDATE SET active = true
		RETURNING id`, root).Scan(&id)
	return id, err
}

func loadExisting(ctx context.Context, db *sql.DB, libID int64) (map[string]existingFile, error) {
	rows, err := db.QueryContext(ctx, `SELECT path, mtime, size_bytes FROM file WHERE library_id = $1`, libID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]existingFile{}
	for rows.Next() {
		var path string
		var e existingFile
		if err := rows.Scan(&path, &e.mtime, &e.size); err != nil {
			return nil, err
		}
		out[path] = e
	}
	return out, rows.Err()
}

// upsertFile only touches scanner-owned columns; release_mbid and
// recording_mbid belong to the resolver and are left alone on re-scan.
// artwork_sha is scanner-owned (the file's own embedded picture, NULL
// when the file has none or extraction failed).
func upsertFile(ctx context.Context, db *sql.DB, libID int64, rel string, mtime time.Time, size int64, format string, tags map[string][]string, artSHA string) error {
	raw, err := json.Marshal(tags)
	if err != nil {
		return fmt.Errorf("encode tags: %w", err)
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO file (library_id, path, mtime, size_bytes, format, tags, artwork_sha)
		VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''))
		ON CONFLICT (path) DO UPDATE SET
			library_id  = EXCLUDED.library_id,
			mtime       = EXCLUDED.mtime,
			size_bytes  = EXCLUDED.size_bytes,
			format      = EXCLUDED.format,
			tags        = EXCLUDED.tags,
			artwork_sha = EXCLUDED.artwork_sha`,
		libID, rel, mtime, size, format, raw, artSHA)
	return err
}

// artCandidate mirrors the walk-time candidate (mirrored here so
// syncFolderArt does not carry closures).
type artCandidate struct {
	abs   string
	mtime time.Time
}

// syncFolderArt upserts one folder_art row per directory that holds
// audio or is the parent of one (multi-disc sets put cover.jpg at the
// set root), picking the directory's front image; rows whose image
// vanished or whose directory lost its audio are deleted. Returns the
// number of rows written this pass.
func syncFolderArt(ctx context.Context, db *sql.DB, libID int64, audioDirs map[string]bool, cands map[string][]artCandidate, store *artwork.Store) (int, error) {
	// Directories whose art is a candidate: audio dirs and their
	// parents. A parent of "." is "." (filepath.Dir is idempotent
	// there), so the guard prevents no-op loops.
	artDirs := map[string]bool{}
	for dir := range audioDirs {
		artDirs[dir] = true
		if parent := filepath.Dir(dir); parent != dir {
			artDirs[parent] = true
		}
	}

	existing, err := loadFolderArt(ctx, db, libID)
	if err != nil {
		return 0, fmt.Errorf("load folder art: %w", err)
	}

	written := 0
	kept := map[string]bool{}
	for dir := range artDirs {
		list := cands[dir]
		if len(list) == 0 {
			continue // no image, no row
		}
		pick := pickFront(list)
		if row, ok := existing[dir]; ok && row.mtime.Equal(pick.mtime) {
			kept[dir] = true
			continue
		}
		full, err := os.ReadFile(pick.abs)
		if err != nil {
			log.Printf("scanner: read folder art %s: %v", pick.abs, err)
			continue
		}
		sha, err := store.Persist(ctx, db, full)
		if err != nil {
			log.Printf("scanner: persist folder art %s: %v", pick.abs, err)
			continue
		}
		if _, err := db.ExecContext(ctx, `
			INSERT INTO folder_art (library_id, dir_path, artwork_sha, mtime)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (library_id, dir_path) DO UPDATE SET
				artwork_sha = EXCLUDED.artwork_sha,
				mtime       = EXCLUDED.mtime`,
			libID, dir, sha, pick.mtime); err != nil {
			return written, fmt.Errorf("upsert folder art %s: %w", dir, err)
		}
		written++
		kept[dir] = true
	}

	// Rows whose image is gone (or the directory stopped holding
	// audio) leave the table.
	for dir := range existing {
		if kept[dir] {
			continue
		}
		if _, err := db.ExecContext(ctx,
			`DELETE FROM folder_art WHERE library_id = $1 AND dir_path = $2`, libID, dir); err != nil {
			return written, fmt.Errorf("delete folder art %s: %w", dir, err)
		}
	}
	return written, nil
}

// pickFront chooses the folder image that represents a directory:
// exact base name (no suffix) first ("cover.jpg" over
// "cover-back.jpg"), then suffixed names that are not back covers,
// then lexicographic for what remains. Heuristic, deterministic.
func pickFront(list []artCandidate) artCandidate {
	return slices.MinFunc(list, func(a, b artCandidate) int {
		if c := rankFront(a.abs) - rankFront(b.abs); c != 0 {
			return c
		}
		return strings.Compare(a.abs, b.abs)
	})
}

// rankFront sorts by Picard's suffix conventions: no suffix outranks
// any, a suffix that is not "back" outranks one that is.
func rankFront(path string) int {
	m := folderArtRe.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return 2
	}
	switch suffix := strings.ToLower(m[1]); {
	case suffix == "":
		return 0
	case !strings.Contains(suffix, "back"):
		return 1
	default:
		return 2
	}
}

type folderArtRow struct {
	sha   string
	mtime time.Time
}

func loadFolderArt(ctx context.Context, db *sql.DB, libID int64) (map[string]folderArtRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT dir_path, artwork_sha, mtime FROM folder_art WHERE library_id = $1`, libID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]folderArtRow{}
	for rows.Next() {
		var dir, sha string
		var row folderArtRow
		if err := rows.Scan(&dir, &sha, &row.mtime); err != nil {
			return nil, err
		}
		row.sha = sha
		out[dir] = row
	}
	return out, rows.Err()
}
