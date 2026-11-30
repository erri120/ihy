// Package artwork derives album art thumbnails from extracted picture
// bytes and stores them content-addressed.
//
// The library is immutable input: pictures are read from audio files
// (taglib's embedded-image API) and from folder images. Only derived
// thumbnails are written, to the artwork store, named by the sha256 of
// the full-size bytes; the full-size bytes themselves are never
// persisted. The artwork store keeps derived images only
// (docs/architecture.md, the artwork deployment mount).
package artwork

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// Token names a derived size in URLs. Sizes are our own choice
// (small 250 / medium 500 / large 1000, the Cover Art Archive's common
// tiers as a familiar yardstick); the CSS slot sizes they serve live
// in tokens.css.
type Token string

const (
	Small  Token = "small"  // cover-s/m rows, 1x album cards
	Medium Token = "medium" // cover-l/xl, 2x album cards
	Large  Token = "large"  // full-screen and 3x clients
)

// Px is the derived size of one token.
func (t Token) Px() int {
	for _, r := range rungs {
		if r.token == t {
			return r.px
		}
	}
	return 0
}

// Clamp is the token actually served for a request: the requested one
// when a rung at or below the artwork's largest derived size exists,
// else the largest available (never upscale). A maxPx of 0 (unknown)
// serves the request as asked.
func Clamp(t Token, maxPx int) Token {
	if t.Px() == 0 || maxPx <= 0 || t.Px() <= maxPx {
		return t
	}
	for _, r := range rungs {
		if r.px <= maxPx {
			return r.token
		}
	}
	return Small // always produced, clamped to the source
}

// Bundle is the token set offline exports include: small for row
// surfaces, medium for album pages. Large stays server-only: it is
// full-screen poster territory offline mode does not need.
var Bundle = []Token{Small, Medium}

// rung is one step of the derive ladder. Small is always produced,
// clamped to the source's own dimensions; larger rungs are skipped
// when the source is smaller (never upscale). Largest first: the
// first produced rung is the master.
type rung struct {
	token Token
	px    int
}

var rungs = []rung{{Large, 1000}, {Medium, 500}, {Small, 250}}

// quality is the JPEG encode quality for every derived file (one
// format everywhere: see the package comment).
const quality = 85

// Store is the content-addressed artwork store: one directory per
// sha256, one JPEG per token. Derived data is regenerable by
// re-extraction but durable: it is swept only when nothing references
// the sha anymore, never by TTL.
type Store struct {
	dir string
}

// NewStore creates the store directory if missing.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("artwork store: %w", err)
	}
	return &Store{dir: dir}, nil
}

// Path is the derived JPEG for one sha and token.
func (s *Store) Path(sha string, t Token) string {
	return filepath.Join(s.dir, sha, "cover-"+string(t)+".jpg")
}

