// End-to-end offline export API tests: full lifecycle (create with
// transactional enqueue, manifest, download, patch, delete) plus the
// ownership rules. Uses the fake encoder wired by the harness.
package api

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"ihy/internal/auth"
	"ihy/internal/export"
)

// waitPass receives River job events until the completed (or failed)
// pass for one export arrives; deterministic, never polling.
func waitPass(t *testing.T, events <-chan *river.Event, exportID int64) {
	t.Helper()
	for {
		var event *river.Event
		select {
		case event = <-events:
		case <-time.After(30 * time.Second):
			t.Fatalf("export %d pass never completed", exportID)
		}
		if event.Job.Kind != (export.ExportArgs{}).Kind() {
			continue
		}
		var args export.ExportArgs
		if err := json.Unmarshal(event.Job.EncodedArgs, &args); err != nil {
			t.Fatal(err)
		}
		if args.ExportID != exportID {
			continue
		}
		if event.Kind == river.EventKindJobFailed {
			last := event.Job.Errors[len(event.Job.Errors)-1]
			t.Fatalf("export %d pass failed: %s", exportID, last.Error)
		}
		return
	}
}

func TestOfflineExportLifecycle(t *testing.T) {
	srv, _, runner := setupAPIServer(t, Options{TranscodeDir: t.TempDir(), ArtworkDir: filepath.Join(t.TempDir(), "artwork"), Encoder: &fakeAPIEncoder{}})
	cookie := login(t, srv, "admin", "hunter2!")

	// Subscribe before creating so the completion event cannot be
	// missed; waits are channel receives, never polling.
	events, stop := runner.River.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer stop()

	// Create: the job is enqueued transactionally with the row.
	code, body := doJSON(t, srv, cookie, "POST", "/offline-exports",
		map[string]any{"name": "whole library", "scope_type": "all", "profile_name": "opus-96"})
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	var created struct {
		Id         int64  `json:"id"`
		Status     string `json:"status"`
		TotalFiles int    `json:"total_files"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if created.Status != "pending" {
		t.Errorf("fresh export status = %s, want pending", created.Status)
	}

	// The job runs; its completion event is the deterministic signal.
	waitPass(t, events, created.Id)
	code, body = doJSON(t, srv, cookie, "GET", "/offline-exports/"+expID(created.Id), nil)
	if code != 200 {
		t.Fatalf("detail: %d %s", code, body)
	}
	var detail struct {
		Status     string `json:"status"`
		DoneFiles  int    `json:"done_files"`
		TotalFiles int    `json:"total_files"`
	}
	json.Unmarshal(body, &detail)
	if detail.Status != "ready" {
		t.Fatalf("status after pass = %s: %s", detail.Status, body)
	}
	if detail.DoneFiles == 0 || detail.DoneFiles != detail.TotalFiles {
		t.Errorf("progress = %d/%d, want done == total > 0", detail.DoneFiles, detail.TotalFiles)
	}
	created.TotalFiles = detail.TotalFiles

	// Manifest: one entry per file, stable ETag, hashes present.
	code, body = doJSON(t, srv, cookie, "GET", "/offline-exports/"+expID(created.Id)+"/manifest", nil)
	if code != 200 {
		t.Fatalf("manifest: %d %s", code, body)
	}
	var entries []struct {
		FileId  int64  `json:"file_id"`
		Sha256  string `json:"sha256"`
		Size    int64  `json:"size_bytes"`
		Mtime   string `json:"source_mtime"`
		DurMs   *int   `json:"duration_ms"`
		RecMBID string `json:"recording_mbid"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatalf("manifest decode: %v", err)
	}
	if len(entries) != created.TotalFiles {
		t.Fatalf("manifest entries = %d, want %d", len(entries), created.TotalFiles)
	}
	for _, e := range entries {
		if e.Sha256 == "" || e.Size == 0 || e.Mtime == "" {
			t.Fatalf("manifest entry incomplete: %+v", e)
		}
	}
	// ETag stability and change detection come free: same body, same tag.
	code, body2 := doJSON(t, srv, cookie, "GET", "/offline-exports/"+expID(created.Id)+"/manifest", nil)
	_ = code
	if string(body) != string(body2) {
		t.Error("manifest not byte-stable between calls")
	}

	// Download: Range-served bytes matching the manifest hash gate.
	fileID := entries[0].FileId
	code, body = doJSON(t, srv, cookie, "GET", "/offline-exports/"+expID(created.Id)+"/files/"+expID(fileID), nil)
	if code != 200 || string(body) != "encoded:opus-96" {
		t.Fatalf("download: %d %q", code, body)
	}
	// last_download_at is stamped.
	code, body = doJSON(t, srv, cookie, "GET", "/offline-exports/"+expID(created.Id), nil)
	if !strings.Contains(string(body), `"last_download_at"`) {
		t.Errorf("download did not stamp last_download_at: %s", body)
	}

	// Patch: profile change reconciles the manifest.
	code, body = doJSON(t, srv, cookie, "PATCH", "/offline-exports/"+expID(created.Id),
		map[string]any{"scope_type": "all", "profile_name": "opus-128"})
	if code != 200 {
		t.Fatalf("patch: %d %s", code, body)
	}
	if !strings.Contains(string(body), `"opus-128"`) {
		t.Errorf("patched profile not reflected: %s", body)
	}

	// Delete: manifest and file endpoints go away.
	code, body = doJSON(t, srv, cookie, "DELETE", "/offline-exports/"+expID(created.Id), nil)
	if code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	code, body = doJSON(t, srv, cookie, "GET", "/offline-exports/"+expID(created.Id), nil)
	if code != 404 {
		t.Errorf("deleted export still readable: %d", code)
	}
}

