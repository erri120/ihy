// Unit tests for the transcode cache: coalescing, spec promotion,
// TTL/LRU sweeps and the warm worker. Deterministic by construction:
// the fake encoder signals via channels and honors context
// cancellation; tests never sleep. No ffmpeg.
package transcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeEnc is the injected encoder. Signal channels make waiting
// deterministic:
//
//   - entered: sent (non-blocking) when Encode starts
//   - written: sent (non-blocking) after the output file is written
//   - block:   when non-nil, Encode waits for it (or ctx cancel)
//     before proceeding; tests close it to release
type fakeEnc struct {
	calls   atomic.Int64
	fail    bool
	entered chan string
	written chan string
	block   chan struct{}

	mu    sync.Mutex
	paths []string
}

func (f *fakeEnc) Encode(ctx context.Context, srcPath string, p Profile, outPath string) error {
	f.calls.Add(1)
	f.mu.Lock()
	f.paths = append(f.paths, srcPath)
	f.mu.Unlock()
	signal(f.entered, srcPath)
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			// Cancellation wins deterministically over release.
			return err
		}
	}
	if f.fail {
		return errors.New("fake encoder failure")
	}
	if err := os.WriteFile(outPath, []byte(fmt.Sprintf("fake:%s", p.Name)), 0o644); err != nil {
		return err
	}
	signal(f.written, srcPath)
	return nil
}

func signal(ch chan string, v string) {
	if ch == nil {
		return
	}
	select {
	case ch <- v:
	default:
	}
}

// recv waits for one channel event or fails the test on timeout.
func recv(t *testing.T, ch <-chan string, what string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return ""
	}
}

// waitForFile waits for a filesystem side effect that lands shortly
// after a signal: the worker renames the encoder's .part output to the
// final name after Encode returns, so a written event does not yet
// imply the final path exists. Bounded spin, no sleeps.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("%s never appeared", path)
		default:
			runtime.Gosched()
		}
	}
}

func newTestService(t *testing.T, enc Encoder, maxBytes int64) *Service {
	t.Helper()
	s, err := New(t.TempDir(), enc, maxBytes, time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func profile(name string) Profile {
	return Profile{ID: 1, Name: name, Container: "ogg", Codec: "libopus", BitrateKbps: 128}
}

func TestGetEncodesOnceAndServesCache(t *testing.T) {
	block := make(chan struct{})
	enc := &fakeEnc{block: block, entered: make(chan string, 4)}
	s := newTestService(t, enc, 0)
	p := profile("opus-128")

	// A starts the encode and blocks inside it; B joins the inflight
	// job. Releasing then lets A finish; B must serve the same
	// output, with exactly one encode call regardless of whether B
	// joined the job or hit the finished cache.
	var a, b string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); a, _ = s.Get(context.Background(), "/lib/a.flac", time.Unix(1000, 0), p) }()
	recv(t, enc.entered, "first encode to start")
	go func() { defer wg.Done(); b, _ = s.Get(context.Background(), "/lib/a.flac", time.Unix(1000, 0), p) }()
	close(block)
	wg.Wait()

	if enc.calls.Load() != 1 {
		t.Errorf("encoder called %d times, want 1 (coalesced)", enc.calls.Load())
	}
	if a == "" || b != a {
		t.Errorf("paths differ: %q vs %q", a, b)
	}
	body, err := os.ReadFile(a)
	if err != nil || string(body) != "fake:opus-128" {
		t.Errorf("cache file content = %q err=%v", body, err)
	}
	// A later serial Get is a pure cache hit.
	if _, err := s.Get(context.Background(), "/lib/a.flac", time.Unix(1000, 0), p); err != nil {
		t.Fatal(err)
	}
	if enc.calls.Load() != 1 {
		t.Errorf("encoder called %d times after cache hit, want 1", enc.calls.Load())
	}
}