// Persist derives the rungs for the full-size picture bytes, writes
// them content-addressed, and upserts the artwork row. It returns the
// sha256 that names the derived files. Idempotent: each rung is
// written only when its file is missing (identical bytes imply
// identical output), so crashes mid-derive self-heal and repeated
// pictures across an album's files reuse one entry.
func (s *Store) Persist(ctx context.Context, db *sql.DB, full []byte) (string, error) {
	if len(full) == 0 {
		return "", fmt.Errorf("artwork: no picture bytes")
	}
	sum := sha256.Sum256(full)
	sha := hex.EncodeToString(sum[:])

	src, err := decode(full)
	if err != nil {
		return "", err
	}
	srcMax := max(src.Bounds().Dx(), src.Bounds().Dy())

	var master image.Image
	for _, r := range rungs {
		var img image.Image
		if r.token == Small && srcMax <= r.px {
			// Small is the floor: it always exists, clamped to the
			// source's own dimensions (flattened, re-encoded).
			img = scale(src, src.Bounds().Dx(), src.Bounds().Dy())
		} else {
			img = deriveRung(src, r.px) // nil when it would upscale
		}
		if img == nil {
			continue
		}
		if err := s.writeRung(sha, r.token, img); err != nil {
			return "", err
		}
		if master == nil {
			master = img
		}
	}
	if master == nil {
		return "", fmt.Errorf("artwork: no rung produced for %dpx source", srcMax)
	}

	b := master.Bounds()
	total := int64(0)
	for _, r := range rungs {
		if fi, err := os.Stat(s.Path(sha, r.token)); err == nil {
			total += fi.Size()
		}
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO artwork (sha256, format, width, height, bytes, max_px)
		VALUES ($1, 'jpeg', $2, $3, $4, $5)
		ON CONFLICT (sha256) DO UPDATE SET
			format = EXCLUDED.format,
			width  = EXCLUDED.width,
			height = EXCLUDED.height,
			bytes  = EXCLUDED.bytes,
			max_px = EXCLUDED.max_px`,
		sha, b.Dx(), b.Dy(), total, max(b.Dx(), b.Dy()))
	if err != nil {
		return "", fmt.Errorf("artwork: persist row: %w", err)
	}
	return sha, nil
}

// Sweep removes content-addressed entries nothing references anymore:
// files lost their artwork_sha, directories their folder_art row,
// releases their pick, exports their manifest rows. The disk is the
// source of truth (crashes can leave orphan directories); rows are
// deleted with their directory. Returns the number of removed entries.
func (s *Store) Sweep(ctx context.Context, db *sql.DB) (int, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, fmt.Errorf("artwork sweep: read store: %w", err)
	}
	removed := 0
	for _, e := range entries {
		if !e.IsDir() || !isSHA256(e.Name()) {
			continue
		}
		sha := e.Name()
		var refs int
		err := db.QueryRowContext(ctx, `
			SELECT count(*) FROM (
				SELECT 1 FROM file WHERE artwork_sha = $1
				UNION ALL SELECT 1 FROM folder_art WHERE artwork_sha = $1
				UNION ALL SELECT 1 FROM release_artwork WHERE artwork_sha = $1
				UNION ALL SELECT 1 FROM export_artwork WHERE artwork_sha = $1
			) refs`, sha).Scan(&refs)
		if err != nil {
			return removed, fmt.Errorf("artwork sweep: %w", err)
		}
		if refs > 0 {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.dir, sha)); err != nil {
			return removed, fmt.Errorf("artwork sweep: remove %s: %w", sha, err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM artwork WHERE sha256 = $1`, sha); err != nil {
			return removed, fmt.Errorf("artwork sweep: delete row: %w", err)
		}
		removed++
	}
	return removed, nil
}

// decode registers every input format the library can contain (gif,
// jpeg, png in the stdlib; tiff, webp in x/image) and decodes the
// first frame; animated gifs decode to their first frame.
func decode(full []byte) (image.Image, error) {
	src, _, err := image.Decode(bytes.NewReader(full))
	if err != nil {
		return nil, fmt.Errorf("artwork: decode picture: %w", err)
	}
	return src, nil
}

// deriveRung downscales src so its longer side is target, returning
// nil when that would upscale. Factors above 2x go through
// progressive halving first: one long step aliases on fine detail
// (cover text), halving keeps the filter honest. The final scale
// computes its exact target dimensions from the original aspect, so
// the halving's rounding never drifts into the output size.
func deriveRung(src image.Image, target int) image.Image {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	if target >= max(w, h) {
		return nil
	}
	var tw, th int
	if w >= h {
		tw, th = target, max(1, h*target/w)
	} else {
		tw, th = max(1, w*target/h), target
	}
	cur := src
	for max(cur.Bounds().Dx(), cur.Bounds().Dy()) > 2*target {
		cw, ch := cur.Bounds().Dx(), cur.Bounds().Dy()
		cur = scale(cur, (cw+1)/2, (ch+1)/2)
	}
	if cw, ch := cur.Bounds().Dx(), cur.Bounds().Dy(); cw == tw && ch == th {
		return cur
	}
	return scale(cur, tw, th)
}

// scale resamples src to the given size with CatmullRom, flattened
// onto white: JPEG has no alpha, and album art is an opaque square
// raster in practice.
func scale(src image.Image, w, h int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	return dst
}

// writeRung encodes one rung atomically: temp file, rename onto the
// final name, so a crash never leaves a truncated derived file.
func (s *Store) writeRung(sha string, t Token, img image.Image) error {
	dir := filepath.Join(s.dir, sha)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("artwork: create entry: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("artwork: temp file: %w", err)
	}
	name := tmp.Name()
	if err := jpeg.Encode(tmp, img, &jpeg.Options{Quality: quality}); err != nil {
		tmp.Close()
		os.Remove(name)
		return fmt.Errorf("artwork: encode %s: %w", t, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("artwork: close %s: %w", t, err)
	}
	if err := os.Rename(name, s.Path(sha, t)); err != nil {
		os.Remove(name)
		return fmt.Errorf("artwork: rename %s: %w", t, err)
	}
	return nil
}

// IsSHA256 reports whether s looks like a content sha256.
func IsSHA256(s string) bool { return isSHA256(s) }

func isSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
