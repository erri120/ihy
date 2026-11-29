// Replay-first transport: serve recorded URLs offline, send misses to
// the configured fallback transport (a RecordingTransport only when
// recording is explicitly requested, plain live otherwise). Lets the
// recording driver re-traverse recorded entities (relation recursion)
// without touching the API for them, while read-only replay use never
// writes the corpus.
package musicbrainz

import "net/http"

// ReplayFirstTransport composes a replay transport (read-only view of
// the manifest) with a recording transport (live + store). A request
// present in the manifest is served from the replay; anything else is
// fetched live and recorded.
type ReplayFirstTransport struct {
	replay *ReplayTransport
	// record is whatever serves misses: a RecordingTransport when
	// recording is explicit, plain live otherwise. Read-only use is
	// the default: pointing at a replay dir must never write it.
	record http.RoundTripper
}

var _ http.RoundTripper = (*ReplayFirstTransport)(nil)

func NewReplayFirstTransport(replay *ReplayTransport, record http.RoundTripper) *ReplayFirstTransport {
	return &ReplayFirstTransport{replay: replay, record: record}
}

func (t *ReplayFirstTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		// Manifest keys are host-independent request URIs.
		if _, ok := t.replay.manifest[req.URL.RequestURI()]; ok {
			return t.replay.RoundTrip(req)
		}
	}
	return t.record.RoundTrip(req)
}
