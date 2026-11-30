// End-to-end resolver test: scan the fixture library, resolve it
// offline against the recorded MusicBrainz replays, and pin the
// decided graph and UX properties.
//
// Requires a real Postgres (IHY_TEST_DSN) and the fixture library
// (IHY_FIXTURE_DIR); runs in `make test-e2e`.
package resolver

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"go.senan.xyz/taglib"

	"ihy/internal/artwork"
	"ihy/internal/db"
	"ihy/internal/dbtest"
	"ihy/internal/musicbrainz"
	"ihy/internal/scanner"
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

func setup(t *testing.T) *sql.DB {
	t.Helper()
	fixtureDir := os.Getenv("IHY_FIXTURE_DIR")
	if fixtureDir == "" {
		t.Skip("IHY_FIXTURE_DIR not set; skipping resolver e2e test")
	}
	dsn := dbtest.Server(t)
	if _, err := db.Migrate(dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close() })

	res, err := scanner.Scan(context.Background(), conn, fixtureDir, taglib.ReadTags, testStore(t), taglib.ReadImage)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if res.Added == 0 {
		t.Fatalf("scan added nothing: %+v", res)
	}

	rt, err := musicbrainz.NewReplayTransport(filepath.Join("..", "musicbrainz", "testdata", "replays"))
	if err != nil {
		t.Fatalf("open replays: %v", err)
	}
	client := musicbrainz.NewClient(musicbrainz.DefaultBaseURL, "test", rt)
	r := New(conn, client)
	out, err := r.Resolve(context.Background())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if out.NotFound > 0 {
		t.Logf("resolve skipped %d stale MBIDs", out.NotFound)
	}
	if out.Artists == 0 || out.Recordings == 0 || out.Works == 0 {
		t.Fatalf("resolve produced an empty graph: %+v", out)
	}
	return conn
}

