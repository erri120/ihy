// Database bootstrap: creating the database named by a DSN when it is
// missing. Used for the app database and for auxiliary stores (the
// MusicBrainz cache lives outside the app schema so dev resets and
// schema folds never re-trigger upstream fetches).
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// validName matches the identifiers we are willing to interpolate into
// CREATE DATABASE; config-supplied names are refused otherwise.
var validName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// EnsureDatabase creates the database named by the DSN when missing.
// Postgres has no CREATE DATABASE IF NOT EXISTS and no placeholders in
// CREATE DATABASE, so the name is validated and interpolated; a
// duplicate creation (two instances racing) is tolerated.
func EnsureDatabase(ctx context.Context, dsn string) error {
	name, err := DatabaseName(dsn)
	if err != nil {
		return err
	}
	adminDSN, err := swapDatabase(dsn, "postgres")
	if err != nil {
		return err
	}
	conn, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return err
	}
	defer conn.Close()

	var one int
	err = conn.QueryRowContext(ctx,
		`SELECT 1 FROM pg_database WHERE datname = $1`, name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := conn.ExecContext(ctx, `CREATE DATABASE `+name); err != nil {
			// 42P04 duplicate_database: another instance won the race.
			if !isDuplicateDatabase(err) {
				return fmt.Errorf("create database %s: %w", name, err)
			}
		}
	} else if err != nil {
		return err
	}
	return nil
}

// DatabaseName extracts the validated database name from a DSN.
func DatabaseName(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse DSN: %w", err)
	}
	name := strings.TrimPrefix(u.Path, "/")
	if name == "" || !validName.MatchString(name) {
		return "", fmt.Errorf("DSN database name %q is missing or not a simple identifier", name)
	}
	return name, nil
}

func swapDatabase(dsn, name string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	u.Path = "/" + name
	return u.String(), nil
}

func isDuplicateDatabase(err error) bool {
	// 42P04 duplicate_database; matched by code so pgx error types
	// stay out of this package.
	return strings.Contains(err.Error(), "42P04")
}
