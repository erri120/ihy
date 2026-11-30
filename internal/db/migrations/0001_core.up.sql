-- 0001: core library graph.
--
-- Principles:
--   * Shared musical entities are keyed by MusicBrainz MBIDs (uuid);
--     source files carry these IDs in standard tags.
--   * Multi-valued facts are rows (credits, aliases), never delimiter
--     strings. Real collections have multi-artist feature credits and
--     localized (e.g. Japanese) names throughout.
--   * Names stored here are MusicBrainz CANONICAL names; display names
--     are computed per user from `alias` at API time.

-- All MusicBrainz dates are stored as text: the API allows partial
-- values ("2017-03", "????-03-20") and they are display data; ISO-style
-- prefixes still sort lexicographically.
CREATE TABLE artist (
    mbid           uuid PRIMARY KEY,
    name           text NOT NULL,
    sort_name      text NOT NULL,
    disambiguation text NOT NULL DEFAULT '',
    type           text,
    country        text,
    begin_date     text,
    end_date       text,
    ended          boolean NOT NULL DEFAULT false
);

CREATE TABLE release_group (
    mbid                uuid PRIMARY KEY,
    title               text NOT NULL,
    primary_type        text NOT NULL,          -- album | ep | single | ...
    secondary_types     text[] NOT NULL DEFAULT '{}',  -- soundtrack, live, ...
    first_release_date  text
);

CREATE TABLE release (
    mbid               uuid PRIMARY KEY,
    release_group_mbid uuid NOT NULL REFERENCES release_group,
    title              text NOT NULL,
    date               text,
    country            text,
    barcode            text
);

CREATE TABLE label (
    mbid  uuid PRIMARY KEY,
    name  text NOT NULL
);

CREATE TABLE release_label (
    release_mbid   uuid NOT NULL REFERENCES release,
    label_mbid     uuid NOT NULL REFERENCES label,
    catalog_number text    -- nullable: digital releases have none
);
-- NULL catalogs must still be unique per (release, label), so the
-- key coalesces; a plain PK would make the column implicitly NOT
-- NULL and reject every digital release.
CREATE UNIQUE INDEX release_label_uniq
    ON release_label (release_mbid, label_mbid, coalesce(catalog_number, ''));

