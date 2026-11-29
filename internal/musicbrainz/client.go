// Package musicbrainz provides a thin client for the MusicBrainz
// WS/2 JSON API with rate limiting, retries, and a replay transport
// for tests: live responses are recorded once into trimmed replay
// files in-repo and tests run offline against them.
package musicbrainz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Entity types used by the resolver.
const (
	EntityArtist       = "artist"
	EntityReleaseGroup = "release-group"
	EntityRelease      = "release"
	EntityRecording    = "recording"
	EntityWork         = "work"
)

// Fetcher is the metadata interface the resolver consumes.
type Fetcher interface {
	Artist(ctx context.Context, mbid MBID) (Artist, error)
	ReleaseGroup(ctx context.Context, mbid MBID) (ReleaseGroup, error)
	Release(ctx context.Context, mbid MBID) (Release, error)
	Recording(ctx context.Context, mbid MBID) (Recording, error)
	Work(ctx context.Context, mbid MBID) (Work, error)
}

// DefaultBaseURL is the public MusicBrainz server; override with
// MB_BASE_URL for a mirror.
const DefaultBaseURL = "https://musicbrainz.org"

// Client talks to MusicBrainz WS/2, enforcing the documented 1 req/s
// limit and a proper User-Agent, retrying transient 5xx responses.
type Client struct {
	base string
	ua   string
	http *http.Client
	// backoff computes the wait before retry attempt n (1-based);
	// tests zero it out. Nil means the exponential default.
	backoff func(attempt int) time.Duration
}

// Retry policy for transient failures: five attempts, exponential
// backoff capped at 32s (worst case about a minute per lookup, each
// attempt still paced by the rate limiter underneath). MusicBrainz's
// periodic overload windows are short; riding them out costs nothing
// at 1 req/s, while failing the lookup would abort or degrade the
// whole resolve pass.
const (
	maxAttempts = 5
	backoffBase = 2 * time.Second
	backoffCap  = 32 * time.Second
)

// ErrTransient marks upstream failures worth retrying: 5xx responses
// and network errors. The resolver skips and counts these instead of
// aborting the pass; the next pass re-fetches them (failed lookups
// are never cached).
var ErrTransient = errors.New("musicbrainz: transient upstream failure")

func defaultBackoff(attempt int) time.Duration {
	d := backoffBase << (attempt - 1)
	if d > backoffCap {
		return backoffCap
	}
	return d
}

// NewClient builds a client. transport may be nil (default transport)
// or a replay transport for tests.
func NewClient(baseURL, userAgent string, transport http.RoundTripper) *Client {
	return &Client{
		base: strings.TrimSuffix(baseURL, "/"),
		ua:   userAgent,
		http: &http.Client{Transport: transport},
	}
}

// DefaultContactURL points at the public repository; MusicBrainz
// wants enough information in the User-Agent to contact the
// maintainers, and the repo (issues) is that contact point.
const DefaultContactURL = "https://github.com/erri120/ihy"

// UserAgent builds the User-Agent MusicBrainz expects: app name and
// version plus a contact address.
func UserAgent(version, contact string) string {
	return fmt.Sprintf("ihy/%s (%s)", version, contact)
}

// ErrNotFound is returned for 404 responses (unknown or stale MBIDs).
var ErrNotFound = fmt.Errorf("musicbrainz: entity not found")

// get fetches a path (starting with /ws/2/) and returns the raw body.
// Transient failures (5xx, network errors) retry with exponential
// backoff, each attempt bounded by requestTimeout, so a hung upstream
// connection cannot stall the resolver. ErrNotFound and caller
// cancellation return immediately; other errors (e.g. the cache
// database being down) are systemic and never retried. Rate limiting
// lives in the transport chain (LiveTransport), so offline replay
// traffic is never paced.
func (c *Client) get(ctx context.Context, path string) (json.RawMessage, error) {
	url := c.base + path
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			wait := defaultBackoff(attempt - 1)
			if c.backoff != nil {
				wait = c.backoff(attempt - 1)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		body, err := c.attempt(ctx, url)
		if err == nil || errors.Is(err, ErrNotFound) {
			return body, err
		}
		lastErr = err
		if !errors.Is(err, ErrTransient) {
			return nil, err
		}
	}
	return nil, lastErr
}

// requestTimeout bounds one attempt: MusicBrainz under overload
// sometimes accepts connections and never answers; without this the
// resolver would hang forever on a single lookup.
const requestTimeout = 30 * time.Second

func (c *Client) attempt(ctx context.Context, url string) (json.RawMessage, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.ua)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		// Systemic failures (cache DB down) surface as-is; caller
		// cancellation is systemic too. Everything else with a
		// live parent (network error, per-attempt timeout) is
		// transient.
		if errors.Is(err, errCacheDown) || ctx.Err() != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s: %v", ErrTransient, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrTransient, url, err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case resp.StatusCode == http.StatusOK:
		return raw, nil
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("%w: %s %s", ErrTransient, resp.Status, url)
	default:
		return nil, fmt.Errorf("musicbrainz: %s %s", resp.Status, url)
	}
}

// inc paths per entity type; the inc set stays deliberately free of
// tags/genres/ratings/annotations, which MusicBrainz licenses under
// CC BY-NC-SA and which we never consume.
const (
	incArtist    = "aliases"
	incRG        = "artist-credits+aliases"
	incRelease   = "artist-credits+labels+release-groups"
	incRecording = "artist-credits+work-rels+artist-rels+aliases"
	incWork      = "aliases+artist-rels" // composer/lyricist live on the work
)

// Artist looks up an artist entity.
func (c *Client) Artist(ctx context.Context, mbid MBID) (Artist, error) {
	var out Artist
	return out, lookup(ctx, c, EntityArtist, mbid, incArtist, &out)
}

// ReleaseGroup looks up a release-group entity.
func (c *Client) ReleaseGroup(ctx context.Context, mbid MBID) (ReleaseGroup, error) {
	var out ReleaseGroup
	return out, lookup(ctx, c, EntityReleaseGroup, mbid, incRG, &out)
}

// Release looks up a release entity.
func (c *Client) Release(ctx context.Context, mbid MBID) (Release, error) {
	var out Release
	return out, lookup(ctx, c, EntityRelease, mbid, incRelease, &out)
}

// Recording looks up a recording entity.
func (c *Client) Recording(ctx context.Context, mbid MBID) (Recording, error) {
	var out Recording
	return out, lookup(ctx, c, EntityRecording, mbid, incRecording, &out)
}

// Work looks up a work entity.
func (c *Client) Work(ctx context.Context, mbid MBID) (Work, error) {
	var out Work
	return out, lookup(ctx, c, EntityWork, mbid, incWork, &out)
}

// lookup performs an entity lookup after validating the MBID format:
// malformed IDs would only waste a request and come back as a 400.
func lookup(ctx context.Context, c *Client, entityType string, mbid MBID, inc string, out any) error {
	if !validMBID(mbid) {
		return fmt.Errorf("musicbrainz: invalid MBID %q", mbid)
	}
	path := fmt.Sprintf("/ws/2/%s/%s?inc=%s&fmt=json", entityType, mbid, inc)
	raw, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// validMBID checks the UUID form MusicBrainz lookups require.
func validMBID(mbid MBID) bool {
	s := string(mbid)
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
				return false
			}
		}
	}
	return true
}
