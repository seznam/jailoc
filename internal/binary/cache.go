// Package binary fetches pinned release binaries into a host-side,
// content-addressed cache.
package binary

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	hashPrefix   = "sha256:"
	maxDownload  = int64(512 << 20)
	fetchTimeout = 2 * time.Minute
	maxRedirects = 10
)

var (
	errTooManyRedirects  = fmt.Errorf("stopped after %d redirects", maxRedirects)
	errRedirectNonHTTPS  = errors.New("redirect to non-HTTPS URL refused")
	errRedirectUserinfo  = errors.New("redirect URL with credentials refused")
	downloadErrorClasses = []error{
		context.DeadlineExceeded,
		context.Canceled,
		errTooManyRedirects,
		errRedirectNonHTTPS,
		errRedirectUserinfo,
	}
)

// fetcher downloads over HTTPS only. Its fields are overridable by tests.
type fetcher struct {
	client   *http.Client
	maxBytes int64
	timeout  time.Duration
}

func newFetcher(rt http.RoundTripper) fetcher {
	return fetcher{
		client: &http.Client{
			Transport:     rt,
			CheckRedirect: checkRedirect,
		},
		maxBytes: maxDownload,
		timeout:  fetchTimeout,
	}
}

// checkRedirect keeps every hop on HTTPS and drops the Referer the client
// derives from the previous (possibly signed) URL.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errTooManyRedirects
	}
	if req.URL.Scheme != "https" {
		return errRedirectNonHTTPS
	}
	if req.URL.User != nil {
		return errRedirectUserinfo
	}
	req.Header.Del("Referer")
	return nil
}

// Open returns the binary published under dir for hash, rewound and open
// read-only. dir is the final sha256 directory and hash carries the "sha256:"
// prefix. A cached file is re-hashed on every call and served without network
// access; a missing or corrupt one is replaced by a verified download from
// rawURL. The caller closes the file.
func Open(ctx context.Context, dir, rawURL, hash string) (*os.File, error) {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default HTTP transport is not an *http.Transport")
	}
	transport = transport.Clone()
	transport.DisableCompression = true
	return open(ctx, newFetcher(transport), dir, rawURL, hash)
}

func open(ctx context.Context, f fetcher, dir, rawURL, hash string) (*os.File, error) {
	want, err := parseHash(hash)
	if err != nil {
		return nil, err
	}
	name := hex.EncodeToString(want)

	cached, err := f.openVerified(dir, name, want)
	if err != nil {
		return nil, err
	}
	if cached != nil {
		return cached, nil
	}

	u, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	return f.fetch(ctx, u, dir, name, want)
}

func parseHash(hash string) ([]byte, error) {
	digest, ok := strings.CutPrefix(hash, hashPrefix)
	if !ok {
		return nil, fmt.Errorf("hash must start with %q", hashPrefix)
	}
	sum, err := hex.DecodeString(digest)
	if err != nil {
		return nil, fmt.Errorf("hash is not hex: %w", err)
	}
	if len(sum) != sha256.Size {
		return nil, fmt.Errorf("hash has %d bytes, want %d", len(sum), sha256.Size)
	}
	return sum, nil
}

// parseURL accepts only absolute HTTPS URLs without credentials. Errors never
// echo the URL, which may carry a signature.
func parseURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("invalid download URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, errors.New("download URL must use https")
	}
	if u.Hostname() == "" {
		return nil, errors.New("download URL has no host")
	}
	if u.User != nil {
		return nil, errors.New("download URL must not embed credentials")
	}
	return u, nil
}

// openVerified returns the cached file when it is a regular file within the
// size limit whose content matches want. A missing, corrupt, oversized or
// special entry (symlink, FIFO, device) yields (nil, nil) so the caller
// replaces it. A directory is never replaced: it may hold user data, so it is
// reported before any download.
func (f fetcher) openVerified(dir, name string, want []byte) (*os.File, error) {
	file, err := openCacheEntry(dir, name)
	if errors.Is(err, os.ErrNotExist) || isSymlinkOpenError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open cached binary: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("stat cached binary: %w", err)
	}
	if info.IsDir() {
		_ = file.Close()
		return nil, fmt.Errorf("cached binary path %s is a directory; move it aside and retry", filepath.Join(dir, name))
	}
	if info.Mode().IsRegular() && info.Size() <= f.maxBytes && f.hashMatches(file, want) {
		return file, nil
	}
	_ = file.Close()
	return nil, nil
}

// hashMatches re-hashes file, reading at most the download limit, and leaves it
// rewound on success.
func (f fetcher) hashMatches(file *os.File, want []byte) bool {
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(file, f.maxBytes+1)); err != nil {
		return false
	}
	if !bytes.Equal(h.Sum(nil), want) {
		return false
	}
	_, err := file.Seek(0, io.SeekStart)
	return err == nil
}

// fetch downloads u into a temporary file inside dir, verifies it against want
// and atomically renames it to name. The returned handle is a separate
// read-only descriptor, so callers cannot modify the published inode.
func (f fetcher) fetch(ctx context.Context, u *url.URL, dir, name string, want []byte) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create cache directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary file: %w", err)
	}
	published := false
	defer func() {
		_ = tmp.Close()
		if !published {
			_ = os.Remove(tmp.Name())
		}
	}()

	sum, err := f.download(ctx, u, tmp)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(sum, want) {
		return nil, fmt.Errorf("digest mismatch: got %s%x, want %s%x", hashPrefix, sum, hashPrefix, want)
	}
	if err := tmp.Sync(); err != nil {
		return nil, fmt.Errorf("sync downloaded binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close downloaded binary: %w", err)
	}
	file, err := os.Open(tmp.Name())
	if err != nil {
		return nil, fmt.Errorf("reopen downloaded binary: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("publish binary: %w", err)
	}
	published = true
	return file, nil
}

// download streams u into dst and returns the sha256 of the bytes as served;
// Content-Encoding is never undone.
func (f fetcher) download(ctx context.Context, u *url.URL, dst io.Writer) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build download request: %w", err)
	}
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, describeRequestError(u.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download from %s: unexpected status %d", u.Host, resp.StatusCode)
	}
	if resp.ContentLength > f.maxBytes {
		return nil, fmt.Errorf("download from %s exceeds %d byte limit", u.Host, f.maxBytes)
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download from %s: %w", u.Host, err)
	}
	if n > f.maxBytes {
		return nil, fmt.Errorf("download from %s exceeds %d byte limit", u.Host, f.maxBytes)
	}
	return h.Sum(nil), nil
}

// describeRequestError reports a failed request by host alone. The client's
// own messages can echo the request or a redirect Location, either of which
// may carry a signature, so only errors this package classifies are kept.
func describeRequestError(host string, err error) error {
	for _, class := range downloadErrorClasses {
		if errors.Is(err, class) {
			return fmt.Errorf("download from %s: %w", host, class)
		}
	}
	return fmt.Errorf("download from %s: request failed", host)
}
