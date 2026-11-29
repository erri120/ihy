// Track placement rebuild: the tracklist is file-grounded
// (docs/TRACKLISTS.md). Positions come from each file's own
// DISCNUMBER/TRACKNUMBER tags; MusicBrainz medium/track structure is
// never consulted. The table is resolver-owned and fully rebuilt per
// resolve pass, like the conflict table.
//
// Slot contests (two files claiming one position) are anomalies in a
// file-grounded library: the winner is deterministic with no quality
// pretense (lowest file path), the loser keeps no track row and is
// recorded as a track-position conflict attached to the loser file so
// the user can fix the underlying data; the next pass heals the album.
// Unpositioned files get NULL positions and order last by path at
// read time; they are never conflicts.
package resolver

import (
	"context"
	"fmt"
)

// buildTracks rebuilds the track table and records slot contests.
// Runs after persistConflicts so the conflict table's tag-vs-MB
// rebuild does not wipe the track-position rows.
func (st *run) buildTracks(ctx context.Context) error {
	tx, err := st.r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM track`); err != nil {
		return err
	}

	// Positioned rows: parse the leading integer of the first value of
	// DISCNUMBER/TRACKNUMBER; contest per (release, coalesce(medium,1),
	// track) with the lowest path winning, exactly matching the
	// track_slot_uniq index and the read-side grouping.
	res, err := tx.ExecContext(ctx, `
		WITH files AS (
			SELECT f.id, f.path, f.release_mbid, f.recording_mbid,
			       substring(f.tags->'DISCNUMBER'->>0 FROM '^[0-9]+')::int AS medium,
			       substring(f.tags->'TRACKNUMBER'->>0 FROM '^[0-9]+')::int AS track
			FROM file f
			WHERE f.release_mbid IS NOT NULL AND f.recording_mbid IS NOT NULL
		),
		ranked AS (
			SELECT *, row_number() OVER (
				PARTITION BY release_mbid, coalesce(medium, 1), track
				ORDER BY path
			) AS rn
			FROM files
			WHERE track IS NOT NULL
		)
		INSERT INTO track (release_mbid, recording_mbid, file_id, medium_number, track_number)
		SELECT release_mbid, recording_mbid, id, medium, track
		FROM ranked
		WHERE rn = 1`)
	if err != nil {
		return fmt.Errorf("rebuild positioned tracks: %w", err)
	}
	n, _ := res.RowsAffected()
	st.res.Tracks = int(n)

	// Unpositioned files keep their parsed medium (if any) with a NULL
	// track; two on one release are legitimate and coexist.
	res, err = tx.ExecContext(ctx, `
		INSERT INTO track (release_mbid, recording_mbid, file_id, medium_number, track_number)
		SELECT f.release_mbid, f.recording_mbid, f.id,
		       substring(f.tags->'DISCNUMBER'->>0 FROM '^[0-9]+')::int,
		       NULL
		FROM file f
		WHERE f.release_mbid IS NOT NULL AND f.recording_mbid IS NOT NULL
		  AND (f.tags->'TRACKNUMBER'->>0 IS NULL
		       OR f.tags->'TRACKNUMBER'->>0 !~ '^[0-9]+')`)
	if err != nil {
		return fmt.Errorf("rebuild unpositioned tracks: %w", err)
	}
	m, _ := res.RowsAffected()
	st.res.Tracks += int(m)

	// Slot losers become track-position conflicts attached to the
	// losing file; the slot key matches the read-side grouping.
	res, err = tx.ExecContext(ctx, `
		WITH files AS (
			SELECT f.id, f.path, f.release_mbid,
			       substring(f.tags->'DISCNUMBER'->>0 FROM '^[0-9]+')::int AS medium,
			       substring(f.tags->'TRACKNUMBER'->>0 FROM '^[0-9]+')::int AS track
			FROM file f
			WHERE f.release_mbid IS NOT NULL AND f.recording_mbid IS NOT NULL
		),
		ranked AS (
			SELECT *, row_number() OVER (
				PARTITION BY release_mbid, coalesce(medium, 1), track
				ORDER BY path
			) AS rn
			FROM files
			WHERE track IS NOT NULL
		)
		INSERT INTO conflict (file_id, kind, tag_value, mb_value)
		SELECT id, 'track-position', coalesce(medium, 1)::text || '.' || track::text, ''
		FROM ranked
		WHERE rn > 1
		ON CONFLICT (file_id, kind, tag_value, mb_value) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("record slot contests: %w", err)
	}
	l, _ := res.RowsAffected()
	st.res.Contests = int(l)

	return tx.Commit()
}
