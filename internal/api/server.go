// The API server: implements the generated OpenAPI interface on top
// of Postgres, with per-user display names.
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"ihy/internal/api/gen"
	"ihy/internal/artwork"
	"ihy/internal/auth"
	"ihy/internal/display"
	"ihy/internal/export"
	"ihy/internal/stream"
	"ihy/internal/transcode"
)

// Compile-time interface assertion, per project convention.
var _ gen.ServerInterface = (*Server)(nil)

// Server implements the generated API on top of the database.
type Server struct {
	db        *sql.DB
	auth      *Auth
	stream    *stream.Service
	transcode *transcode.Service
	export    *export.Service
	artwork   *artwork.Store
}

// Options configures the API server beyond the database.
type Options struct {
	FFmpegPath        string
	TranscodeDir      string
	TranscodeMaxBytes int64
	SpeculativeTTL    time.Duration
	TTL               time.Duration
	// Encoder overrides the ffmpeg implementation (tests).
	Encoder transcode.Encoder
	// Export serves the offline-export endpoints; nil disables them.
	Export *export.Service
	// ArtworkDir is the content-addressed derived-thumbnail store.
	ArtworkDir string
}

func NewServer(db *sql.DB, opts Options) (*Server, error) {
	enc := opts.Encoder
	if enc == nil {
		enc = transcode.FFmpeg{Bin: opts.FFmpegPath}
	}
	svc, err := transcode.New(opts.TranscodeDir, enc, opts.TranscodeMaxBytes, opts.SpeculativeTTL, opts.TTL)
	if err != nil {
		return nil, err
	}
	art, err := artwork.NewStore(opts.ArtworkDir)
	if err != nil {
		return nil, err
	}
	return &Server{db: db, auth: NewAuth(db), stream: stream.NewService(db), transcode: svc, export: opts.Export, artwork: art}, nil
}

// ptr and uuidOf adapt strings to the generated optional/UUID types.
func ptr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func intPtr(n int) *int { return &n }

func uuidOf(mbid string) openapi_types.UUID {
	var u openapi_types.UUID
	_ = u.UnmarshalText([]byte(mbid))
	return u
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(gen.Error{Error: msg})
}

func writeOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// prefsFor, aliasesFor and the name-resolution rules live in
// internal/display, shared with the web UI.
func (s *Server) prefsFor(ctx context.Context, userID int64) (map[string]display.Pref, error) {
	return display.PrefsFor(ctx, s.db, userID)
}

func (s *Server) aliasesFor(ctx context.Context, entityType, mbid string) ([]display.Alias, error) {
	return display.Aliases(ctx, s.db, entityType, mbid)
}

func displayName(p display.Pref, canonical string, aliases []display.Alias) string {
	return display.Name(p, canonical, aliases)
}

// artistDisplayName applies the name-history policy for the artist's
// own display name. "current" keeps the canonical name (or its
// locale-preferring alias); "at_release" is only meaningful per album,
// so the artist page itself shows the current name.
func artistDisplayName(p display.Pref, canonical string, aliases []display.Alias) string {
	return displayName(p, canonical, aliases)
}

func (s *Server) userFromCtx(ctx context.Context) (auth.User, error) {
	u, ok := UserFromContext(ctx)
	if !ok {
		return u, fmt.Errorf("authentication required")
	}
	return u, nil
}

// --- auth handlers: delegate to the hand-rolled implementations ---

func (s *Server) Login(w http.ResponseWriter, r *http.Request) {
	s.auth.Login(w, r)
}

func (s *Server) Logout(w http.ResponseWriter, r *http.Request) {
	s.auth.Logout(w, r)
}

func (s *Server) ListTokens(w http.ResponseWriter, r *http.Request) {
	s.auth.ListTokens(w, r)
}

func (s *Server) CreateToken(w http.ResponseWriter, r *http.Request) {
	s.auth.CreateToken(w, r)
}

func (s *Server) RevokeToken(w http.ResponseWriter, r *http.Request, id int64) {
	s.auth.RevokeToken(w, r, id)
}

