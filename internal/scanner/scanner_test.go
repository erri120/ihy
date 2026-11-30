package scanner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"go.senan.xyz/taglib"

	"ihy/internal/artwork"
	"ihy/internal/db"
	"ihy/internal/dbtest"
)

// testStore builds an artwork store in a throwaway directory.
func testStore(t *testing.T) *artwork.Store {
	t.Helper()
	st, err := artwork.NewStore(filepath.Join(t.TempDir(), "artwork"))
	if err != nil {
		t.Fatalf("artwork store: %v", err)
	}
	return st
}

// fakeTags pretends to be a tag reader for a few known files.
func fakeTags(path string) (map[string][]string, error) {
	switch filepath.Base(path) {
	case "a.flac":
		return map[string][]string{"ARTISTS": {"Eskimo Callboy"}, "TITLE": {"Hypa Hypa"}}, nil
	case "b.mp3":
		return map[string][]string{"ARTISTS": {"Turbo", "GUMI"}}, nil
	case "x.flac":
		return map[string][]string{"TITLE": {"Disc track"}}, nil
	default:
		return nil, errors.New("unreadable tags")
	}
}

// writePNG writes a real one-color PNG into the library and returns
// its bytes (a stand-in for a cover image).
func writePNG(t *testing.T, root, rel string, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 40, 40))
	for x := 0; x < 40; x++ {
		for y := 0; y < 40; y++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// shaOf hashes picture bytes the way the store names them.
func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// noPictures is a PictureReader for libraries without embedded art.
func noPictures(string) ([]byte, error) { return nil, nil }

// embeddedFake returns the same picture bytes for every file.
func embeddedFake(png []byte) PictureReader {
	return func(string) ([]byte, error) { return png, nil }
}

// folderArtSHA reads one folder_art row's picked sha.
func folderArtSHA(t *testing.T, db *sql.DB, dir string) string {
	t.Helper()
	var sha string
	if err := db.QueryRow(`SELECT artwork_sha FROM folder_art WHERE dir_path = $1`, dir).Scan(&sha); err != nil {
		t.Fatalf("folder art %q: %v", dir, err)
	}
	return sha
}

// TestFolderArtPickAndLifecycle pins the front pick (exact base name
// over suffixed variants, non-back over back) and the row lifecycle
// (updated when the front disappears, deleted when no image is left).
func TestFolderArtPickAndLifecycle(t *testing.T) {
	conn := openDB(t)
	root := t.TempDir()
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(root, "a.flac"), []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	cover := writePNG(t, root, "cover.png", color.RGBA{R: 1, G: 1, B: 1, A: 255})
	variant1 := writePNG(t, root, "cover (1).png", color.RGBA{R: 2, G: 2, B: 2, A: 255})
	writePNG(t, root, "cover-back.png", color.RGBA{R: 3, G: 3, B: 3, A: 255})

	res, err := Scan(ctx, conn, root, fakeTags, testStore(t), noPictures)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.FolderArt != 1 {
		t.Fatalf("folder art rows = %d, want 1", res.FolderArt)
	}
	if got := folderArtSHA(t, conn, "."); got != shaOf(cover) {
		t.Errorf("front pick = %s, want the exact cover.png", got[:12])
	}

	// Unchanged second scan: no rows rewritten.
	res, err = Scan(ctx, conn, root, fakeTags, testStore(t), noPictures)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if res.FolderArt != 0 {
		t.Errorf("second scan rewrote %d rows, want 0", res.FolderArt)
	}

	// The exact front disappears: the next-ranked non-back variant
	// becomes the pick (the back cover stays outranked).
	if err := os.Remove(filepath.Join(root, "cover.png")); err != nil {
		t.Fatal(err)
	}
	res, err = Scan(ctx, conn, root, fakeTags, testStore(t), noPictures)
	if err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if got := folderArtSHA(t, conn, "."); got != shaOf(variant1) {
		t.Errorf("front pick = %s, want the non-back variant", got[:12])
	}

	// All candidate images gone: the row leaves the table.
	for _, name := range []string{"cover (1).png", "cover-back.png"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Scan(ctx, conn, root, fakeTags, testStore(t), noPictures); err != nil {
		t.Fatalf("fourth scan: %v", err)
	}
	var count int
	if err := conn.QueryRow(`SELECT count(*) FROM folder_art`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("folder_art rows after images removed: %d, want 0", count)
	}
}

// TestFolderArtParentDirectory: multi-disc sets keep cover.jpg at the
// set root; the parent of an audio directory is an art directory.
func TestFolderArtParentDirectory(t *testing.T) {
	conn := openDB(t)
	root := t.TempDir()
	ctx := context.Background()

	if err := os.MkdirAll(filepath.Join(root, "Disc 1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Disc 1", "x.flac"), []byte("xxx"), 0o644); err != nil {
		t.Fatal(err)
	}
	cover := writePNG(t, root, "cover.png", color.RGBA{R: 9, G: 9, B: 9, A: 255})

	if _, err := Scan(ctx, conn, root, fakeTags, testStore(t), noPictures); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if got := folderArtSHA(t, conn, "."); got != shaOf(cover) {
		t.Error("set-root cover not picked for the parent directory")
	}
	var count int
	if err := conn.QueryRow(`SELECT count(*) FROM folder_art WHERE dir_path = 'Disc 1'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Error("folder_art row for a directory without images")
	}
}

// TestEmbeddedPicture: the file's own embedded picture lands in the
// store and the file row; a re-scan without pictures clears it.
func TestEmbeddedPicture(t *testing.T) {
	conn := openDB(t)
	root := t.TempDir()
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(root, "a.flac"), []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	png := writePNG(t, root, "unused.png", color.Black) // written but never a folder candidate
	os.Remove(filepath.Join(root, "unused.png"))

	_, err := Scan(ctx, conn, root, fakeTags, testStore(t), embeddedFake(png))
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	var artSHA sql.NullString
	if err := conn.QueryRow(`SELECT artwork_sha FROM file WHERE path = 'a.flac'`).Scan(&artSHA); err != nil {
		t.Fatal(err)
	}
	if !artSHA.Valid || artSHA.String != shaOf(png) {
		t.Fatalf("file artwork_sha = %v, want %s", artSHA, shaOf(png)[:12])
	}
	var count int
	if err := conn.QueryRow(`SELECT count(*) FROM artwork WHERE sha256 = $1`, artSHA.String).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("artwork row missing")
	}

	// The picture goes away: the mtime moves, the column clears.
	touch(t, filepath.Join(root, "a.flac"))
	if _, err := Scan(ctx, conn, root, fakeTags, testStore(t), noPictures); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if err := conn.QueryRow(`SELECT artwork_sha FROM file WHERE path = 'a.flac'`).Scan(&artSHA); err != nil {
		t.Fatal(err)
	}
	if artSHA.Valid {
		t.Errorf("artwork_sha survived a picture-less re-scan: %v", artSHA)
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

func touch(t *testing.T, path string) {
	t.Helper()
	now := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

func fileRow(t *testing.T, db *sql.DB, path string) (format string, size int64, tags map[string][]string) {
	t.Helper()
	var raw []byte
	err := db.QueryRow(`SELECT format, size_bytes, tags FROM file WHERE path = $1`, path).Scan(&format, &size, &raw)
	if err != nil {
		t.Fatalf("file row %q: %v", path, err)
	}
	if err := json.Unmarshal(raw, &tags); err != nil {
		t.Fatalf("decode tags: %v", err)
	}
	return format, size, tags
}

func TestScanWalksReadsAndSyncs(t *testing.T) {
	conn := openDB(t)
	root := t.TempDir()

	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.flac", "aaa")
	write("nested/b.mp3", "bbb")
	write("notes.txt", "not audio")

	ctx := context.Background()
	res, err := Scan(ctx, conn, root, fakeTags, testStore(t), taglib.ReadImage)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Added != 2 || res.Updated != 0 || res.Unchanged != 0 || res.TagErrors != 0 {
		t.Fatalf("first scan: %+v, want added=2", res)
	}
	format, size, tags := fileRow(t, conn, "a.flac")
	if format != "flac" || size != 3 {
		t.Errorf("a.flac row wrong: format=%q size=%d", format, size)
	}
	if got := tags["ARTISTS"]; len(got) != 1 || got[0] != "Eskimo Callboy" {
		t.Errorf("a.flac tags = %v", got)
	}
	_, _, bTags := fileRow(t, conn, "nested/b.mp3")
	if got := bTags["ARTISTS"]; len(got) != 2 || got[1] != "GUMI" {
		t.Errorf("multi-valued tag lost: %v", got)
	}

	// Second scan: nothing changed.
	res, err = Scan(ctx, conn, root, fakeTags, testStore(t), taglib.ReadImage)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if res.Unchanged != 2 || res.Updated != 0 || res.Added != 0 {
		t.Fatalf("second scan: %+v, want unchanged=2", res)
	}

	// Change b.mp3 (mtime moves), remove a.flac.
	touch(t, filepath.Join(root, "nested/b.mp3"))
	os.Remove(filepath.Join(root, "a.flac"))
	res, err = Scan(ctx, conn, root, fakeTags, testStore(t), taglib.ReadImage)
	if err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if res.Updated != 1 || res.Removed != 1 || res.Unchanged != 0 {
		t.Fatalf("third scan: %+v, want updated=1 removed=1", res)
	}
	var count int
	if err := conn.QueryRow(`SELECT count(*) FROM file`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("file rows after third scan: %d, want 1", count)
	}
}

// The real TagLib reader must preserve multi-valued tags and unicode
// text from the user's fixture library (IHY_FIXTURE_DIR).
func TestDefaultTagReaderOnFixtures(t *testing.T) {
	fixtureDir := os.Getenv("IHY_FIXTURE_DIR")
	if fixtureDir == "" {
		t.Skip("IHY_FIXTURE_DIR not set; skipping fixture test")
	}

	multiValue, nonASCII := 0, 0
	err := filepath.WalkDir(fixtureDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(strings.ToLower(p), ".flac") {
			return nil
		}
		tags, err := taglib.ReadTags(p)
		if err != nil {
			return err
		}
		if len(tags["ARTISTS"]) > 1 {
			multiValue++
		}
		for _, v := range tags["ARTIST"] {
			for _, r := range v {
				if r > 0x2E80 { // CJK range: proves unicode survives the WASM round-trip
					nonASCII++
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk fixtures: %v", err)
	}
	if multiValue < 2 {
		t.Errorf("multi-valued ARTISTS found in %d files, want >= 2; multi-value support is broken", multiValue)
	}
	if nonASCII == 0 {
		t.Error("no unicode artist names found; the fixtures contain Japanese names")
	}
}
