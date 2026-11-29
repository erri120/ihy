// Real-Postgres test for EnsureDatabase: creates the named database,
// tolerates repeats, and refuses names that are not simple
// identifiers. Skips without IHY_TEST_DSN.
package db

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestEnsureDatabase(t *testing.T) {
	admin := os.Getenv("IHY_TEST_DSN")
	if admin == "" {
		t.Skip("IHY_TEST_DSN not set; skipping real-PG test")
	}
	testDSN := strings.Replace(admin, "/postgres", "/ihy_ensure_test", 1)
	conn, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if err := EnsureDatabase(context.Background(), testDSN); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Repeat: tolerated.
	if err := EnsureDatabase(context.Background(), testDSN); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	var n int
	if err := conn.QueryRow(
		`SELECT count(*) FROM pg_database WHERE datname = 'ihy_ensure_test'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pg_database count = %d, want 1", n)
	}
	if _, err := conn.Exec(`DROP DATABASE ihy_ensure_test`); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureDatabaseRejectsBadNames(t *testing.T) {
	admin := os.Getenv("IHY_TEST_DSN")
	if admin == "" {
		t.Skip("IHY_TEST_DSN not set; skipping real-PG test")
	}
	for _, dsn := range []string{
		admin + "/",                  // no database
		admin + "/ihy-dev",           // dash: not a simple identifier
		admin + "/ihy; DROP TABLE x", // injection attempt
	} {
		if err := EnsureDatabase(context.Background(), dsn); err == nil {
			t.Errorf("EnsureDatabase(%q) accepted a non-simple name", dsn)
		}
	}
}