// --- display prefs ---

func (s *Server) GetDisplayPrefs(w http.ResponseWriter, r *http.Request) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	prefs, err := s.prefsFor(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := []gen.DisplayPref{}
	for entityType, p := range prefs {
		out = append(out, gen.DisplayPref{
			EntityType:    gen.DisplayPrefEntityType(entityType),
			LocaleChain:   p.LocaleChain,
			HistoryPolicy: gen.DisplayPrefHistoryPolicy(p.HistoryPolicy),
		})
	}
	writeOK(w, out)
}

func (s *Server) PutDisplayPrefs(w http.ResponseWriter, r *http.Request) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	var in []gen.DisplayPref
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	valid := map[string]bool{"artist": true, "release_group": true, "release": true, "recording": true, "work": true}
	for _, p := range in {
		if !valid[string(p.EntityType)] || p.HistoryPolicy != "current" && p.HistoryPolicy != "at_release" {
			writeErr(w, http.StatusBadRequest, "invalid entity_type or history_policy")
			return
		}
	}
	if _, err := s.db.ExecContext(r.Context(), `DELETE FROM display_pref WHERE user_id = $1`, user.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for _, p := range in {
		if _, err := s.db.ExecContext(r.Context(), `
			INSERT INTO display_pref (user_id, entity_type, locale_chain, history_policy)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (user_id, entity_type) DO UPDATE SET
				locale_chain = EXCLUDED.locale_chain, history_policy = EXCLUDED.history_policy`,
			user.ID, string(p.EntityType), p.LocaleChain, string(p.HistoryPolicy)); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.GetDisplayPrefs(w, r)
}

// --- search ---

func (s *Server) Search(w http.ResponseWriter, r *http.Request, params gen.SearchParams) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	prefs, err := s.prefsFor(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	q := strings.TrimSpace(params.Q)
	if q == "" {
		writeErr(w, http.StatusBadRequest, "q must not be empty")
		return
	}

	hits := []gen.SearchHit{}
	addHit := func(hitType, mbid, canonical string, aliases []display.Alias) {
		name := displayName(prefs[hitType], canonical, aliases)
		hits = append(hits, gen.SearchHit{
			Type:          gen.SearchHitType(hitType),
			Mbid:          uuidOf(mbid),
			Name:          name,
			CanonicalName: ptr(canonical),
		})
	}

	// Recordings: full-text over title, aliases and work names.
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT mbid, title FROM recording, websearch_to_tsquery('simple', $1) query
		WHERE search_vector @@ query ORDER BY ts_rank_cd(search_vector, query) DESC LIMIT 20`, q)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var mbid, title string
		if err := rows.Scan(&mbid, &title); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		aliases, _ := s.aliasesFor(r.Context(), "recording", mbid)
		addHit("recording", mbid, title, aliases)
	}
	rows.Close()

	// Artists, release-groups, releases: name or alias match.
	for entityType, table := range map[string]string{
		"artist": "artist", "release_group": "release_group", "release": "release",
	} {
		nameCol := map[string]string{"artist": "name", "release_group": "title", "release": "title"}[entityType]
		rows, err := s.db.QueryContext(r.Context(), fmt.Sprintf(`
			SELECT t.mbid, t.%s FROM %s t
			WHERE t.%s ILIKE '%%' || $1 || '%%'
			   OR EXISTS (SELECT 1 FROM alias a WHERE a.entity_type = $2 AND a.entity_mbid = t.mbid
			              AND a.Name ILIKE '%%' || $1 || '%%')
			LIMIT 10`, nameCol, table, nameCol), q, entityType)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		for rows.Next() {
			var mbid, name string
			if err := rows.Scan(&mbid, &name); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			aliases, _ := s.aliasesFor(r.Context(), entityType, mbid)
			addHit(entityType, mbid, name, aliases)
		}
		rows.Close()
	}

	writeOK(w, hits)
}

// --- artist page ---

func (s *Server) GetArtist(w http.ResponseWriter, r *http.Request, mbid openapi_types.UUID) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	prefs, err := s.prefsFor(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	artistPref := prefs["artist"]

	var name, sortName, disamb, typ, country, begin, end string
	err = s.db.QueryRowContext(r.Context(), `
		SELECT name, sort_name, coalesce(disambiguation, ''), coalesce(type, ''),
		       coalesce(country, ''), coalesce(begin_date, ''), coalesce(end_date, '')
		FROM artist WHERE mbid = $1`, mbid).
		Scan(&name, &sortName, &disamb, &typ, &country, &begin, &end)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "unknown artist")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	aliases, err := s.aliasesFor(r.Context(), "artist", mbid.String())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Primary albums: release-group level credits.
	type album struct {
		mbid, title, date string
		featuredTracks    int
	}
	var albums []album
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT rg.mbid, rg.title, coalesce(rg.first_release_date, '')
		FROM credit c JOIN release_group rg ON rg.mbid = c.subject_mbid
		WHERE c.subject_type = 'release_group' AND c.artist_mbid = $1 AND c.role = 'artist-credit'
		ORDER BY rg.first_release_date`, mbid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var a album
		if err := rows.Scan(&a.mbid, &a.title, &a.date); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		albums = append(albums, a)
	}
	rows.Close()
	primary := map[string]bool{}
	for _, a := range albums {
		primary[a.mbid] = true
	}

	// Featured albums: the artist appears only on tracks.
	rows, err = s.db.QueryContext(r.Context(), `
		SELECT rg.mbid, rg.title, coalesce(rg.first_release_date, ''), count(DISTINCT f.recording_mbid)
		FROM credit c
		JOIN file f ON f.recording_mbid = c.subject_mbid
		JOIN release rel ON rel.mbid = f.release_mbid
		JOIN release_group rg ON rg.mbid = rel.release_group_mbid
		WHERE c.subject_type = 'recording' AND c.artist_mbid = $1
		GROUP BY rg.mbid, rg.title, rg.first_release_date`, mbid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var a album
		if err := rows.Scan(&a.mbid, &a.title, &a.date, &a.featuredTracks); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !primary[a.mbid] {
			albums = append(albums, a)
		} else {
			// The artist has both an RG credit and track credits on
			// their own album; that is primary, not featured.
			for i := range albums {
				if albums[i].mbid == a.mbid {
					albums[i].featuredTracks = 0
				}
			}
		}
	}
	rows.Close()

	out := gen.Artist{
		Mbid:          mbid,
		Name:          artistDisplayName(artistPref, name, aliases),
		CanonicalName: ptr(name),
		SortName:      ptr(sortName),
		Type:          ptr(typ),
		Country:       ptr(country),
		Begin:         ptr(begin),
		End:           ptr(end),
		Aliases:       ptrToGenAliases(aliases),
		Albums:        []gen.AlbumAppearance{},
	}
	for _, a := range albums {
		rgAliases, _ := s.aliasesFor(r.Context(), "release_group", a.mbid)
		name := displayName(prefs["release_group"], a.title, rgAliases)
		rel := "featured"
		if primary[a.mbid] {
			rel = "primary"
		}
		art, _ := s.groupArtwork(r.Context(), a.mbid)
		appearance := gen.AlbumAppearance{
			Mbid:             uuidOf(a.mbid),
			Name:             name,
			CanonicalName:    ptr(a.title),
			FirstReleaseDate: ptr(a.date),
			Relationship:     gen.AlbumAppearanceRelationship(rel),
			Artwork:          art,
		}
		if rel == "featured" {
			appearance.FeaturedTracks = intPtr(a.featuredTracks)
		}
		// The at_release policy: show the name the artist used when
		// the album came out, if a dated alias covers it.
		if artistPref.HistoryPolicy == "at_release" && a.date != "" {
			if historical := display.NameAtRelease(aliases, a.date); historical != "" {
				appearance.Name = historical
			}
		}
		out.Albums = append(out.Albums, appearance)
	}
	writeOK(w, out)
}