func TestGetPromotesSpec(t *testing.T) {
	enc := &fakeEnc{}
	s := newTestService(t, enc, 0)
	p := profile("opus-96")
	it := WarmItem{SrcPath: "/lib/b.flac", Mtime: time.Unix(2000, 0), Profile: p}

	// Simulate a finished speculative encode: only the spec file.
	playedName, specName, _ := names(it.Key(), p.Container)
	if err := os.WriteFile(filepath.Join(s.dir, specName), []byte("spec"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := s.Get(context.Background(), it.SrcPath, it.Mtime, p)
	if err != nil {
		t.Fatal(err)
	}
	if enc.calls.Load() != 0 {
		t.Errorf("encoder called for a spec hit")
	}
	if filepath.Base(out) != playedName {
		t.Errorf("served %q, want the played entry %q", out, playedName)
	}
	if _, err := os.Stat(filepath.Join(s.dir, playedName)); err != nil {
		t.Errorf("played entry missing after promotion: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.dir, specName)); !os.IsNotExist(err) {
		t.Errorf("spec entry survived promotion")
	}
}

func TestSweepTTLAndCap(t *testing.T) {
	enc := &fakeEnc{}
	s := newTestService(t, enc, 0)
	now := time.Unix(1_000_000, 0)
	s.now = func() time.Time { return now }

	write := func(name string, mtime time.Time, size int) {
		p := filepath.Join(s.dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	old, fresh := now.Add(-2*time.Hour), now.Add(-time.Minute)

	// Spec entry past the speculative TTL.
	spec := WarmItem{SrcPath: "/lib/x.flac", Mtime: time.Unix(5, 0), Profile: profile("opus-96")}
	_, specName, _ := names(spec.Key(), "ogg")
	write(specName, old, 0)
	// Played entries: one stale (key churn), one fresh.
	write("stale.ogg", now.Add(-48*time.Hour), 0)
	write("fresh.ogg", fresh, 0)
	write("fresh.spec.ogg", fresh, 0)

	s.sweep()

	for _, gone := range []string{specName, "stale.ogg"} {
		if _, err := os.Stat(filepath.Join(s.dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s survived the TTL sweep", gone)
		}
	}
	for _, keep := range []string{"fresh.ogg", "fresh.spec.ogg"} {
		if _, err := os.Stat(filepath.Join(s.dir, keep)); err != nil {
			t.Errorf("%s was swept despite being fresh: %v", keep, err)
		}
	}

	// Byte cap evicts oldest first; parts are spared.
	s.maxBytes = 25
	write("a.ogg", now.Add(-3*time.Minute), 10) // oldest
	write("b.ogg", now.Add(-2*time.Minute), 10)
	write("c.part", now.Add(-time.Minute), 10)
	s.sweep()
	if _, err := os.Stat(filepath.Join(s.dir, "a.ogg")); !os.IsNotExist(err) {
		t.Error("oldest entry survived the cap eviction")
	}
	for _, keep := range []string{"b.ogg", "c.part"} {
		if _, err := os.Stat(filepath.Join(s.dir, keep)); err != nil {
			t.Errorf("%s was evicted unexpectedly: %v", keep, err)
		}
	}
}

func TestWarmWorkerProducesSpec(t *testing.T) {
	enc := &fakeEnc{written: make(chan string, 8)}
	s := newTestService(t, enc, 0)
	items := []WarmItem{
		{SrcPath: "/lib/1.flac", Mtime: time.Unix(10, 0), Profile: profile("opus-96")},
		{SrcPath: "/lib/2.flac", Mtime: time.Unix(20, 0), Profile: profile("opus-96")},
	}
	s.Warm(items)

	// The written signal fires after each output file exists, so two
	// events mean both speculative outputs are on disk.
	seen := map[string]bool{}
	for range items {
		seen[recv(t, enc.written, "warm output")] = true
	}
	if len(seen) != len(items) {
		t.Errorf("warmed %d distinct outputs, want %d", len(seen), len(items))
	}
	for _, it := range items {
		_, specName, _ := names(it.Key(), it.Profile.Container)
		waitForFile(t, filepath.Join(s.dir, specName))
	}
}

func TestWarmSupersedesPending(t *testing.T) {
	block := make(chan struct{})
	enc := &fakeEnc{block: block, entered: make(chan string, 4)}
	s := newTestService(t, enc, 0)
	p := profile("opus-96")
	first := WarmItem{SrcPath: "/lib/1.flac", Mtime: time.Unix(10, 0), Profile: p}
	dropped := WarmItem{SrcPath: "/lib/2.flac", Mtime: time.Unix(20, 0), Profile: p}

	// The worker starts on `first`; the replacement queue drops
	// `dropped` and supersedes the running encode.
	s.Warm([]WarmItem{first, dropped})
	if got := recv(t, enc.entered, "first encode to start"); got != first.SrcPath {
		t.Fatalf("worker started on %q, want %q", got, first.SrcPath)
	}
	s.Warm(nil) // empty queue: cancel the running encode, drop the rest
	close(block)

	// The cancellation is deterministic: the fake honors ctx.Err()
	// after release, so the first encode fails with context.Canceled
	// and nothing else is ever started (the queue is empty).
	if enc.calls.Load() != 1 {
		t.Errorf("encoder called %d times, want 1", enc.calls.Load())
	}
	enc.mu.Lock()
	paths := append([]string(nil), enc.paths...)
	enc.mu.Unlock()
	for _, p := range paths {
		if p == dropped.SrcPath {
			t.Error("superseded queue item was encoded anyway")
		}
	}
}

func TestWarmItemKeyChangesWithMtime(t *testing.T) {
	a := WarmItem{SrcPath: "/lib/a.flac", Mtime: time.Unix(1, 0), Profile: profile("x")}
	b := WarmItem{SrcPath: "/lib/a.flac", Mtime: time.Unix(2, 0), Profile: profile("x")}
	if a.Key() == b.Key() {
		t.Error("key ignores the source mtime; rescans would serve stale output")
	}
}
