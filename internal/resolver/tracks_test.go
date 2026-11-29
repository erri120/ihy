// Hand-seeded real-Postgres tests for the track placement rebuild:
// position parsing, slot contests (winner by path, loser conflict),
// unpositioned files, and rebuild-after-removal. Skips without
// IHY_TEST_DSN.
package resolver

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"ihy/internal/db"
	"ihy/internal/dbtest"
)

func trackTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := dbtest.Server(t)
	if _, err := db.Migrate(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func tExec(t *testing.T, conn *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// seedTrackLib creates the library row over a per-test temp root and
// returns it; test fixture files live only inside it.
func seedTrackLib(t *testing.T, conn *sql.DB) string {
	t.Helper()
	root := t.TempDir()
	tExec(t, conn, `INSERT INTO library (root_path) VALUES ($1)`, root)
	return root
}

func seedTrackGraph(t *testing.T, conn *sql.DB, relMBID, rgMBID string) {
	t.Helper()
	tExec(t, conn, `INSERT INTO release_group (mbid, title, primary_type) VALUES ($1, 'G', 'album')`, rgMBID)
	tExec(t, conn, `INSERT INTO release (mbid, release_group_mbid, title) VALUES ($1, $2, 'R')`, relMBID, rgMBID)
}

func seedTrackRecording(t *testing.T, conn *sql.DB, recMBID, title string) {
	t.Helper()
	tExec(t, conn, `INSERT INTO recording (mbid, title) VALUES ($1, $2)`, recMBID, title)
}

// seedTrackFile inserts a file with the given raw tag map and a
// matching placeholder file inside the library root.
func seedTrackFile(t *testing.T, conn *sql.DB, root, path, relMBID, recMBID, tags string) int64 {
	t.Helper()
	var libID int64
	if err := conn.QueryRow(`SELECT id FROM library LIMIT 1`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	var id int64
	tExec(t, conn, `
		INSERT INTO file (library_id, path, mtime, size_bytes, format, release_mbid, recording_mbid, tags)
		VALUES ($1, $2, now(), 10, 'flac', $3, $4, $5::jsonb) RETURNING id`,
		libID, path, relMBID, recMBID, tags)
	if err := conn.QueryRow(`SELECT id FROM file WHERE path = $1`, path).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, path), make([]byte, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	return id
}

func rebuild(t *testing.T, conn *sql.DB) (tracks, contests int) {
	t.Helper()
	r := &Resolver{db: conn}
	st := &run{r: r}
	if err := st.buildTracks(context.Background()); err != nil {
		t.Fatalf("buildTracks: %v", err)
	}
	if err := conn.QueryRow(`SELECT count(*) FROM track`).Scan(&tracks); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT count(*) FROM conflict WHERE kind = 'track-position'`).Scan(&contests); err != nil {
		t.Fatal(err)
	}
	return tracks, contests
}

func TestTrackRebuildPositions(t *testing.T) {
	conn := trackTestDB(t)
	const (
		rel = "22222222-2222-4222-8222-222222222222"
		rg  = "33333333-3333-4333-8333-333333333333"
		r1  = "44444444-4444-4444-8444-444444444441"
		r2  = "44444444-4444-4444-8444-444444444442"
		r3  = "44444444-4444-4444-8444-444444444443"
		r4  = "44444444-4444-4444-8444-444444444444"
	)
	seedTrackGraph(t, conn, rel, rg)
	root := seedTrackLib(t, conn)
	seedTrackRecording(t, conn, r1, "One")
	seedTrackRecording(t, conn, r2, "Two")
	seedTrackRecording(t, conn, r3, "Three")
	seedTrackRecording(t, conn, r4, "Four")
	seedTrackFile(t, conn, root, "a/03 - One.flac", rel, r1, `{"DISCNUMBER":["1"],"TRACKNUMBER":["3"]}`)
	seedTrackFile(t, conn, root, "a/01 - Two.flac", rel, r2, `{"DISCNUMBER":["1"],"TRACKNUMBER":["1"]}`)
	seedTrackFile(t, conn, root, "a/01 - Three.flac", rel, r3, `{"DISCNUMBER":["2"],"TRACKNUMBER":["1"]}`)
	seedTrackFile(t, conn, root, "a/loose.flac", rel, r4, `{}`)

	tracks, contests := rebuild(t, conn)
	if tracks != 4 || contests != 0 {
		t.Fatalf("tracks=%d contests=%d, want 4/0", tracks, contests)
	}
	// Read-side ordering: discs ascending, positions, unpositioned
	// last by path; a missing disc groups under medium 1.
	rows, err := conn.Query(`
		SELECT coalesce(t.medium_number, 1), t.track_number, f.path
		FROM track t JOIN file f ON f.id = t.file_id
		WHERE t.release_mbid = $1
		ORDER BY (t.track_number IS NULL), coalesce(t.medium_number, 1), t.track_number, f.path`, rel)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type got struct {
		medium int
		track  sql.NullInt32
		path   string
	}
	var order []got
	for rows.Next() {
		var g got
		if err := rows.Scan(&g.medium, &g.track, &g.path); err != nil {
			t.Fatal(err)
		}
		order = append(order, g)
	}
	want := []got{
		{1, sql.NullInt32{Int32: 1, Valid: true}, "a/01 - Two.flac"},
		{1, sql.NullInt32{Int32: 3, Valid: true}, "a/03 - One.flac"},
		{2, sql.NullInt32{Int32: 1, Valid: true}, "a/01 - Three.flac"},
		{1, sql.NullInt32{Valid: false}, "a/loose.flac"},
	}
	if len(order) != len(want) {
		t.Fatalf("order = %+v, want %+v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, order[i], want[i])
		}
	}
}

func TestTrackContestLowestPathWins(t *testing.T) {
	conn := trackTestDB(t)
	const (
		rel = "22222222-2222-4222-8222-222222222222"
		rg  = "33333333-3333-4333-8333-333333333333"
		r1  = "44444444-4444-4444-8444-444444444441"
	)
	seedTrackGraph(t, conn, rel, rg)
	root := seedTrackLib(t, conn)
	seedTrackRecording(t, conn, r1, "One")
	seedTrackFile(t, conn, root, "zz/01 - One.flac", rel, r1, `{"TRACKNUMBER":["1"]}`)
	seedTrackFile(t, conn, root, "aa/01 - One.flac", rel, r1, `{"TRACKNUMBER":["1"]}`)

	tracks, contests := rebuild(t, conn)
	if tracks != 1 || contests != 1 {
		t.Fatalf("tracks=%d contests=%d, want 1/1", tracks, contests)
	}
	// The winner is the lexicographically lowest path.
	var winner string
	if err := conn.QueryRow(`
		SELECT f.path FROM track t JOIN file f ON f.id = t.file_id
		WHERE t.release_mbid = $1`, rel).Scan(&winner); err != nil {
		t.Fatal(err)
	}
	if winner != "aa/01 - One.flac" {
		t.Errorf("winner = %q, want the lowest path", winner)
	}
	// The conflict attaches to the loser, slot key per read grouping.
	var loser, tagValue string
	if err := conn.QueryRow(`
		SELECT f.path, c.tag_value FROM conflict c JOIN file f ON f.id = c.file_id
		WHERE c.kind = 'track-position'`).Scan(&loser, &tagValue); err != nil {
		t.Fatal(err)
	}
	if loser != "zz/01 - One.flac" || tagValue != "1.1" {
		t.Errorf("loser conflict = (%q, %q), want (zz/01 - One.flac, 1.1)", loser, tagValue)
	}
}

func TestTrackContestMissingDiscVsDiscOne(t *testing.T) {
	// A file with DISCNUMBER=1 and one with no DISCNUMBER claim the
	// same read-side slot (medium 1) and must contest.
	conn := trackTestDB(t)
	const (
		rel = "22222222-2222-4222-8222-222222222222"
		rg  = "33333333-3333-4333-8333-333333333333"
		r1  = "44444444-4444-4444-8444-444444444441"
	)
	seedTrackGraph(t, conn, rel, rg)
	root := seedTrackLib(t, conn)
	seedTrackRecording(t, conn, r1, "One")
	seedTrackFile(t, conn, root, "b/01 - One.flac", rel, r1, `{"DISCNUMBER":["1"],"TRACKNUMBER":["1"]}`)
	seedTrackFile(t, conn, root, "a/01 - One.flac", rel, r1, `{"TRACKNUMBER":["1"]}`)

	tracks, contests := rebuild(t, conn)
	if tracks != 1 || contests != 1 {
		t.Fatalf("tracks=%d contests=%d, want 1/1", tracks, contests)
	}
}

func TestTrackRebuildDropsRemovedFiles(t *testing.T) {
	conn := trackTestDB(t)
	const (
		rel = "22222222-2222-4222-8222-222222222222"
		rg  = "33333333-3333-4333-8333-333333333333"
		r1  = "44444444-4444-4444-8444-444444444441"
	)
	seedTrackGraph(t, conn, rel, rg)
	root := seedTrackLib(t, conn)
	seedTrackRecording(t, conn, r1, "One")
	seedTrackFile(t, conn, root, "a/01 - One.flac", rel, r1, `{"TRACKNUMBER":["1"]}`)

	if tracks, _ := rebuild(t, conn); tracks != 1 {
		t.Fatalf("tracks=%d, want 1", tracks)
	}
	tExec(t, conn, `DELETE FROM file WHERE path = 'a/01 - One.flac'`)
	if tracks, _ := rebuild(t, conn); tracks != 0 {
		t.Fatalf("tracks after file removal = %d, want 0", tracks)
	}
}