// replayClient builds the real client over the recorded fixture
// corpus, the same way the harness does.
func replayClient(t *testing.T) *musicbrainz.Client {
	t.Helper()
	rt, err := musicbrainz.NewReplayTransport(filepath.Join("..", "musicbrainz", "testdata", "replays"))
	if err != nil {
		t.Fatalf("open replays: %v", err)
	}
	return musicbrainz.NewClient(musicbrainz.DefaultBaseURL, "test", rt)
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// MMXX: the album is credited to the renamed artist; 257ers appears
// only as a track performer and must show up as "featured".
func TestMMXXPrimaryAndFeatured(t *testing.T) {
	db := setup(t)
	const ec = "cf075492-d880-4afc-b87b-d6b03e33dacc"
	const rg = "ec1698d1-5811-4803-9cc3-68666934ea23"

	// Primary artist: RG-level credit for Electric Callboy, canonical
	// name intact (never rewritten to the tag name).
	var name string
	if err := db.QueryRow(`SELECT name FROM artist WHERE mbid = $1`, ec).Scan(&name); err != nil {
		t.Fatalf("artist row: %v", err)
	}
	if name != "Electric Callboy" {
		t.Errorf("canonical artist name = %q, want Electric Callboy (MB wins)", name)
	}
	if n := count(t, db, `SELECT count(*) FROM credit WHERE subject_type='release_group' AND subject_mbid=$1 AND artist_mbid=$2 AND role='artist-credit'`, rg, ec); n == 0 {
		t.Error("no primary-artist credit row for Electric Callboy on MMXX release-group")
	}

	// Featured: 257ers has recording-level credits on the album.
	const f257ers = "ae667c89-4be1-4100-bb44-39bcfbe9cc28"
	if n := count(t, db, `SELECT count(*) FROM credit c JOIN file f ON f.recording_mbid = c.subject_mbid
		WHERE f.release_mbid IN (SELECT mbid FROM release WHERE release_group_mbid = $1)
		AND c.artist_mbid = $2`, rg, f257ers); n == 0 {
		t.Error("257ers has no track-level credit on MMXX")
	}

	// Renamed artist: the dated alias must exist (display choice).
	if n := count(t, db, `SELECT count(*) FROM alias WHERE entity_type='artist' AND entity_mbid=$1
		AND name='Eskimo Callboy' AND end_date IS NOT NULL`, ec); n == 0 {
		t.Error("historical alias 'Eskimo Callboy' missing")
	}
}

// The VA compilation must resolve without VA anywhere in the data.
func TestVACompilationHasNoVA(t *testing.T) {
	db := setup(t)
	const va = "89ad4ac3-39f7-470e-963a-56509c546377"
	const rg = "ea4c5330-a526-405e-8fb5-3698d7680d91"

	if n := count(t, db, `SELECT count(*) FROM artist WHERE mbid = $1`, va); n != 0 {
		t.Error("VA pseudo-artist was inserted into artist")
	}
	if n := count(t, db, `SELECT count(*) FROM credit WHERE artist_mbid = $1`, va); n != 0 {
		t.Error("VA appears in credit rows")
	}
	if n := count(t, db, `SELECT count(*) FROM credit WHERE subject_type='release_group' AND subject_mbid=$1 AND role='artist-credit'`, rg); n != 0 {
		t.Error("VA release-group must have no primary-artist credits")
	}
	if n := count(t, db, `SELECT count(*) FROM release WHERE release_group_mbid = $1`, rg); n == 0 {
		t.Error("VA compilation release missing")
	}
	// Work-level grouping: ten covers of one work must all link.
	if n := count(t, db, `SELECT count(DISTINCT rw.recording_mbid) FROM recording_work rw
		WHERE rw.work_mbid = '748bbd7d-a800-49a5-8579-a18e11b6ccfd'`); n < 8 {
		t.Errorf("only %d recordings linked to the 千本桜 work, want >= 8", n)
	}
}

// Standalone recording: file linked to recording, no release.
func TestStandaloneRecording(t *testing.T) {
	db := setup(t)
	const rec = "7c75d292-1c56-46c5-a1d8-ecfa6f13ce1c"

	var rel, fileCount interface{}
	var nFiles int
	if err := db.QueryRow(`SELECT release_mbid, count(*) FROM file WHERE recording_mbid = $1 GROUP BY release_mbid`, rec).Scan(&rel, &nFiles); err != nil {
		t.Fatalf("standalone file row: %v", err)
	}
	if rel != nil {
		t.Error("standalone recording file must not link to a release")
	}
	if n := count(t, db, `SELECT count(*) FROM recording WHERE mbid = $1`, rec); n != 1 {
		t.Error("standalone recording missing from graph")
	}
	if n := count(t, db, `SELECT count(*) FROM credit WHERE subject_type='recording' AND subject_mbid=$1`, rec); n == 0 {
		t.Error("standalone recording has no credits (Turbo/GUMI)")
	}
	_ = fileCount
}

// Search UX property: English work title and recording alias surface
// the Japanese-titled recordings.
func TestSearchUX(t *testing.T) {
	db := setup(t)

	find := func(q string) []string {
		rows, err := db.Query(`
			SELECT title FROM recording, websearch_to_tsquery('simple', $1) query
			WHERE search_vector @@ query`, q)
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}

	hits := find("Peaceful Sleep")
	if len(hits) == 0 {
		t.Error("searching 'Peaceful Sleep' found nothing; alias search broken")
	}
	hits = find("Weight of the World")
	if len(hits) == 0 {
		t.Error("searching 'Weight of the World' found nothing; work-title search broken")
	}
	hits = find("穏ヤカナ眠リ")
	if len(hits) == 0 {
		t.Error("searching the raw Japanese title found nothing")
	}
}

// Conflict policy: tags say "Eskimo Callboy", MB canonical is
// "Electric Callboy"; the delta must be recorded, not silently used.
func TestConflictsRecorded(t *testing.T) {
	db := setup(t)
	if n := count(t, db, `SELECT count(*) FROM conflict WHERE kind='artist-name' AND tag_value='Eskimo Callboy' AND mb_value='Electric Callboy'`); n == 0 {
		t.Error("Eskimo Callboy vs Electric Callboy conflict not recorded")
	}
}

// The graph is file-backed: entities exist because a file references
// them, and the last file going away takes the entity and its
// dependents with it.
func TestPruneAfterFileRemoval(t *testing.T) {
	db := setup(t)

	// The release backed by the fewest files, plus what exists only
	// through those files.
	var relMBID string
	var rgMBID string
	var rgReleases int
	if err := db.QueryRow(`
		SELECT f.release_mbid, r.release_group_mbid,
		       (SELECT count(*) FROM release r2 WHERE r2.release_group_mbid = r.release_group_mbid)
		FROM file f JOIN release r ON r.mbid = f.release_mbid
		GROUP BY f.release_mbid, r.release_group_mbid
		ORDER BY count(*) LIMIT 1`).Scan(&relMBID, &rgMBID, &rgReleases); err != nil {
		t.Fatalf("file-backed release: %v", err)
	}
	var recordings []string
	rows, err := db.Query(`SELECT DISTINCT recording_mbid FROM file WHERE release_mbid = $1`, relMBID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			t.Fatal(err)
		}
		recordings = append(recordings, m)
	}
	rows.Close()
	if len(recordings) == 0 {
		t.Fatal("release has no recordings via files")
	}

	// A stale conflict row must not block the file deletion: the FK
	// to file cascades.
	var fileID int64
	if err := db.QueryRow(`SELECT id FROM file WHERE release_mbid = $1 LIMIT 1`, relMBID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conflict (file_id, kind, tag_value, mb_value) VALUES ($1, 'recording-title', 'tag value', 'mb value')`, fileID); err != nil {
		t.Fatal(err)
	}

	// Simulate the scanner noticing the files are gone.
	if _, err := db.Exec(`DELETE FROM file WHERE release_mbid = $1`, relMBID); err != nil {
		t.Fatalf("delete files: %v (conflict FK must not block this)", err)
	}

	rt, err := musicbrainz.NewReplayTransport(filepath.Join("..", "musicbrainz", "testdata", "replays"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := New(db, musicbrainz.NewClient(musicbrainz.DefaultBaseURL, "test", rt)).Resolve(context.Background())
	if err != nil {
		t.Fatalf("re-resolve: %v", err)
	}
	if out.Pruned.Releases == 0 || out.Pruned.Recordings == 0 {
		t.Errorf("prune counts = %+v, want releases and recordings pruned", out.Pruned)
	}

	// The release and its recordings are gone.
	if n := count(t, db, `SELECT count(*) FROM release WHERE mbid = $1`, relMBID); n != 0 {
		t.Error("unbacked release survived pruning")
	}
	for _, m := range recordings {
		if n := count(t, db, `SELECT count(*) FROM recording WHERE mbid = $1`, m); n != 0 {
			t.Errorf("recording %s survived pruning", m)
		}
	}
	// The release-group goes too when it lost its last release.
	if rgReleases == 1 {
		if n := count(t, db, `SELECT count(*) FROM release_group WHERE mbid = $1`, rgMBID); n != 0 {
			t.Error("release-group without releases survived pruning")
		}
	}
	// The stale conflict row went with its file.
	if n := count(t, db, `SELECT count(*) FROM conflict WHERE file_id = $1`, fileID); n != 0 {
		t.Error("conflict row survived its file")
	}

	// The invariant: nothing in the graph is unbacked.
	if n := count(t, db, `SELECT count(*) FROM release r WHERE NOT EXISTS (SELECT 1 FROM file f WHERE f.release_mbid = r.mbid)`); n != 0 {
		t.Errorf("%d releases without files", n)
	}
	if n := count(t, db, `SELECT count(*) FROM recording rec WHERE NOT EXISTS (SELECT 1 FROM file f WHERE f.recording_mbid = rec.mbid)`); n != 0 {
		t.Errorf("%d recordings without files", n)
	}
}

// Pruning is idempotent: a resolve pass over an intact library prunes
// nothing.
func TestPruneIsIdempotent(t *testing.T) {
	db := setup(t)
	rt, err := musicbrainz.NewReplayTransport(filepath.Join("..", "musicbrainz", "testdata", "replays"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := New(db, musicbrainz.NewClient(musicbrainz.DefaultBaseURL, "test", rt)).Resolve(context.Background())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	p := out.Pruned
	if p.Releases+p.Recordings+p.Groups+p.Works+p.Artists != 0 {
		t.Errorf("second resolve pruned %+v over an intact library", p)
	}
}

// flakyFetcher wraps a real fetcher and fails one MBID with a
// transient error, as the live client does after exhausting retries
// against a 503ing MusicBrainz.
type flakyFetcher struct {
	musicbrainz.Fetcher
	fail  musicbrainz.MBID
	calls chan musicbrainz.MBID
}

var _ Fetcher = (*flakyFetcher)(nil)

func (f *flakyFetcher) Recording(ctx context.Context, mbid musicbrainz.MBID) (musicbrainz.Recording, error) {
	if mbid == f.fail {
		f.calls <- mbid
		return musicbrainz.Recording{}, fmt.Errorf("%w: 503 Service Unavailable (test)", musicbrainz.ErrTransient)
	}
	return f.Fetcher.Recording(ctx, mbid)
}

// A transient upstream failure skips the lookup and degrades the pass
// instead of aborting it: the rest of the graph still lands, the
// skipped entity is counted, and the run reports success (the next
// pass re-fetches it, since failures are never cached).
func TestTransientLookupDegradesGracefully(t *testing.T) {
	conn := setup(t)

	// A control run first: full graph over the replay corpus, so the
	// degraded run can be compared against it.
	want, err := New(conn, replayClient(t)).Resolve(context.Background())
	if err != nil {
		t.Fatalf("control resolve: %v", err)
	}

	// Pick the first recording MBID the files reference and make it
	// fail. The wrapper delegates everything else to the real client.
	var victim musicbrainz.MBID
	if err := conn.QueryRow(
		`SELECT recording_mbid FROM file WHERE recording_mbid IS NOT NULL LIMIT 1`,
	).Scan(&victim); err != nil {
		t.Fatal(err)
	}
	calls := make(chan musicbrainz.MBID, 1)
	flaky := &flakyFetcher{
		Fetcher: replayClient(t),
		fail:    victim,
		calls:   calls,
	}
	out, err := New(conn, flaky).Resolve(context.Background())
	if err != nil {
		t.Fatalf("resolve must degrade, not abort: %v", err)
	}
	if out.Transient != 1 {
		t.Errorf("Transient = %d, want 1", out.Transient)
	}
	if got := <-calls; got != victim {
		t.Errorf("failing lookup = %s, want %s", got, victim)
	}
	if out.Recordings != want.Recordings-1 {
		t.Errorf("Recordings = %d, want %d (one short)", out.Recordings, want.Recordings-1)
	}
	if out.Artists == 0 || out.Works == 0 {
		t.Errorf("rest of the graph must still land: %+v", out)
	}
}

// Upstream payloads may carry the same alias twice (same name and
// locale, different type); one ON CONFLICT DO UPDATE statement cannot
// affect the same row twice. putAliases must dedupe on the conflict
// key, and the write must be idempotent across passes.
func TestPutAliasesDedupesConflictKeys(t *testing.T) {
	conn := setup(t)
	r := New(conn, replayClient(t))
	mbid := musicbrainz.MBID("83e71a21-caf7-4e48-8ff7-6512d51e88a3")
	aliases := []musicbrainz.Alias{
		{Name: "Dup"},
		{Name: "Dup", Type: "search hint"}, // same key: dropped
		{Name: "Dup", Locale: "fi"},        // distinct key: kept
	}
	n, err := r.putAliases(context.Background(), "artist", mbid, aliases)
	if err != nil {
		t.Fatalf("putAliases: %v", err)
	}
	if n != 2 {
		t.Errorf("rows = %d, want 2", n)
	}
	// Repeat pass: the conflict update keeps the count stable.
	n, err = r.putAliases(context.Background(), "artist", mbid, aliases)
	if err != nil {
		t.Fatalf("repeat putAliases: %v", err)
	}
	if n != 2 {
		t.Errorf("repeat rows = %d, want 2", n)
	}
	if got := count(t, conn, `SELECT count(*) FROM alias WHERE entity_mbid = $1::uuid`, string(mbid)); got != 2 {
		t.Errorf("alias rows in db = %d, want 2", got)
	}
}

// labellessRelease wraps a fetcher and appends a catalog-less label
// link to one release's payload, the shape every digital release has.
type labellessRelease struct {
	musicbrainz.Fetcher
	target musicbrainz.MBID
}

var _ Fetcher = (*labellessRelease)(nil)

func (f *labellessRelease) Release(ctx context.Context, mbid musicbrainz.MBID) (musicbrainz.Release, error) {
	rel, err := f.Fetcher.Release(ctx, mbid)
	if err != nil || mbid != f.target {
		return rel, err
	}
	rel.LabelInfo = append(rel.LabelInfo, musicbrainz.LabelInfo{
		Label: &musicbrainz.LabelRef{
			MBID: musicbrainz.MBID("00000000-0000-4000-8000-000000000001"),
			Name: "Digital Only",
		},
	})
	return rel, nil
}

// A release label without a catalog number (digital releases) must
// link with NULL catalog_number, not violate the not-null constraint
// a plain PK would have implied. The write is idempotent across
// passes via the coalesced unique index.
func TestReleaseLabelWithoutCatalogNumber(t *testing.T) {
	conn := setup(t)
	var target musicbrainz.MBID
	if err := conn.QueryRow(
		`SELECT release_mbid FROM file WHERE release_mbid IS NOT NULL LIMIT 1`,
	).Scan(&target); err != nil {
		t.Fatal(err)
	}
	newResolver := func() *Resolver {
		return New(conn, &labellessRelease{Fetcher: replayClient(t), target: target})
	}
	if _, err := newResolver().Resolve(context.Background()); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := count(t, conn, `SELECT count(*) FROM release_label
		WHERE release_mbid = $1::uuid AND catalog_number IS NULL`, string(target)); got != 1 {
		t.Fatalf("null-catalog label rows = %d, want 1", got)
	}
	// Second pass: the coalesced unique index absorbs the repeat.
	if _, err := newResolver().Resolve(context.Background()); err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if got := count(t, conn, `SELECT count(*) FROM release_label
		WHERE release_mbid = $1::uuid AND catalog_number IS NULL`, string(target)); got != 1 {
		t.Errorf("null-catalog label rows after repeat = %d, want 1", got)
	}
}