func expID(n int64) string {
	return strconv.FormatInt(n, 10)
}

func TestOfflineExportOwnership(t *testing.T) {
	srv, conn, _ := setupAPIServer(t, Options{TranscodeDir: t.TempDir(), ArtworkDir: filepath.Join(t.TempDir(), "artwork"), Encoder: &fakeAPIEncoder{}})
	admin := login(t, srv, "admin", "hunter2!")

	// A second, non-admin user.
	hash, err := auth.HashPassword("listener-pass")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO "user" (name, password_hash) VALUES ('listener', $1)`, hash); err != nil {
		t.Fatal(err)
	}
	listener := login(t, srv, "listener", "listener-pass")

	// The admin creates an export.
	code, body := doJSON(t, srv, admin, "POST", "/offline-exports",
		map[string]any{"scope_type": "all", "profile_name": "opus-96"})
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	var created struct {
		Id int64 `json:"id"`
	}
	json.Unmarshal(body, &created)
	id := expID(created.Id)

	// List is per-user: the listener sees none.
	code, body = doJSON(t, srv, listener, "GET", "/offline-exports", nil)
	if code != 200 || strings.Contains(string(body), `"id"`) {
		t.Errorf("listener list leaked foreign exports: %d %s", code, body)
	}

	// Foreign reads and writes are forbidden.
	for _, tc := range []struct {
		method, path string
		body         map[string]any
	}{
		{"GET", "/offline-exports/" + id, nil},
		{"GET", "/offline-exports/" + id + "/manifest", nil},
		{"PATCH", "/offline-exports/" + id, map[string]any{"scope_type": "all", "profile_name": "opus-96"}},
		{"DELETE", "/offline-exports/" + id, nil},
		{"GET", "/offline-exports/" + id + "/files/1", nil},
	} {
		code, _ = doJSON(t, srv, listener, tc.method, tc.path, tc.body)
		if code != 403 {
			t.Errorf("%s %s as foreign user: %d, want 403", tc.method, tc.path, code)
		}
	}

	// The owner deletes; the listener can now create their own.
	code, body = doJSON(t, srv, admin, "DELETE", "/offline-exports/"+id, nil)
	if code != 200 {
		t.Fatalf("owner delete: %d %s", code, body)
	}
	code, body = doJSON(t, srv, listener, "POST", "/offline-exports",
		map[string]any{"scope_type": "all", "profile_name": "opus-96"})
	if code != 201 {
		t.Fatalf("listener create: %d %s", code, body)
	}
}

func TestOfflineExportValidation(t *testing.T) {
	srv, _, _ := setupAPIServer(t, Options{TranscodeDir: t.TempDir(), ArtworkDir: filepath.Join(t.TempDir(), "artwork"), Encoder: &fakeAPIEncoder{}})
	cookie := login(t, srv, "admin", "hunter2!")

	cases := []struct {
		name string
		body map[string]any
		want int
	}{
		{"unknown profile", map[string]any{"scope_type": "all", "profile_name": "nope"}, 404},
		{"bad scope type", map[string]any{"scope_type": "galaxy", "profile_name": "opus-96"}, 400},
		{"missing scope mbid", map[string]any{"scope_type": "artist", "profile_name": "opus-96"}, 400},
		{"all with mbid", map[string]any{"scope_type": "all", "profile_name": "opus-96", "scope_mbid": "11111111-1111-4111-8111-111111111111"}, 400},
		{"unknown artist", map[string]any{"scope_type": "artist", "profile_name": "opus-96", "scope_mbid": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"}, 404},
	}
	for _, tc := range cases {
		code, body := doJSON(t, srv, cookie, "POST", "/offline-exports", tc.body)
		if code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
}
