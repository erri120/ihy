// End-to-end release endpoint test over the fixture library: mediums,
// ordered tracklist with stream URLs and display names, the contested
// flag, and the 404 path.
package api

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseEndpoint(t *testing.T) {
	srv, conn, _ := setupAPIServer(t, Options{TranscodeDir: t.TempDir(), ArtworkDir: filepath.Join(t.TempDir(), "artwork"), Encoder: &fakeAPIEncoder{}})
	cookie := login(t, srv, "admin", "hunter2!")

	// A release with resolved files (the fixtures are Picard-tagged,
	// so the rebuild produces positioned rows).
	var relMBID string
	if err := conn.QueryRow(`
		SELECT release_mbid FROM file WHERE release_mbid IS NOT NULL
		GROUP BY release_mbid HAVING count(*) > 1 LIMIT 1`).Scan(&relMBID); err != nil {
		t.Fatalf("file-backed release: %v", err)
	}

	code, body := doJSON(t, srv, cookie, "GET", "/releases/"+relMBID, nil)
	if code != 200 {
		t.Fatalf("release: %d %s", code, body)
	}
	var detail struct {
		Mbid    string `json:"mbid"`
		Title   string `json:"title"`
		Date    string `json:"date"`
		Mediums []struct {
			Number int `json:"number"`
			Tracks []struct {
				Position  *int   `json:"position"`
				Recording string `json:"recording_mbid"`
				Name      string `json:"name"`
				Stream    struct {
					Url    string `json:"url"`
					Format string `json:"format"`
				} `json:"stream"`
				Contested bool `json:"contested"`
			} `json:"tracks"`
		} `json:"mediums"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if detail.Mbid != relMBID || detail.Title == "" {
		t.Fatalf("release header = %+v", detail)
	}
	if len(detail.Mediums) == 0 || len(detail.Mediums[0].Tracks) == 0 {
		t.Fatalf("empty tracklist: %s", body)
	}

	// Positions ascending within the medium, each with a stream.
	lastPos := 0
	for i, tr := range detail.Mediums[0].Tracks {
		if tr.Position == nil {
			continue // unpositioned: ordered last
		}
		if *tr.Position <= lastPos && i > 0 {
			t.Errorf("position %d after %d: tracklist out of order", *tr.Position, lastPos)
		}
		lastPos = *tr.Position
	}
	for _, med := range detail.Mediums {
		for _, tr := range med.Tracks {
			if !strings.HasPrefix(tr.Stream.Url, "/stream/files/") {
				t.Errorf("track %q has no stream url: %+v", tr.Name, tr)
			}
			if tr.Name == "" || tr.Recording == "" {
				t.Errorf("track missing name/recording: %+v", tr)
			}
			if tr.Contested {
				t.Errorf("fixture library must have no contested slots: %+v", tr)
			}
		}
	}

	// Unknown release: 404 with an error body.
	code, body = doJSON(t, srv, cookie, "GET", "/releases/aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", nil)
	if code != 404 || !strings.Contains(string(body), `"error"`) {
		t.Errorf("unknown release: %d %s", code, body)
	}
}