// --- release-group page ---

func (s *Server) GetReleaseGroup(w http.ResponseWriter, r *http.Request, mbid openapi_types.UUID) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	prefs, err := s.prefsFor(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var title, primaryType, firstRelease string
	var secondary []string
	err = s.db.QueryRowContext(r.Context(), `
		SELECT title, primary_type, coalesce(secondary_types, '{}'), coalesce(first_release_date, '')
		FROM release_group WHERE mbid = $1`, mbid).Scan(&title, &primaryType, &secondary, &firstRelease)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "unknown release-group")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	aliases, err := s.aliasesFor(r.Context(), "release_group", mbid.String())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	art, err := s.groupArtwork(r.Context(), mbid.String())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	primaryArtists := []gen.NamedRef{}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT a.mbid, a.Name FROM credit c JOIN artist a ON a.mbid = c.artist_mbid
		WHERE c.subject_type = 'release_group' AND c.subject_mbid = $1 AND c.role = 'artist-credit'
		ORDER BY c.position`, mbid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var m, n string
		if err := rows.Scan(&m, &n); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		aliases, _ := s.aliasesFor(r.Context(), "artist", m)
		primaryArtists = append(primaryArtists, gen.NamedRef{
			Mbid: uuidOf(m), Name: displayName(prefs["artist"], n, aliases), CanonicalName: ptr(n),
		})
	}
	rows.Close()

	releases := []gen.NamedRef{}
	rows, err = s.db.QueryContext(r.Context(), `
		SELECT mbid, title FROM release WHERE release_group_mbid = $1 ORDER BY date`, mbid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var m, n string
		if err := rows.Scan(&m, &n); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		aliases, _ := s.aliasesFor(r.Context(), "release", m)
		releases = append(releases, gen.NamedRef{
			Mbid: uuidOf(m), Name: displayName(prefs["release"], n, aliases), CanonicalName: ptr(n),
		})
	}
	rows.Close()

	writeOK(w, gen.ReleaseGroupDetail{
		Mbid:             mbid,
		Name:             displayName(prefs["release_group"], title, aliases),
		CanonicalName:    ptr(title),
		PrimaryType:      ptr(primaryType),
		SecondaryTypes:   &secondary,
		FirstReleaseDate: ptr(firstRelease),
		Artwork:          art,
		PrimaryArtists:   primaryArtists,
		Releases:         releases,
	})
}

// --- recording page ---

func (s *Server) GetRecording(w http.ResponseWriter, r *http.Request, mbid openapi_types.UUID) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	prefs, err := s.prefsFor(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var title string
	var lengthMS int
	var disamb string
	err = s.db.QueryRowContext(r.Context(), `
		SELECT title, coalesce(length_ms, 0), coalesce(disambiguation, '')
		FROM recording WHERE mbid = $1`, mbid).Scan(&title, &lengthMS, &disamb)
	if err == sql.ErrNoRows {
		writeErr(w, http.StatusNotFound, "unknown recording")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	aliases, err := s.aliasesFor(r.Context(), "recording", mbid.String())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	credits := []gen.Credit{}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT c.artist_mbid, a.Name, c.role, c.details, c.position, c.joinphrase
		FROM credit c JOIN artist a ON a.mbid = c.artist_mbid
		WHERE c.subject_type = 'recording' AND c.subject_mbid = $1
		ORDER BY c.role, c.position`, mbid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var am, an, role, details, join string
		var pos int
		if err := rows.Scan(&am, &an, &role, &details, &pos, &join); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		artistAliases, _ := s.aliasesFor(r.Context(), "artist", am)
		credits = append(credits, gen.Credit{
			ArtistMbid: uuidOf(am),
			ArtistName: displayName(prefs["artist"], an, artistAliases),
			Role:       role,
			Details:    ptr(details),
			Position:   pos,
			Joinphrase: ptr(join),
		})
	}
	rows.Close()

	var work *struct {
		CanonicalName *string            `json:"canonical_name,omitempty"`
		Composers     *[]string          `json:"composers,omitempty"`
		Mbid          openapi_types.UUID `json:"mbid"`
		Name          string             `json:"name"`
	}
	var workMbid, workTitle string
	err = s.db.QueryRowContext(r.Context(), `
		SELECT w.mbid, w.title FROM recording_work rw JOIN work w ON w.mbid = rw.work_mbid
		WHERE rw.recording_mbid = $1`, mbid).Scan(&workMbid, &workTitle)
	if err == nil {
		workAliases, _ := s.aliasesFor(r.Context(), "work", workMbid)
		composers := []string{}
		rows, err := s.db.QueryContext(r.Context(), `
			SELECT a.Name FROM credit c JOIN artist a ON a.mbid = c.artist_mbid
			WHERE c.subject_type = 'work' AND c.subject_mbid = $1 AND c.role = 'composer'
			ORDER BY c.position`, workMbid)
		if err == nil {
			for rows.Next() {
				var n string
				if err := rows.Scan(&n); err == nil {
					composers = append(composers, n)
				}
			}
			rows.Close()
		}
		if len(composers) == 0 {
			composers = nil
		}
		work = &struct {
			CanonicalName *string            `json:"canonical_name,omitempty"`
			Composers     *[]string          `json:"composers,omitempty"`
			Mbid          openapi_types.UUID `json:"mbid"`
			Name          string             `json:"name"`
		}{
			Mbid:          uuidOf(workMbid),
			Name:          displayName(prefs["work"], workTitle, workAliases),
			CanonicalName: ptr(workTitle),
			Composers:     &composers,
		}
	} else if err != sql.ErrNoRows {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Playable file sources, ordered by release date so the first
	// entry is the preferred one. A recording can map to several
	// files across releases; the array is honest about that.
	streams := []gen.StreamSource{}
	rows, err = s.db.QueryContext(r.Context(), `
		SELECT f.id, f.format, f.size_bytes
		FROM file f JOIN release rel ON rel.mbid = f.release_mbid
		WHERE f.recording_mbid = $1
		ORDER BY rel.date NULLS LAST, f.id`, mbid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for rows.Next() {
		var fileID, size int64
		var format string
		if err := rows.Scan(&fileID, &format, &size); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		streams = append(streams, gen.StreamSource{
			Url:       fmt.Sprintf("/stream/files/%d", fileID),
			Format:    format,
			SizeBytes: &size,
		})
	}
	rows.Close()

	out := gen.RecordingDetail{
		Mbid:          mbid,
		Name:          displayName(prefs["recording"], title, aliases),
		CanonicalName: ptr(title),
		LengthMs:      intPtr(lengthMS),
		Aliases:       ptrToGenAliases(aliases),
		Credits:       credits,
		Work:          work,
		Streams:       &streams,
	}
	writeOK(w, out)
}

// --- release tracklist ---

// GetRelease serves the album page: the release's metadata plus its
// tracklist. The tracklist is file-grounded (docs/TRACKLISTS.md): the
// resolver-rebuilt track rows, ordered by the read-side rules (discs
// ascending, position, unpositioned last by path). Display names come
// from the per-user display pipeline; the stream is the winning file
// of the slot, and a contested slot is flagged for the UI.
func (s *Server) GetRelease(w http.ResponseWriter, r *http.Request, mbid openapi_types.UUID) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	prefs, err := s.prefsFor(r.Context(), user.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	var title, date string
	err = s.db.QueryRowContext(r.Context(),
		`SELECT title, coalesce(date, '') FROM release WHERE mbid = $1`, mbid).
		Scan(&title, &date)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "unknown release")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	art, err := s.releaseArtwork(r.Context(), mbid.String())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	rows, err := s.db.QueryContext(r.Context(), `
		SELECT t.file_id, t.recording_mbid, t.medium_number, t.track_number,
		       f.format, f.size_bytes, rec.title,
		       EXISTS (SELECT 1 FROM conflict c JOIN file lf ON lf.id = c.file_id
		               WHERE c.kind = 'track-position'
		                 AND c.tag_value = coalesce(t.medium_number, 1)::text || '.' || t.track_number::text
		                 AND lf.release_mbid = t.release_mbid) AS contested
		FROM track t
		JOIN file f ON f.id = t.file_id
		JOIN recording rec ON rec.mbid = t.recording_mbid
		WHERE t.release_mbid = $1
		ORDER BY (t.track_number IS NULL), coalesce(t.medium_number, 1), t.track_number, f.path`, mbid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	// Rows arrive in the read-side order; per-medium slices preserve
	// it, and the mediums themselves assemble in number order at the
	// end (unpositioned rows of a disc arrive after all positioned
	// tracks of the whole release).
	byNumber := map[int]*gen.Medium{}
	for rows.Next() {
		var (
			fileID    int64
			recMBID   string
			medium    sql.NullInt32
			position  sql.NullInt32
			format    string
			size      int64
			recTitle  string
			contested bool
		)
		if err := rows.Scan(&fileID, &recMBID, &medium, &position, &format, &size, &recTitle, &contested); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		number := int(medium.Int32)
		if !medium.Valid {
			number = 1 // read-side default: a missing disc groups under medium 1
		}
		m, ok := byNumber[number]
		if !ok {
			m = &gen.Medium{Number: number, Tracks: []gen.TrackEntry{}}
			byNumber[number] = m
		}
		aliases, err := s.aliasesFor(r.Context(), "recording", recMBID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		entry := gen.TrackEntry{
			RecordingMbid: uuidOf(recMBID),
			Name:          displayName(prefs["recording"], recTitle, aliases),
			CanonicalName: ptr(recTitle),
			Stream: gen.StreamSource{
				Url:       fmt.Sprintf("/stream/files/%d", fileID),
				Format:    format,
				SizeBytes: &size,
			},
			Contested: contested,
		}
		if position.Valid {
			pos := int(position.Int32)
			entry.Position = &pos
		}
		m.Tracks = append(m.Tracks, entry)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	numbers := make([]int, 0, len(byNumber))
	for n := range byNumber {
		numbers = append(numbers, n)
	}
	sort.Ints(numbers)
	mediums := make([]gen.Medium, 0, len(numbers))
	for _, n := range numbers {
		mediums = append(mediums, *byNumber[n])
	}
	out := gen.ReleaseDetail{
		Mbid:    mbid,
		Title:   title,
		Date:    ptr(date),
		Artwork: art,
		Mediums: mediums,
	}
	writeOK(w, out)
}

// --- artwork ---

// artworkPayload builds the generated Artwork URLs for one sha.
func artworkPayload(sha string) *gen.Artwork {
	if sha == "" {
		return nil
	}
	return &gen.Artwork{
		Sha:    sha,
		Small:  "/artwork/" + sha + "/" + string(artwork.Small),
		Medium: "/artwork/" + sha + "/" + string(artwork.Medium),
		Large:  "/artwork/" + sha + "/" + string(artwork.Large),
	}
}

// releaseArtwork loads the album cover pick of one release.
func (s *Server) releaseArtwork(ctx context.Context, releaseMBID string) (*gen.Artwork, error) {
	var sha string
	err := s.db.QueryRowContext(ctx,
		`SELECT artwork_sha FROM release_artwork WHERE release_mbid = $1`, releaseMBID).Scan(&sha)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return artworkPayload(sha), nil
}

// groupArtwork picks the cover of a release-group among its releases'
// artwork: latest release date, tie-break lexicographic MBID.
func (s *Server) groupArtwork(ctx context.Context, groupMBID string) (*gen.Artwork, error) {
	var sha string
	err := s.db.QueryRowContext(ctx, `
		SELECT ra.artwork_sha FROM release rel
		JOIN release_artwork ra ON ra.release_mbid = rel.mbid
		WHERE rel.release_group_mbid = $1
		ORDER BY rel.date DESC NULLS LAST, rel.mbid
		LIMIT 1`, groupMBID).Scan(&sha)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return artworkPayload(sha), nil
}

// GetArtwork serves one derived cover thumbnail, content-addressed by
// the sha256 of the extracted full-size picture. Responses are
// immutable: the ETag is sha + served token, and http.ServeContent
// handles If-None-Match, Range and HEAD from there.
func (s *Server) GetArtwork(w http.ResponseWriter, r *http.Request, sha string, token gen.GetArtworkParamsToken) {
	if _, err := s.userFromCtx(r.Context()); err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if !artwork.IsSHA256(sha) || !token.Valid() {
		writeErr(w, http.StatusNotFound, "unknown artwork")
		return
	}
	var maxPx int
	err := s.db.QueryRowContext(r.Context(),
		`SELECT max_px FROM artwork WHERE sha256 = $1`, sha).Scan(&maxPx)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "unknown artwork")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	serve := artwork.Clamp(artwork.Token(token), maxPx)
	f, err := os.Open(s.artwork.Path(sha, serve))
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, "artwork missing from store")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("ETag", fmt.Sprintf(`"%s-%s"`, sha, serve))
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// --- streaming ---

// StreamFile serves the physical audio file behind a file row. The
// auth middleware has already authenticated the request. Range, HEAD,
// If-Modified-Since and If-Range come from http.ServeContent; the
// advisory X-Ihy-Upcoming header triggers page-cache warming of the
// client's queue head.
func (s *Server) StreamFile(w http.ResponseWriter, r *http.Request, id int64, params gen.StreamFileParams) {
	if _, err := s.userFromCtx(r.Context()); err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	src, err := s.stream.Resolve(id)
	if errors.Is(err, stream.ErrUnknownFile) {
		writeErr(w, http.StatusNotFound, "unknown file")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if params.Upcoming != nil {
		// Advisory and fire-and-forget; runs on its own goroutine
		// so it is not cancelled with this request.
		s.stream.Warm(stream.ParseUpcoming(*params.Upcoming, id))
	}
	f, err := os.Open(src.AbsPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, "file missing from disk")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", stream.ContentType(src.Format))
	w.Header().Set("ETag", src.ETag())
	http.ServeContent(w, r, "", src.ModTime, f)
}

// --- transcoding ---

// requireAdmin authenticates and enforces the admin gate for
// server-wide settings (transcode profiles).
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	user, err := s.userFromCtx(r.Context())
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return user, false
	}
	if !user.IsAdmin {
		writeErr(w, http.StatusForbidden, "admin required")
		return user, false
	}
	return user, true
}

// loadProfile resolves a profile by name.
func (s *Server) loadProfile(name string) (transcode.Profile, error) {
	var p transcode.Profile
	err := s.db.QueryRow(`
		SELECT id, name, container, codec, bitrate_kbps
		FROM transcode_profile WHERE name = $1`, name).
		Scan(&p.ID, &p.Name, &p.Container, &p.Codec, &p.BitrateKbps)
	return p, err
}

func profileInputError(in gen.TranscodeProfileInput) string {
	if strings.TrimSpace(in.Name) == "" {
		return "name must not be empty"
	}
	if strings.TrimSpace(in.Container) == "" {
		return "container must not be empty"
	}
	if strings.TrimSpace(in.Codec) == "" {
		return "codec must not be empty"
	}
	if in.BitrateKbps <= 0 {
		return "bitrate_kbps must be positive"
	}
	return ""
}

func (s *Server) ListTranscodeProfiles(w http.ResponseWriter, r *http.Request) {
	if _, err := s.userFromCtx(r.Context()); err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `
		SELECT id, name, container, codec, bitrate_kbps
		FROM transcode_profile ORDER BY name`)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []gen.TranscodeProfile{}
	for rows.Next() {
		var p gen.TranscodeProfile
		if err := rows.Scan(&p.Id, &p.Name, &p.Container, &p.Codec, &p.BitrateKbps); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		out = append(out, p)
	}
	writeOK(w, out)
}

