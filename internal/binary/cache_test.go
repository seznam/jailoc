package binary

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const signedQuery = "sig=TOPSECRET"

func digestOf(content []byte) (hash, name string) {
	sum := sha256.Sum256(content)
	name = hex.EncodeToString(sum[:])
	return "sha256:" + name, name
}

func assertContains(t *testing.T, s, substr string) {
	t.Helper()
	if !strings.Contains(s, substr) {
		t.Errorf("expected %q to contain %q", s, substr)
	}
}

func assertNotContains(t *testing.T, s, substr string) {
	t.Helper()
	if strings.Contains(s, substr) {
		t.Errorf("expected %q not to contain %q", s, substr)
	}
}

func readAll(t *testing.T, f *os.File) []byte {
	t.Helper()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read returned file: %v", err)
	}
	return got
}

// newTLSServer serves handler over TLS and returns it with a fetcher trusting it.
func newTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, fetcher) {
	t.Helper()
	ts := httptest.NewTLSServer(handler)
	t.Cleanup(ts.Close)
	return ts, newFetcher(ts.Client().Transport)
}

func contentServer(t *testing.T, content []byte, hits *atomic.Int32) (*httptest.Server, fetcher) {
	t.Helper()
	return newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(content)
	}))
}

func sampleHash(t *testing.T) string {
	t.Helper()
	hash, _ := digestOf([]byte("x"))
	return hash
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	names := make([]string, 0, len(list))
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

func TestOpenDownloadsVerifiesAndPublishes(t *testing.T) {
	t.Parallel()
	content := []byte("binary payload")
	hash, name := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := filepath.Join(t.TempDir(), "nested", "digest")

	file, err := open(context.Background(), f, dir, ts.URL+"/bin?"+signedQuery, hash)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })

	if got := readAll(t, file); !bytes.Equal(got, content) {
		t.Errorf("returned file is not rewound: got %q", got)
	}
	if got := entries(t, dir); len(got) != 1 || got[0] != name {
		t.Errorf("dir entries = %v, want only %q", got, name)
	}
	published, err := fs.ReadFile(os.DirFS(dir), name)
	if err != nil || !bytes.Equal(published, content) {
		t.Errorf("published file = %q, %v", published, err)
	}
}

func TestOpenNormalizesUppercaseHash(t *testing.T) {
	t.Parallel()
	content := []byte("case")
	hash, name := digestOf(content)
	upper := "sha256:" + strings.ToUpper(strings.TrimPrefix(hash, "sha256:"))
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := t.TempDir()

	file, err := open(context.Background(), f, dir, ts.URL, upper)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = file.Close()
	if got := entries(t, dir); len(got) != 1 || got[0] != name {
		t.Errorf("dir entries = %v, want only lowercase %q", got, name)
	}
}

func TestOpenCacheHitIsOffline(t *testing.T) {
	t.Parallel()
	content := []byte("cached")
	hash, _ := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := t.TempDir()
	rawURL := ts.URL + "/bin"

	first, err := open(context.Background(), f, dir, rawURL, hash)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	_ = first.Close()
	ts.Close()

	second, err := open(context.Background(), f, dir, rawURL, hash)
	if err != nil {
		t.Fatalf("offline open: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })
	if got := readAll(t, second); !bytes.Equal(got, content) {
		t.Errorf("cached content = %q, want %q", got, content)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
	}
}

func TestOpenReplacesCorruptCacheEntry(t *testing.T) {
	t.Parallel()
	content := []byte("the genuine bytes")
	hash, name := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}

	file, err := open(context.Background(), f, dir, ts.URL, hash)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })

	if got := readAll(t, file); !bytes.Equal(got, content) {
		t.Errorf("content = %q, want %q", got, content)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
	}
	published, err := fs.ReadFile(os.DirFS(dir), name)
	if err != nil || !bytes.Equal(published, content) {
		t.Errorf("published file = %q, %v; corrupt entry not replaced", published, err)
	}
}

func TestOpenRefusesDirectoryAtDigestPathBeforeDownload(t *testing.T) {
	t.Parallel()
	content := []byte("genuine")
	hash, name := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := []byte("user data")
	if err := os.WriteFile(filepath.Join(path, "keep"), keep, 0o600); err != nil {
		t.Fatal(err)
	}

	file, err := open(context.Background(), f, dir, ts.URL+"/bin?"+signedQuery, hash)
	if err == nil {
		_ = file.Close()
		t.Fatal("expected error for directory at digest path")
	}
	assertContains(t, err.Error(), path)
	assertContains(t, err.Error(), "directory")
	assertContains(t, err.Error(), "move it aside")
	assertNotContains(t, err.Error(), signedQuery)
	if n := hits.Load(); n != 0 {
		t.Errorf("server hits = %d, want 0", n)
	}
	got, err := fs.ReadFile(os.DirFS(path), "keep")
	if err != nil || !bytes.Equal(got, keep) {
		t.Errorf("directory contents = %q, %v; want preserved", got, err)
	}
	if got := entries(t, dir); len(got) != 1 || got[0] != name {
		t.Errorf("dir entries = %v, want only %q", got, name)
	}
}