-- Artwork: content-addressed derived thumbnails only. The identity is
-- the sha256 of the extracted full-size bytes; full-size data is never
-- persisted (the artwork store keeps derived images only, per the
-- deployment's artwork mount). Derived files live in IHY_ARTWORK_DIR
-- named by sha256; this row records the facts the serving endpoint
-- needs. width/height/max_px describe the largest derived rung.
CREATE TABLE artwork (
    sha256  text PRIMARY KEY,
    format  text NOT NULL,           -- jpeg: all derived output
    width   integer NOT NULL,
    height  integer NOT NULL,
    bytes   integer NOT NULL,
    max_px  integer NOT NULL
);

-- The album cover pick, resolver-owned and rebuilt per resolve pass.
-- Folder art wins when present (Picard's workflow: cover.jpg is the
-- canonical front); otherwise the most common embedded picture among
-- the release's files. A release with neither has no row: absence is
-- legitimate and renders the designed placeholder.
CREATE TABLE release_artwork (
    release_mbid uuid PRIMARY KEY REFERENCES release ON DELETE CASCADE,
    artwork_sha  text NOT NULL REFERENCES artwork,
    source       text NOT NULL       -- folder | embedded
);

CREATE TABLE recording (
    mbid                uuid PRIMARY KEY,
    title               text NOT NULL,
    length_ms           integer,
    disambiguation      text NOT NULL DEFAULT '',
    first_release_date  text,
    -- Search document, maintained by the resolver: recording title,
    -- recording aliases, linked work titles and work aliases. Weighted
    -- (title > aliases > work) so a track's own name outranks the
    -- composition behind it. Users search for what they know and see
    -- the track.
    search_vector       tsvector NOT NULL DEFAULT to_tsvector('simple', '')
);
CREATE INDEX recording_search_idx ON recording USING GIN (search_vector);

-- The composition behind a recording ("Weight of the World" performed
-- by multiple recordings). Recording→work is a performance relation.
CREATE TABLE work (
    mbid  uuid PRIMARY KEY,
    title text NOT NULL,
    type  text,
    iswc  text
);

CREATE TABLE recording_work (
    recording_mbid uuid NOT NULL REFERENCES recording,
    work_mbid      uuid NOT NULL REFERENCES work,
    PRIMARY KEY (recording_mbid, work_mbid)
);

-- Ordered role credits on any named subject. One row per (subject,
-- artist, role, position). Covers "Eskimo Callboy feat. The BossHoss"
-- (two ordered performer credits, positions 0/1) as well as composer/
-- arranger/mixer credits common on soundtrack recordings.
-- role stores MusicBrainz relationship type strings VERBATIM (no local
-- enum: the vocabulary is upstream-maintained and grows; a local enum
-- would only add tech debt). attributes such as instruments or vocal
-- parts go into details (e.g. 'guitar', 'lead vocals'). display_name
-- is the credit name as MusicBrainz recorded it for THIS credit (may
-- differ from artist.name, e.g. localized or shortened forms).
CREATE TABLE credit (
    subject_type text NOT NULL,   -- recording | release | release_group | work
    subject_mbid uuid NOT NULL,
    artist_mbid  uuid NOT NULL REFERENCES artist,
    role         text NOT NULL,   -- raw MB relationship type, verbatim
    details      text NOT NULL DEFAULT '',  -- attributes: 'guitar', 'lead vocals', ...
    position     integer NOT NULL,
    display_name text NOT NULL,
    joinphrase   text NOT NULL DEFAULT '',
    PRIMARY KEY (subject_type, subject_mbid, artist_mbid, role, position)
);
CREATE INDEX credit_subject_idx ON credit (subject_type, subject_mbid);
CREATE INDEX credit_artist_idx ON credit (artist_mbid);

-- Alternative names from MusicBrainz: per-locale primary flags and
-- begin/end date ranges. These back the display-name feature: ordered
-- locale chains (e.g. show the English alias "Peaceful Sleep" for a
-- Japanese recording title) and renamed artists (Eskimo Callboy →
-- Electric Callboy, via the alias date ranges).
CREATE TABLE alias (
    id           bigserial PRIMARY KEY,
    entity_type  text NOT NULL,   -- artist | release | release_group | recording | work
    entity_mbid  uuid NOT NULL,
    name         text NOT NULL,
    sort_name    text,
    locale       text,            -- NULL = unlocalized alias
    type         text,            -- artist name | search hint | ...
    is_primary   boolean NOT NULL DEFAULT false,
    begin_date   text,
    end_date     text
);
-- NULL locale must dedupe like any other value: uniqueness is an
-- expression index over coalesce(locale, ''), since table-level
-- UNIQUE constraints cannot contain expressions.
CREATE UNIQUE INDEX alias_uniq_key ON alias (entity_type, entity_mbid, name, coalesce(locale, ''));
CREATE INDEX alias_entity_idx ON alias (entity_type, entity_mbid);

-- Physical media.
CREATE TABLE library (
    id        bigserial PRIMARY KEY,
    root_path text NOT NULL UNIQUE,
    active    boolean NOT NULL DEFAULT true
);

CREATE TABLE file (
    id             bigserial PRIMARY KEY,
    library_id     bigint NOT NULL REFERENCES library,
    path           text NOT NULL UNIQUE,   -- relative to library root
    mtime          timestamptz NOT NULL,
    size_bytes     bigint NOT NULL,
    format         text NOT NULL,          -- flac | mp3 | ...
    release_mbid   uuid REFERENCES release,
    recording_mbid uuid REFERENCES recording,
    -- Embedded front picture, per-file evidence (the album pick lives
    -- in release_artwork). NULL is legitimate: no picture in the file.
    artwork_sha    text REFERENCES artwork,
    -- Raw tag evidence from the scanner: the complete tag map with
    -- multi-valued tags as JSON arrays. Evidence, not truth: the
    -- resolver links files into the graph from MBIDs, the raw map
    -- stays for conflict reporting and debugging.
    tags           jsonb NOT NULL DEFAULT '{}'
);

-- Folder art per directory: the scanner's front pick among the
-- directory's Picard-style images (cover/folder/albumart names, exact
-- regex in the scanner), kept only for directories that contain audio.
-- The resolver consults the immediate and parent directory of a
-- release's files when picking release_artwork.
CREATE TABLE folder_art (
    library_id  bigint NOT NULL REFERENCES library ON DELETE CASCADE,
    dir_path    text NOT NULL,       -- relative to library root
    artwork_sha text NOT NULL REFERENCES artwork,
    mtime       timestamptz NOT NULL,
    PRIMARY KEY (library_id, dir_path)
);

