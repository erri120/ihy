// Real-Postgres test for the cache database bootstrap: creates the
// database and table, tolerates repeats, and the table is usable.
// Skips without IHY_TEST_DSN.
package musicbrainz

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestEnsureCacheDB(t *testing.T) {
	admin := os.Getenv("IHY_TEST_DSN")
	if admin == "" {
		t.Skip("IHY_TEST_DSN not set; skipping real-PG test")
	}
	dsn := strings.Replace(admin, "/postgres", "/ihy_mb_cache_test", 1)
	conn, err := EnsureCacheDB(context.Background(), dsn)
	if err != nil {
		t.Fatalf("EnsureCacheDB: %v", err)
	}
	t.Cleanup(func() {
		conn.Close()
		adminConn, err := sql.Open("pgx", admin)
		if err != nil {
			return
		}
		defer adminConn.Close()
		adminConn.Exec(`DROP DATABASE IF EXISTS ihy_mb_cache_test`)
	})

	// Repeat: tolerated (the whole point is surviving resets).
	again, err := EnsureCacheDB(context.Background(), dsn)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	again.Close()

	// Start from a known-empty table: the DB may predate this run.
	if _, err := conn.Exec(`DELETE FROM mb_cache`); err != nil {
		t.Fatalf("clear cache: %v", err)
	}
	if _, err := conn.Exec(
		`INSERT INTO mb_cache (url_hash, url, body, fetched_at)
		 VALUES ('aa', '/x', '{}', now())`); err != nil {
		t.Fatalf("insert into cache: %v", err)
	}
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM mb_cache`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("cache rows = %d, want 1", n)
	}
	if _, err := sql.Open("pgx", admin+"/postgres"); err != nil {
		t.Fatal(err)
	}
}