func TestOpenRejectsDigestMismatch(t *testing.T) {
	t.Parallel()
	hash, name := digestOf([]byte("expected"))
	var hits atomic.Int32
	ts, f := contentServer(t, []byte("something else"), &hits)
	dir := t.TempDir()

	file, err := open(context.Background(), f, dir, ts.URL, hash)
	if err == nil {
		_ = file.Close()
		t.Fatal("expected digest mismatch error")
	}
	assertContains(t, err.Error(), "digest mismatch")
	if got := entries(t, dir); len(got) != 0 {
		t.Errorf("dir entries = %v, want none (name %s must not be published)", got, name)
	}
}

func TestOpenRejectsInvalidHash(t *testing.T) {
	t.Parallel()
	valid := strings.Repeat("ab", 32)
	tests := []struct {
		name string
		hash string
	}{
		{"empty", ""},
		{"no prefix", valid},
		{"other algorithm", "sha512:" + valid},
		{"short", "sha256:abcd"},
		{"not hex", "sha256:" + strings.Repeat("zz", 32)},
		{"path traversal", "sha256:../" + valid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			file, err := open(context.Background(), newFetcher(http.DefaultTransport), dir, "https://example.invalid/bin", tt.hash)
			if err == nil {
				_ = file.Close()
				t.Fatal("expected error")
			}
			assertContains(t, err.Error(), "hash")
			if got := entries(t, dir); len(got) != 0 {
				t.Errorf("dir entries = %v, want none", got)
			}
		})
	}
}

func TestOpenRejectsNonHTTPSURL(t *testing.T) {
	t.Parallel()
	hash, _ := digestOf([]byte("x"))
	tests := []struct {
		name   string
		rawURL string
	}{
		{"http", "http://example.invalid/bin?" + signedQuery},
		{"file", "file:///etc/passwd"},
		{"no host", "https:///bin"},
		{"garbage", "://" + signedQuery},
		{"userinfo", "https://user:" + signedQuery + "@example.invalid/bin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			file, err := open(context.Background(), newFetcher(http.DefaultTransport), t.TempDir(), tt.rawURL, hash)
			if err == nil {
				_ = file.Close()
				t.Fatal("expected error")
			}
			assertNotContains(t, err.Error(), signedQuery)
		})
	}
}

func TestOpenFollowsHTTPSRedirectWithoutLeakingReferer(t *testing.T) {
	t.Parallel()
	content := []byte("redirected")
	hash, _ := digestOf(content)
	var referer atomic.Value
	referer.Store("")
	ts, f := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			referer.Store(r.Header.Get("Referer"))
			_, _ = w.Write(content)
		}
	}))

	file, err := open(context.Background(), f, t.TempDir(), ts.URL+"/start?"+signedQuery, hash)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if got := readAll(t, file); !bytes.Equal(got, content) {
		t.Errorf("content = %q", got)
	}
	if got := referer.Load().(string); got != "" {
		t.Errorf("Referer sent on redirect = %q, want none", got)
	}
}

func TestOpenRefusesRedirectToHTTP(t *testing.T) {
	t.Parallel()
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
	}))
	t.Cleanup(plain.Close)
	ts, f := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/bin?"+signedQuery, http.StatusFound)
	}))

	file, err := open(context.Background(), f, t.TempDir(), ts.URL+"/start?"+signedQuery, sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected redirect refusal")
	}
	assertContains(t, err.Error(), "non-HTTPS")
	assertNotContains(t, err.Error(), signedQuery)
	if n := plainHits.Load(); n != 0 {
		t.Errorf("plain HTTP server hit %d times, want 0", n)
	}
}

func TestOpenStopsRedirectLoop(t *testing.T) {
	t.Parallel()
	ts, f := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/loop?"+signedQuery, http.StatusFound)
	}))

	file, err := open(context.Background(), f, t.TempDir(), ts.URL+"/loop", sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected redirect limit error")
	}
	assertContains(t, err.Error(), "redirects")
	assertNotContains(t, err.Error(), signedQuery)
}

func TestOpenMalformedRedirectHidesLocation(t *testing.T) {
	t.Parallel()
	ts, f := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://example.invalid/%zz?"+signedQuery)
		w.WriteHeader(http.StatusFound)
	}))

	file, err := open(context.Background(), f, t.TempDir(), ts.URL+"/start", sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected malformed redirect error")
	}
	assertNotContains(t, err.Error(), signedQuery)
	assertNotContains(t, err.Error(), "%zz")
}

func TestOpenRefusesRedirectWithCredentials(t *testing.T) {
	t.Parallel()
	ts, f := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://user:pass@example.invalid/final?"+signedQuery)
		w.WriteHeader(http.StatusFound)
	}))

	file, err := open(context.Background(), f, t.TempDir(), ts.URL+"/start", sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected redirect refusal")
	}
	assertContains(t, err.Error(), "credentials")
	assertNotContains(t, err.Error(), signedQuery)
	assertNotContains(t, err.Error(), "pass")
}