func (s *Server) CreateTranscodeProfile(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var in gen.TranscodeProfileInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if msg := profileInputError(in); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	var id int64
	err := s.db.QueryRowContext(r.Context(), `
		INSERT INTO transcode_profile (name, container, codec, bitrate_kbps)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (name) DO NOTHING
		RETURNING id`, in.Name, in.Container, in.Codec, in.BitrateKbps).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusConflict, "profile name already exists")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(gen.TranscodeProfile{
		Id: id, Name: in.Name, Container: in.Container, Codec: in.Codec, BitrateKbps: in.BitrateKbps,
	})
}

func (s *Server) UpdateTranscodeProfile(w http.ResponseWriter, r *http.Request, id int64) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var in gen.TranscodeProfileInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if msg := profileInputError(in); msg != "" {
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	err := s.db.QueryRowContext(r.Context(), `
		UPDATE transcode_profile
		SET name = $1, container = $2, codec = $3, bitrate_kbps = $4
		WHERE id = $5
		RETURNING id`, in.Name, in.Container, in.Codec, in.BitrateKbps, id).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "unknown profile")
		return
	}
	if isUniqueViolation(err) {
		writeErr(w, http.StatusConflict, "profile name already exists")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeOK(w, gen.TranscodeProfile{
		Id: id, Name: in.Name, Container: in.Container, Codec: in.Codec, BitrateKbps: in.BitrateKbps,
	})
}

