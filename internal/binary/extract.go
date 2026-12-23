package binary

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// limits bound the work Copy does for one source file.
type limits struct {
	// file caps the bytes written to dst.
	file int64
	// work caps the decompressed bytes read while scanning a tar.gz.
	work int64
	// metadata caps the bytes read while parsing a zip's central directory.
	metadata int64
	// entries caps the entries a zip may hold.
	entries int
}

var defaultLimits = limits{file: 512 << 20, work: 1 << 30, metadata: 16 << 20, entries: 100_000}

type archiveFormat int

const (
	formatZip archiveFormat = iota
	formatTarGz
)

// Copy writes the binary held by src to dst. src must already be verified.
// It is rewound before reading.
//
// An empty extract copies src as is. Otherwise src must be a ZIP or tar.gz
// archive, detected by content, and extract must be the clean slash-separated
// path of exactly one regular file in it. Entries match by their exact stored
// name, so "./bin/tool" and "bin//tool" never select "bin/tool". Nothing is
// unpacked to disk. At most 512 MiB are written, a tar.gz is decompressed for
// at most 1 GiB in total, and a zip may hold 100,000 entries whose central
// directory is read through a 16 MiB budget.
//
// dst may hold partial output after an error; the caller must discard it.
func Copy(dst io.Writer, src *os.File, extract string) error {
	return copyLimited(dst, src, extract, defaultLimits)
}

func copyLimited(dst io.Writer, src *os.File, extract string, lim limits) error {
	if extract != "" {
		if err := validateExtract(extract); err != nil {
			return err
		}
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind source: %w", err)
	}
	if extract == "" {
		if err := copyBounded(dst, src, lim.file); err != nil {
			return fmt.Errorf("copy binary: %w", err)
		}
		return nil
	}

	format, err := detectFormat(src)
	if err != nil {
		return err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind source: %w", err)
	}
	switch format {
	case formatZip:
		return extractZip(dst, src, extract, lim)
	case formatTarGz:
		return extractTarGz(dst, src, extract, lim)
	default:
		return fmt.Errorf("unsupported archive format %d", format)
	}
}

func detectFormat(src io.Reader) (archiveFormat, error) {
	var magic [4]byte
	n, err := io.ReadFull(src, magic[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("read archive magic: %w", err)
	}
	head := magic[:n]
	switch {
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		return formatTarGz, nil
	case len(head) == 4 && string(head[:2]) == "PK" && (head[2] == 3 && head[3] == 4 || head[2] == 5 && head[3] == 6):
		return formatZip, nil
	default:
		return 0, errors.New("unrecognized archive: expected ZIP or tar.gz content")
	}
}

func extractZip(dst io.Writer, src *os.File, extract string, lim limits) error {
	info, err := src.Stat()
	if err != nil {
		return fmt.Errorf("stat source: %w", err)
	}
	// zip.NewReader allocates a File per central directory record, and the
	// record count it checks is attacker-controlled; the budget on its reads
	// bounds that memory before any record is trusted.
	meta := &metadataReader{r: src, left: lim.metadata}
	// Depending on GODEBUG zipinsecurepath, Go may report unsafe names as
	// zip.ErrInsecurePath; checkEntryName rejects the same names below either way.
	zr, err := zip.NewReader(meta, info.Size())
	meta.unlimited = true
	if errors.Is(err, zip.ErrInsecurePath) {
		return fmt.Errorf("unsafe entry name in zip: %w", err)
	}
	if err != nil {
		return fmt.Errorf("read zip: %w", err)
	}
	if len(zr.File) > lim.entries {
		return fmt.Errorf("zip has %d entries; limit is %d", len(zr.File), lim.entries)
	}

	var match *zip.File
	for _, f := range zr.File {
		if err := checkEntryName(f.Name); err != nil {
			return err
		}
		if f.Name != extract {
			continue
		}
		if match != nil {
			return fmt.Errorf("multiple entries match %q", extract)
		}
		match = f
	}
	if match == nil {
		return fmt.Errorf("%q not found in archive", extract)
	}
	if !match.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file", extract)
	}
	if lim.file < 0 || match.UncompressedSize64 > uint64(lim.file) {
		return fmt.Errorf("%q is %d bytes; exceeds %d byte limit", extract, match.UncompressedSize64, lim.file)
	}

	rc, err := match.Open()
	if err != nil {
		return fmt.Errorf("open %q in zip: %w", extract, err)
	}
	defer func() { _ = rc.Close() }() // read-only entry; the copy error is what matters
	if err := copyBounded(dst, rc, lim.file); err != nil {
		return fmt.Errorf("copy %q from zip: %w", extract, err)
	}
	return nil
}

