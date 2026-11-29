// Cache database bootstrap. The MusicBrainz HTTP response cache is
// deliberately not schema: it lives in its own database (outside the
// app schema and the migration history) so dev resets and schema folds
// never throw it away, and the resolver re-links from cache hits
// without re-fetching anything upstream. The table shape is owned
// here, bootstrapped with CREATE TABLE IF NOT EXISTS, and carries no
// migration ceremony by construction.
package musicbrainz

import (
	"context"
	"database/sql"
	"fmt"

	"ihy/internal/db"
)

// EnsureCacheDB creates the cache database (when missing) and the
// cache table, and returns a handle to the cache database.
func EnsureCacheDB(ctx context.Context, dsn string) (*sql.DB, error) {
	if err := db.EnsureDatabase(ctx, dsn); err != nil {
		return nil, fmt.Errorf("mb cache database: %w", err)
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("mb cache connect: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS mb_cache (
		    url_hash   bytea PRIMARY KEY,
		    url        text NOT NULL,
		    body       jsonb NOT NULL,
		    fetched_at timestamptz NOT NULL
		)`); err != nil {
		conn.Close()
		return nil, fmt.Errorf("mb cache table: %w", err)
	}
	return conn, nil
}