func (s *Server) DeleteTranscodeProfile(w http.ResponseWriter, r *http.Request, id int64) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	res, err := s.db.ExecContext(r.Context(), `DELETE FROM transcode_profile WHERE id = $1`, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "unknown profile")
		return
	}
	writeOK(w, gen.Status{Status: "deleted"})
}

// TranscodeFile serves the file transcoded per a server-provided
// profile. First request of a key transcodes synchronously (client
// disconnect kills ffmpeg), later requests are cache hits. The
// advisory upcoming list pre-transcodes the queue head speculatively.
func (s *Server) TranscodeFile(w http.ResponseWriter, r *http.Request, id int64, params gen.TranscodeFileParams) {
	if _, err := s.userFromCtx(r.Context()); err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	if strings.TrimSpace(params.Profile) == "" {
		writeErr(w, http.StatusBadRequest, "profile must not be empty")
		return
	}
	src, err := s.stream.Resolve(id)
	if errors.Is(err, stream.ErrUnknownFile) {
		writeErr(w, http.StatusNotFound, "unknown file")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	p, err := s.loadProfile(params.Profile)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "unknown profile")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if params.Upcoming != nil {
		ids := stream.ParseUpcoming(*params.Upcoming, id)
		items := make([]transcode.WarmItem, 0, len(ids))
		for _, upID := range ids {
			upSrc, err := s.stream.Resolve(upID)
			if err != nil {
				continue // advisory: skip quietly
			}
			items = append(items, transcode.WarmItem{SrcPath: upSrc.AbsPath, Mtime: upSrc.ModTime, Profile: p})
		}
		s.transcode.Warm(items)
	}

	out, err := s.transcode.Get(r.Context(), src.AbsPath, src.ModTime, p)
	if err != nil {
		// A cancelled context means the client hung up; nothing to
		// report to it. Anything else is a transcode failure.
		if r.Context().Err() == nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	f, err := os.Open(out)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, "transcode output missing")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", stream.ContentType(p.Container))
	w.Header().Set("ETag", fmt.Sprintf(`"%s-%x"`, transcode.WarmItem{SrcPath: src.AbsPath, Mtime: src.ModTime, Profile: p}.Key(), st.Size()))
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// isUniqueViolation reports a Postgres unique-constraint failure.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func ptrToGenAliases(aliases []display.Alias) *[]gen.Alias {
	out := []gen.Alias{}
	for _, a := range aliases {
		out = append(out, gen.Alias{
			Name:    a.Name,
			Locale:  ptr(a.Locale),
			Primary: &a.Primary,
			Begin:   ptr(a.Begin),
			End:     ptr(a.End),
		})
	}
	return &out
}

func orOmit(s string) string {
	if s == "" {
		return ""
	}
	return s
}
