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
	defer conn.Close()

	// Repeat: tolerated (the whole point is surviving resets).
	again, err := EnsureCacheDB(context.Background(), dsn)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	again.Close()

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