func TestOpenPreservesCancellation(t *testing.T) {
	t.Parallel()
	ts, f := newTLSServer(t, http.NotFoundHandler())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	file, err := open(ctx, f, t.TempDir(), ts.URL+"/bin?"+signedQuery, sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	assertNotContains(t, err.Error(), signedQuery)
}

func TestOpenRejectsOversizedCacheEntry(t *testing.T) {
	t.Parallel()
	content := bytes.Repeat([]byte("a"), 100)
	hash, name := digestOf(content)
	ts, f := newTLSServer(t, http.NotFoundHandler())
	f.maxBytes = 99
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
		t.Fatal(err)
	}

	file, err := open(context.Background(), f, dir, ts.URL, hash)
	if err == nil {
		_ = file.Close()
		t.Fatal("expected oversized cache entry to be refused and re-download to fail")
	}
	assertContains(t, err.Error(), "404")
}

func TestOpenDoesNotDecompress(t *testing.T) {
	t.Parallel()
	gzipped := []byte("\x1f\x8b\x08\x00 pretend gzip stream")
	hash, _ := digestOf(gzipped)
	ts, f := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gzipped)
	}))

	file, err := open(context.Background(), f, t.TempDir(), ts.URL, hash)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if got := readAll(t, file); !bytes.Equal(got, gzipped) {
		t.Errorf("content = %q, want raw bytes %q", got, gzipped)
	}
}

func TestOpenHTTPStatusErrorHidesURL(t *testing.T) {
	t.Parallel()
	ts, f := newTLSServer(t, http.NotFoundHandler())

	file, err := open(context.Background(), f, t.TempDir(), ts.URL+"/bin?"+signedQuery, sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected status error")
	}
	assertContains(t, err.Error(), "404")
	assertNotContains(t, err.Error(), signedQuery)
	assertNotContains(t, err.Error(), "/bin")
}

func TestOpenTransportErrorHidesURL(t *testing.T) {
	t.Parallel()
	ts, f := newTLSServer(t, http.NotFoundHandler())
	rawURL := ts.URL + "/bin?" + signedQuery
	ts.Close()

	file, err := open(context.Background(), f, t.TempDir(), rawURL, sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected transport error")
	}
	assertNotContains(t, err.Error(), signedQuery)
	assertNotContains(t, err.Error(), "/bin")
}

func TestOpenEnforcesSizeLimit(t *testing.T) {
	t.Parallel()
	content := bytes.Repeat([]byte("a"), 100)
	hash, _ := digestOf(content)
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"declared length", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(content) }},
		{"chunked", func(w http.ResponseWriter, _ *http.Request) {
			for i := 0; i < len(content); i += 10 {
				_, _ = w.Write(content[i : i+10])
				w.(http.Flusher).Flush()
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts, f := newTLSServer(t, tt.handler)
			f.maxBytes = 99
			dir := t.TempDir()

			file, err := open(context.Background(), f, dir, ts.URL, hash)
			if err == nil {
				_ = file.Close()
				t.Fatal("expected size limit error")
			}
			assertContains(t, err.Error(), "exceeds")
			if got := entries(t, dir); len(got) != 0 {
				t.Errorf("dir entries = %v, want none", got)
			}
		})
	}
}

func TestOpenAcceptsExactlyLimitSize(t *testing.T) {
	t.Parallel()
	content := bytes.Repeat([]byte("a"), 100)
	hash, _ := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	f.maxBytes = 100

	file, err := open(context.Background(), f, t.TempDir(), ts.URL, hash)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = file.Close()
}

func TestDefaultLimits(t *testing.T) {
	t.Parallel()
	f := newFetcher(http.DefaultTransport)
	if f.maxBytes != 512<<20 {
		t.Errorf("maxBytes = %d, want 512 MiB", f.maxBytes)
	}
	if f.timeout != 2*time.Minute {
		t.Errorf("timeout = %v, want 2m", f.timeout)
	}
}

func TestOpenTimesOut(t *testing.T) {
	t.Parallel()
	ts, f := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	f.timeout = 50 * time.Millisecond
	dir := t.TempDir()

	file, err := open(context.Background(), f, dir, ts.URL, sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want deadline exceeded", err)
	}
	if got := entries(t, dir); len(got) != 0 {
		t.Errorf("dir entries = %v, want none", got)
	}
}

func TestOpenConcurrent(t *testing.T) {
	t.Parallel()
	content := bytes.Repeat([]byte("concurrent"), 1000)
	hash, name := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := t.TempDir()

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			file, err := open(context.Background(), f, dir, ts.URL, hash)
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = file.Close() }()
			got, err := io.ReadAll(file)
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, content) {
				errs <- errors.New("content mismatch")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("worker: %v", err)
	}
	if got := entries(t, dir); len(got) != 1 || got[0] != name {
		t.Errorf("dir entries = %v, want only %q", got, name)
	}
}

func TestOpenPublicEntryPointValidatesInput(t *testing.T) {
	t.Parallel()
	file, err := Open(context.Background(), t.TempDir(), "http://example.invalid/bin", sampleHash(t))
	if err == nil {
		_ = file.Close()
		t.Fatal("expected error for non-HTTPS URL")
	}
}