CREATE TABLE track (
    release_mbid   uuid NOT NULL REFERENCES release,
    recording_mbid uuid NOT NULL REFERENCES recording,
    -- A track placement exists because its file exists: removing the
    -- file removes the placement (scanner file deletions must never
    -- fail on this FK).
    file_id        bigint NOT NULL UNIQUE REFERENCES file ON DELETE CASCADE,
    -- Positions come from the file's own tags (docs/TRACKLISTS.md):
    -- a file may carry neither disc nor track number, so both are
    -- nullable and "unknown" is stored as NULL, never a synthetic
    -- offset. Read time groups a missing disc under medium 1 and
    -- orders unpositioned tracks last, by file path.
    medium_number  integer,
    track_number   integer
);
-- One placement per (release, disc, track) for positioned rows; two
-- unpositioned files on one release are legitimate and coexist. The
-- coalesce matches the read-side default so a file with DISCNUMBER=1
-- and one with no DISCNUMBER contest the same slot.
CREATE UNIQUE INDEX track_slot_uniq ON track
    (release_mbid, coalesce(medium_number, 1), track_number)
    WHERE track_number IS NOT NULL;

-- Users. Library graph above is shared; everything below is per-user.
CREATE TABLE "user" (
    id            bigserial PRIMARY KEY,
    name          text NOT NULL UNIQUE,
    password_hash text NOT NULL,
    -- The bootstrapped account is the admin: manages transcode
    -- profiles and other server-wide settings.
    is_admin      boolean NOT NULL DEFAULT false,
    created_at    timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE session (
    token      text PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES "user",
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);

CREATE TABLE api_token (
    id         bigserial PRIMARY KEY,
    user_id    bigint NOT NULL REFERENCES "user",
    token_hash text NOT NULL UNIQUE,
    name       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Transcode profiles: server-wide, admin-managed; clients pick one by
-- name. Values are verbatim ffmpeg-style strings (container and codec
-- names), deliberately not a closed enum. Bitrate is the target for
-- codecs with a VBR mode (libopus defaults to VBR). The migration
-- seeds the two starting presets; admins can edit or delete them
-- (seeded rows are NOT recreated, DO NOTHING keeps their edits).
CREATE TABLE transcode_profile (
    id           bigserial PRIMARY KEY,
    name         text NOT NULL UNIQUE,
    container    text NOT NULL,           -- ogg | ...
    codec        text NOT NULL,           -- libopus | ...
    bitrate_kbps integer NOT NULL CHECK (bitrate_kbps > 0)
);

INSERT INTO transcode_profile (name, container, codec, bitrate_kbps)
VALUES ('opus-96', 'ogg', 'libopus', 96), ('opus-128', 'ogg', 'libopus', 128)
ON CONFLICT (name) DO NOTHING;

-- Offline exports: durable, per-user resources for client offline
-- mode (docs/STREAMING.md phase 3). Lifecycle: pending -> running ->
-- ready (or error); reconcile with library changes re-runs the job.
-- Exports never disappear on a server-side condition except the
-- opt-in idle TTL; removal is explicit.
CREATE TABLE offline_export (
    id               bigserial PRIMARY KEY,
    user_id          bigint NOT NULL REFERENCES "user",
    name             text NOT NULL DEFAULT '',
    scope_type       text NOT NULL,      -- all | artist | release_group | release
    -- Polymorphic target of the scope (artist/release/release_group
    -- MBID); no FK because the target table depends on scope_type.
    scope_mbid       uuid,
    -- The output profile; deleting a profile that exports reference
    -- is rejected by this FK (update or delete the export first).
    profile_name     text NOT NULL REFERENCES transcode_profile (name),
    status           text NOT NULL DEFAULT 'pending',
    error            text NOT NULL DEFAULT '',
    last_download_at timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- Export manifest rows: one per library file in scope. The output is
-- content-addressed in the export store (output_key), shared across
-- exports and users; removing an export only deletes store files no
-- other export_file row references.
CREATE TABLE export_file (
    id         bigserial PRIMARY KEY,
    export_id  bigint NOT NULL REFERENCES offline_export ON DELETE CASCADE,
    file_id    bigint NOT NULL REFERENCES file,
    output_key text NOT NULL,           -- content-addressed store file name
    size_bytes bigint NOT NULL DEFAULT 0,
    sha256     text NOT NULL DEFAULT '',
    state      text NOT NULL DEFAULT 'pending',  -- pending | transcoding | done | error
    UNIQUE (export_id, file_id)
);
CREATE INDEX export_file_output_key_idx ON export_file (output_key);

-- Artwork manifest rows for offline exports: offline clients get the
-- small and medium thumbnails in the bundle instead of fetching them
-- on the go. Derived files are content-addressed in the artwork store,
-- so the export worker copies, never transcodes; the reference sweep
-- keeps a sha alive while any export row references it.
CREATE TABLE export_artwork (
    export_id   bigint NOT NULL REFERENCES offline_export ON DELETE CASCADE,
    artwork_sha text NOT NULL REFERENCES artwork,
    token       text NOT NULL,       -- small | medium
    UNIQUE (export_id, artwork_sha, token)
);

-- Display-name preferences: ordered locale chain per entity type +
-- name-history policy for artists (current | at_release | pinned).
CREATE TABLE display_pref (
    user_id       bigint NOT NULL REFERENCES "user",
    entity_type   text NOT NULL,
    locale_chain  text[] NOT NULL DEFAULT '{}',
    history_policy text NOT NULL DEFAULT 'current',  -- current | at_release | pinned
    PRIMARY KEY (user_id, entity_type)
);

-- Listening events (append-only). Analytics mirror in DuckDB later.
CREATE TABLE event (
    id            bigserial PRIMARY KEY,
    user_id       bigint NOT NULL REFERENCES "user",
    recording_mbid uuid NOT NULL,
    type          text NOT NULL,   -- playback_started | progress | seek | skipped | completed | starred
    position_ms   integer,
    duration_ms   integer,
    client        text NOT NULL DEFAULT '',
    occurred_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX event_user_time_idx ON event (user_id, occurred_at);

-- Conflicts between tag values and MusicBrainz canonical values for
-- the same MBID-anchored entity. MusicBrainz wins in the graph; these
-- rows exist so the UI can offer the tag value as a display choice
-- (e.g. tags say "Eskimo Callboy", MB canonical is "Electric
-- Callboy"). Resolver-owned, fully rebuilt per resolve run.
CREATE TABLE conflict (
    id           bigserial PRIMARY KEY,
    -- Cascade: conflicts describe a file's tags; the file row may be
    -- deleted by the scanner at any time and must not fail on them
    -- (the resolver rebuilds the table per run anyway).
    file_id      bigint NOT NULL REFERENCES file ON DELETE CASCADE,
    kind         text NOT NULL,        -- recording-title | artist-name | release-title | release-group-title | track-position
    tag_value    text NOT NULL,
    mb_value     text NOT NULL,
    UNIQUE (file_id, kind, tag_value, mb_value)
);

-- The MusicBrainz HTTP response cache lives OUTSIDE the app schema
-- (its own database, bootstrapped by internal/musicbrainz with CREATE
-- TABLE IF NOT EXISTS): it is a cache, not schema, and must survive
-- dev resets and schema folds. See internal/musicbrainz/cachedb.go.

-- Scan bookkeeping lives with the scan feature (0002+); not modeled yet.
