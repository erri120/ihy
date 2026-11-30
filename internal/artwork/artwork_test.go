// Artwork tests: the derive ladder is pure Go and runs anywhere; the
// store tests need Postgres (the artwork row) and run in make test-e2e.
package artwork

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"ihy/internal/db"
	"ihy/internal/dbtest"
)

// solidPNG encodes a w x h single-color PNG (a stand-in for an
// extracted full-size picture).
func solidPNG(t *testing.T, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func dims(img image.Image) (int, int) { return img.Bounds().Dx(), img.Bounds().Dy() }

// TestDeriveRungLadder pins the size rules: the longer side hits the
// rung exactly, aspect is preserved, extreme factors go through
// progressive halving, and nothing ever upscales.
func TestDeriveRungLadder(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 2000, 1500))
	if w, h := dims(deriveRung(src, 1000)); w != 1000 || h != 750 {
		t.Errorf("large: %dx%d, want 1000x750", w, h)
	}
	if w, h := dims(deriveRung(src, 500)); w != 500 || h != 375 {
		t.Errorf("medium: %dx%d, want 500x375", w, h)
	}
	if w, h := dims(deriveRung(src, 250)); w != 250 || h != 187 {
		t.Errorf("small: %dx%d, want 250x187", w, h)
	}

	// A tall portrait cover keeps its aspect.
	src = image.NewRGBA(image.Rect(0, 0, 1500, 3000))
	if w, h := dims(deriveRung(src, 500)); w != 250 || h != 500 {
		t.Errorf("portrait: %dx%d, want 250x500", w, h)
	}

	// Extreme factor: progressive halving must land exactly on the
	// rung (and not alias into a wrong size).
	src = image.NewRGBA(image.Rect(0, 0, 5000, 4000))
	if w, h := dims(deriveRung(src, 250)); w != 250 || h != 200 {
		t.Errorf("halved: %dx%d, want 250x200", w, h)
	}

	// Never upscale.
	src = image.NewRGBA(image.Rect(0, 0, 400, 300))
	for _, px := range []int{500, 1000} {
		if img := deriveRung(src, px); img != nil {
			t.Errorf("rung %d upscaled a 400px source", px)
		}
	}
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := dbtest.Server(t)
	if _, err := db.Migrate(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func testStore(t *testing.T) *Store {
	t.Helper()
	st, err := NewStore(filepath.Join(t.TempDir(), "artwork"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return st
}

// TestPersistRungsAndRow: a large source derives all three rungs, the
// row records the master facts, and re-persisting the same bytes is a
// no-op with the same sha.
func TestPersistRungsAndRow(t *testing.T) {
	conn := openDB(t)
	st := testStore(t)
	ctx := context.Background()

	full := solidPNG(t, 2000, 1500, color.RGBA{R: 200, G: 30, B: 30, A: 255})
	sha, err := st.Persist(ctx, conn, full)
	if err != nil {
		t.Fatalf("persist: %v", err)
	}
	want := sha256.Sum256(full)
	if sha != hex.EncodeToString(want[:]) {
		t.Fatalf("sha = %s, want %x", sha, want)
	}

	var format string
	var w, h, maxPx int
	var total int64
	if err := conn.QueryRow(`SELECT format, width, height, max_px, bytes FROM artwork WHERE sha256 = $1`, sha).
		Scan(&format, &w, &h, &maxPx, &total); err != nil {
		t.Fatalf("artwork row: %v", err)
	}
	if format != "jpeg" || w != 1000 || h != 750 || maxPx != 1000 {
		t.Errorf("row = %s %dx%d max=%d, want jpeg 1000x750 max=1000", format, w, h, maxPx)
	}
	if total <= 0 {
		t.Errorf("bytes = %d, want the derived files' total size", total)
	}

	// Every produced rung exists and decodes as JPEG at the right size.
	for _, r := range []struct {
		token  Token
		w, h   int
		exists bool
	}{{Large, 1000, 750, true}, {Medium, 500, 375, true}, {Small, 250, 187, true}} {
		path := st.Path(sha, r.token)
		if !r.exists {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("%s should not exist", r.token)
			}
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", r.token, err)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("decode %s: %v", r.token, err)
		}
		if format != "jpeg" {
			t.Errorf("%s format = %s, want jpeg", r.token, format)
		}
		if cfg.Width != r.w || cfg.Height != r.h {
			t.Errorf("%s = %dx%d, want %dx%d", r.token, cfg.Width, cfg.Height, r.w, r.h)
		}
	}

	// Idempotent: same bytes again, same sha, no error, files intact.
	sha2, err := st.Persist(ctx, conn, full)
	if err != nil || sha2 != sha {
		t.Fatalf("re-persist: sha=%s err=%v", sha2, err)
	}
}

// TestPersistSmallSource: a source below the ladder is stored as-is at
// small only, never upscaled; max_px records the real ceiling.
func TestPersistSmallSource(t *testing.T) {
	conn := openDB(t)
	st := testStore(t)
	ctx := context.Background()

	sha, err := st.Persist(ctx, conn, solidPNG(t, 200, 200, color.White))
	if err != nil {
		t.Fatalf("persist: %v", err)
	}
	var w, h, maxPx int
	if err := conn.QueryRow(`SELECT width, height, max_px FROM artwork WHERE sha256 = $1`, sha).
		Scan(&w, &h, &maxPx); err != nil {
		t.Fatalf("row: %v", err)
	}
	if w != 200 || h != 200 || maxPx != 200 {
		t.Errorf("row = %dx%d max=%d, want 200x200 max=200", w, h, maxPx)
	}
	for _, r := range []struct {
		token  Token
		exists bool
	}{{Small, true}, {Medium, false}, {Large, false}} {
		_, err := os.Stat(st.Path(sha, r.token))
		exists := err == nil
		if exists != r.exists {
			t.Errorf("%s exists=%v, want %v", r.token, exists, r.exists)
		}
	}
}

// TestSweepRemovesUnreferenced: an entry stays while any reference
// (here: a file row) points at it, and leaves with its row when the
// reference is gone.
func TestSweepRemovesUnreferenced(t *testing.T) {
	conn := openDB(t)
	st := testStore(t)
	ctx := context.Background()

	sha, err := st.Persist(ctx, conn, solidPNG(t, 800, 800, color.Black))
	if err != nil {
		t.Fatalf("persist: %v", err)
	}
	if _, err := conn.Exec(`INSERT INTO library (root_path) VALUES ('/tmp/lib')`); err != nil {
		t.Fatal(err)
	}
	var libID int64
	if err := conn.QueryRow(`SELECT id FROM library`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`
		INSERT INTO file (library_id, path, mtime, size_bytes, format, tags, artwork_sha)
		VALUES ($1, 'a.flac', now(), 1, 'flac', '{}', $2)`, libID, sha); err != nil {
		t.Fatal(err)
	}
	n, err := st.Sweep(ctx, conn)
	if err != nil || n != 0 {
		t.Fatalf("sweep with reference: removed=%d err=%v", n, err)
	}
	if _, err := os.Stat(st.Path(sha, Small)); err != nil {
		t.Fatalf("referenced entry removed: %v", err)
	}
	if _, err := conn.Exec(`DELETE FROM file`); err != nil {
		t.Fatal(err)
	}
	n, err = st.Sweep(ctx, conn)
	if err != nil || n != 1 {
		t.Fatalf("sweep after delete: removed=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(st.dir, sha)); !os.IsNotExist(err) {
		t.Errorf("entry dir still on disk")
	}
	var count int
	if err := conn.QueryRow(`SELECT count(*) FROM artwork`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("artwork rows left: %d", count)
	}
}