func extractTarGz(dst io.Writer, src io.Reader, extract string, lim limits) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("read gzip: %w", err)
	}
	defer func() { _ = gz.Close() }() // never fails on a reader we do not own

	budget := &budgetReader{r: gz, left: lim.work}
	tr := tar.NewReader(budget)
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if err := checkEntryName(hdr.Name); err != nil {
			return err
		}
		if hdr.Name != extract {
			continue
		}
		if found {
			return fmt.Errorf("multiple entries match %q", extract)
		}
		found = true
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("%q is not a regular file", extract)
		}
		if hdr.Size > lim.file {
			return fmt.Errorf("%q is %d bytes; exceeds %d byte limit", extract, hdr.Size, lim.file)
		}
		if err := copyBounded(dst, tr, hdr.Size); err != nil {
			return fmt.Errorf("copy %q from tar: %w", extract, err)
		}
	}
	// tar stops at its end marker; draining verifies the gzip trailer.
	if _, err := io.Copy(io.Discard, budget); err != nil {
		return fmt.Errorf("read gzip: %w", err)
	}
	if !found {
		return fmt.Errorf("%q not found in archive", extract)
	}
	return nil
}

// validateExtract accepts only a clean, relative, slash-separated path.
func validateExtract(extract string) error {
	if extract == "." || extract != path.Clean(extract) {
		return fmt.Errorf("invalid extract %q: want a clean relative path", extract)
	}
	if err := checkEntryName(extract); err != nil {
		return fmt.Errorf("invalid extract %q: %w", extract, err)
	}
	return nil
}

// checkEntryName rejects absolute paths, backslashes, NUL and ".." components.
// It only judges safety; entries match extract by exact name, so "./x", "x/"
// and "a//x" are accepted but never select "x".
func checkEntryName(name string) error {
	if strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf("unsafe entry name %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return fmt.Errorf("unsafe entry name %q", name)
		}
	}
	return nil
}

// copyBounded copies at most limit bytes from r to dst and fails if r holds more.
func copyBounded(dst io.Writer, r io.Reader, limit int64) error {
	if _, err := io.Copy(dst, io.LimitReader(r, limit)); err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	var probe [1]byte
	switch _, err := io.ReadFull(r, probe[:]); {
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return fmt.Errorf("read past end: %w", err)
	default:
		return fmt.Errorf("content exceeds %d byte limit", limit)
	}
}

// budgetReader fails, rather than ending silently, once more than left bytes
// are read, so a decompression bomb cannot look like a short archive.
type budgetReader struct {
	r    io.Reader
	left int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if b.left <= 0 {
		// Only an end-of-stream may pass once the budget is spent.
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, errors.New("archive exceeds decompressed size limit")
		}
		return 0, err
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
}

// metadataReader fails, rather than truncating, once more than left bytes are
// requested through it. unlimited lifts the budget after zip.NewReader, so
// reading the selected entry is bounded by the file limit instead.
type metadataReader struct {
	r         io.ReaderAt
	left      int64
	unlimited bool
}

func (m *metadataReader) ReadAt(p []byte, off int64) (int, error) {
	if !m.unlimited {
		if int64(len(p)) > m.left {
			return 0, errors.New("zip metadata exceeds size limit")
		}
		m.left -= int64(len(p))
	}
	return m.r.ReadAt(p, off)
}
