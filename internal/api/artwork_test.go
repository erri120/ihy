// End-to-end artwork endpoint test over the fixture library: the
// resolver's pick serves as derived JPEGs with immutable caching, the
// payloads carry the artwork URLs, and misses 404 into the UI's
// placeholder path.
package api

import (
	"bytes"
	"encoding/json"
	"image"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/riverqueue/river"

	"ihy/internal/artwork"
)

func TestArtworkEndpoint(t *testing.T) {
	artDir := filepath.Join(t.TempDir(), "artwork")
	srv, conn, _ := setupAPIServer(t, Options{TranscodeDir: t.TempDir(), ArtworkDir: artDir, Encoder: &fakeAPIEncoder{}})
	cookie := login(t, srv, "admin", "hunter2!")

	// The fixture library carries folder art; the resolver picked it.
	var sha, source string
	if err := conn.QueryRow(`SELECT artwork_sha, source FROM release_artwork LIMIT 1`).Scan(&sha, &source); err != nil {
		t.Skipf("fixtures resolved without artwork: %v", err)
	}
	if source != "folder" && source != "embedded" {
		t.Fatalf("release_artwork source = %q", source)
	}

	get := func(path string, extra func(*http.Request)) (int, http.Header, []byte) {
		t.Helper()
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.AddCookie(cookie)
		if extra != nil {
			extra(req)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, raw
	}

	// The small thumbnail: a JPEG at or below the token size, ETagged.
	code, header, raw := get("/artwork/"+sha+"/small", nil)
	if code != 200 {
		t.Fatalf("GET small: %d %s", code, raw)
	}
	if got := header.Get("Content-Type"); got != "image/jpeg" {
		t.Errorf("content type = %q", got)
	}
	etag := header.Get("ETag")
	if etag == "" {
		t.Fatal("no ETag on a sha-keyed response")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "jpeg" {
		t.Fatalf("small decode: %v %s", err, format)
	}
	if cfg.Width > 250 {
		t.Errorf("small is %dpx wide, want <= 250", cfg.Width)
	}

	// Conditional request: a matching ETag answers 304.
	code, _, _ = get("/artwork/"+sha+"/small", func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if code != http.StatusNotModified {
		t.Errorf("If-None-Match: %d, want 304", code)
	}

	// Clamping: a request above the artwork's largest derived size
	// serves the largest available rung's bytes.
	var maxPx int
	if err := conn.QueryRow(`SELECT max_px FROM artwork WHERE sha256 = $1`, sha).Scan(&maxPx); err != nil {
		t.Fatal(err)
	}
	if maxPx < artwork.Large.Px() {
		st, err := artwork.NewStore(artDir)
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(st.Path(sha, artwork.Clamp(artwork.Large, maxPx)))
		if err != nil {
			t.Fatal(err)
		}
		_, _, got := get("/artwork/"+sha+"/large", nil)
		if !bytes.Equal(got, want) {
			t.Errorf("large above max_px served different bytes than the clamped rung")
		}
	}

	// The release payload carries the artwork URLs; the release-group
	// payload carries a group-level pick.
	var relMBID string
	if err := conn.QueryRow(`SELECT release_mbid FROM release_artwork LIMIT 1`).Scan(&relMBID); err != nil {
		t.Fatal(err)
	}
	code, _, raw = get("/releases/"+relMBID, nil)
	if code != 200 {
		t.Fatalf("GET release: %d %s", code, raw)
	}
	var detail map[string]any
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	art, ok := detail["artwork"].(map[string]any)
	if !ok || art["sha"] != sha {
		t.Fatalf("release payload artwork = %v, want sha %s", detail["artwork"], sha[:12])
	}
	for _, token := range []string{"small", "medium", "large"} {
		want := "/artwork/" + sha + "/" + token
		if art[token] != want {
			t.Errorf("artwork[%s] = %v, want %s", token, art[token], want)
		}
	}

	// Misses: unknown sha and malformed path values 404.
	code, _, raw = get("/artwork/"+strings.Repeat("a", 64)+"/small", nil)
	if code != 404 {
		t.Errorf("unknown sha: %d %s, want 404", code, raw)
	}
	code, _, _ = get("/artwork/not-a-sha/small", nil)
	if code != 404 {
		t.Errorf("malformed sha: %d, want 404", code)
	}
	code, _, _ = get("/artwork/"+sha+"/giant", nil)
	if code != 404 {
		t.Errorf("unknown token: %d, want 404", code)
	}

	// Unauthenticated requests stay out (same middleware as the API).
	resp, err := http.Get(srv.URL + "/artwork/" + sha + "/small")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated artwork: %d, want 401", resp.StatusCode)
	}
}

// The offline export's artwork ledger: releases in scope contribute
// their cover rows, reconciled on re-run.
func TestExportArtworkLedger(t *testing.T) {
	srv, conn, runner := setupAPIServer(t, Options{TranscodeDir: t.TempDir(), ArtworkDir: filepath.Join(t.TempDir(), "artwork"), Encoder: &fakeAPIEncoder{}})
	cookie := login(t, srv, "admin", "hunter2!")

	var relMBID, sha string
	if err := conn.QueryRow(`
		SELECT ra.release_mbid, ra.artwork_sha FROM release_artwork ra LIMIT 1`).Scan(&relMBID, &sha); err != nil {
		t.Skipf("fixtures resolved without artwork: %v", err)
	}

	// Subscribe before creating so the completion event cannot be
	// missed.
	events, stop := runner.River.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer stop()

	// Create a release-scoped export (transactionally enqueued) and
	// wait for the pass: the manifest's artwork ledger must contain
	// the release's cover in both bundle sizes.
	body := `{"scope_type":"release","scope_mbid":"` + relMBID + `","profile_name":"opus-128"}`
	req, _ := http.NewRequest("POST", srv.URL+"/offline-exports", bytes.NewReader([]byte(body)))
	req.AddCookie(cookie)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("create export: %d %s", resp.StatusCode, raw)
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	waitPass(t, events, created.ID)

	var rows int
	if err := conn.QueryRow(`
		SELECT count(*) FROM export_artwork
		WHERE export_id = $1 AND artwork_sha = $2`, created.ID, sha).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Errorf("export_artwork rows = %d, want 2 (small and medium)", rows)
	}
}
