package binary

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"strings"
	"testing"
)

const extractPayload = "#!/bin/sh\necho hello\n"

type tarEntry struct {
	name     string
	typeflag byte
	linkname string
	body     string
}

func extractTarBytes(t *testing.T, entries []tarEntry, closeArchive bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Linkname: e.linkname, Mode: 0o755}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %q: %v", e.name, err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("tar body %q: %v", e.name, err)
			}
		}
	}
	if closeArchive {
		if err := tw.Close(); err != nil {
			t.Fatalf("tar close: %v", err)
		}
	} else if err := tw.Flush(); err != nil {
		t.Fatalf("tar flush: %v", err)
	}
	return buf.Bytes()
}

func extractGzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	return extractGzipBytes(t, extractTarBytes(t, entries, true))
}

type zipEntry struct {
	name   string
	mode   os.FileMode
	method uint16
	body   string
}

func extractZipBytes(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: e.method}
		hdr.SetMode(e.mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip header %q: %v", e.name, err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatalf("zip body %q: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// extractSource writes data to a temp file and leaves the offset at the end,
// so every test also proves the source is rewound.
func extractSource(t *testing.T, data []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "src-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	return f
}

func extractErrContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil; want it to contain %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q; want it to contain %q", err.Error(), want)
	}
}

func TestCopyDefaultLimits(t *testing.T) {
	t.Parallel()

	if defaultLimits.file != 512<<20 {
		t.Fatalf("file limit = %d; want 512 MiB", defaultLimits.file)
	}
	if defaultLimits.metadata != 16<<20 {
		t.Fatalf("zip metadata limit = %d; want 16 MiB", defaultLimits.metadata)
	}
	if defaultLimits.entries != 100_000 {
		t.Fatalf("zip entry limit = %d; want 100000", defaultLimits.entries)
	}
	if defaultLimits.work < defaultLimits.file {
		t.Fatalf("work limit %d is below file limit %d", defaultLimits.work, defaultLimits.file)
	}
}

func TestCopyRaw(t *testing.T) {
	t.Parallel()

	t.Run("copies whole file from a rewound source", func(t *testing.T) {
		t.Parallel()
		var dst bytes.Buffer
		if err := Copy(&dst, extractSource(t, []byte(extractPayload)), ""); err != nil {
			t.Fatalf("Copy() error = %v", err)
		}
		if dst.String() != extractPayload {
			t.Fatalf("dst = %q; want %q", dst.String(), extractPayload)
		}
	})

	t.Run("does not sniff archives when extract is empty", func(t *testing.T) {
		t.Parallel()
		raw := buildTarGz(t, []tarEntry{{name: "tool", typeflag: tar.TypeReg, body: extractPayload}})
		var dst bytes.Buffer
		if err := Copy(&dst, extractSource(t, raw), ""); err != nil {
			t.Fatalf("Copy() error = %v", err)
		}
		if !bytes.Equal(dst.Bytes(), raw) {
			t.Fatal("raw copy altered archive bytes")
		}
	})

	t.Run("accepts file exactly at the limit", func(t *testing.T) {
		t.Parallel()
		var dst bytes.Buffer
		err := copyLimited(&dst, extractSource(t, []byte("12345678")), "", limits{file: 8, work: 64, metadata: 1 << 20, entries: 10})
		if err != nil || dst.Len() != 8 {
			t.Fatalf("copyLimited() = %v, %d bytes; want nil, 8", err, dst.Len())
		}
	})

	t.Run("rejects file over the limit without writing past it", func(t *testing.T) {
		t.Parallel()
		var dst bytes.Buffer
		err := copyLimited(&dst, extractSource(t, []byte("123456789")), "", limits{file: 8, work: 64, metadata: 1 << 20, entries: 10})
		extractErrContains(t, err, "exceeds")
		if dst.Len() > 8 {
			t.Fatalf("wrote %d bytes; want at most 8", dst.Len())
		}
	})
}

func TestCopyExtract(t *testing.T) {
	t.Parallel()

	tarGz := func(entries ...tarEntry) []byte { return buildTarGz(t, entries) }
	zipOf := func(entries ...zipEntry) []byte { return extractZipBytes(t, entries) }
	reg := func(name string) tarEntry { return tarEntry{name: name, typeflag: tar.TypeReg, body: extractPayload} }
	zreg := func(name string) zipEntry {
		return zipEntry{name: name, mode: 0o755, method: zip.Deflate, body: extractPayload}
	}

	tests := []struct {
		name    string
		data    []byte
		extract string
		wantErr string
	}{
		{
			name: "tar.gz exact file among dot-prefixed entries and directories",
			data: tarGz(
				tarEntry{name: "./", typeflag: tar.TypeDir},
				tarEntry{name: "./pkg/", typeflag: tar.TypeDir},
				reg("./pkg/README"),
				reg("pkg/bin/tool"),
				tarEntry{name: "pkg/lib", typeflag: tar.TypeSymlink, linkname: "bin"},
			),
			extract: "pkg/bin/tool",
		},
		{
			name: "tar.gz top-level file",
			data: tarGz(reg("tool")), extract: "tool",
		},
		{
			name: "zip nested file with directory entries",
			data: zipOf(
				zipEntry{name: "pkg/", mode: os.ModeDir | 0o755},
				zreg("pkg/README"),
				zreg("pkg/bin/tool"),
			),
			extract: "pkg/bin/tool",
		},
		{
			name:    "zip stored file",
			data:    zipOf(zipEntry{name: "tool", mode: 0o755, method: zip.Store, body: extractPayload}),
			extract: "tool",
		},
		{
			name: "tar.gz missing", data: tarGz(reg("other")), extract: "tool",
			wantErr: "not found",
		},
		{
			name: "zip missing", data: zipOf(zreg("other")), extract: "tool",
			wantErr: "not found",
		},
		{
			name: "tar.gz selecting a directory",
			data: tarGz(tarEntry{name: "bin", typeflag: tar.TypeDir}), extract: "bin",
			wantErr: "not a regular file",
		},
		{
			name: "tar.gz selecting a symlink",
			data: tarGz(reg("real"), tarEntry{name: "tool", typeflag: tar.TypeSymlink, linkname: "real"}), extract: "tool",
			wantErr: "not a regular file",
		},
		{
			name: "tar.gz selecting a hard link",
			data: tarGz(reg("real"), tarEntry{name: "tool", typeflag: tar.TypeLink, linkname: "real"}), extract: "tool",
			wantErr: "not a regular file",
		},
		{
			name: "zip selecting a symlink",
			data: zipOf(zipEntry{name: "tool", mode: os.ModeSymlink | 0o777, method: zip.Store, body: "real"}), extract: "tool",
			wantErr: "not a regular file",
		},
		{
			name: "zip selecting a directory",
			data: zipOf(zipEntry{name: "bin", mode: os.ModeDir | 0o755}), extract: "bin",
			wantErr: "not a regular file",
		},
		{
			name: "tar.gz exact duplicate",
			data: tarGz(reg("bin/tool"), reg("bin/tool")), extract: "bin/tool",
			wantErr: "multiple entries",
		},
		{
			name: "tar.gz dot-prefixed entry does not match",
			data: tarGz(reg("./bin/tool")), extract: "bin/tool",
			wantErr: "not found",
		},
		{
			name: "tar.gz dot-prefixed entry is not a duplicate",
			data: tarGz(reg("./bin/tool"), reg("bin/tool")), extract: "bin/tool",
		},
		{
			name: "tar.gz double-slash entry does not match",
			data: tarGz(reg("bin//tool")), extract: "bin/tool",
			wantErr: "not found",
		},
		{
			name: "tar.gz directory entry with slash does not match its name",
			data: tarGz(tarEntry{name: "bin/", typeflag: tar.TypeDir}), extract: "bin",
			wantErr: "not found",
		},
		{
			name: "zip dot-prefixed entry does not match",
			data: zipOf(zreg("./bin/tool")), extract: "bin/tool",
			wantErr: "not found",
		},
		{
			name: "zip dot-prefixed entry is not a duplicate",
			data: zipOf(zreg("./bin/tool"), zreg("bin/tool")), extract: "bin/tool",
		},
		{
			name: "zip double-slash entry does not match",
			data: zipOf(zreg("bin//tool")), extract: "bin/tool",
			wantErr: "not found",
		},
		{
			name: "zip duplicate",
			data: zipOf(zreg("tool"), zreg("tool")), extract: "tool",
			wantErr: "multiple entries",
		},
		{
			name: "tar.gz traversal entry anywhere",
			data: tarGz(reg("tool"), reg("../evil")), extract: "tool",
			wantErr: "unsafe",
		},
		{
			name: "tar.gz traversal hidden in the selected name",
			data: tarGz(reg("a/../tool")), extract: "tool",
			wantErr: "unsafe",
		},
		{
			name: "tar.gz absolute entry",
			data: tarGz(reg("tool"), reg("/etc/passwd")), extract: "tool",
			wantErr: "unsafe",
		},
		{
			name: "zip traversal entry anywhere",
			data: zipOf(zreg("tool"), zreg("../evil")), extract: "tool",
			wantErr: "unsafe",
		},
		{
			name: "zip backslash entry",
			data: zipOf(zreg("tool"), zreg(`a\b`)), extract: "tool",
			wantErr: "unsafe",
		},
		{name: "invalid extract absolute", data: tarGz(reg("tool")), extract: "/tool", wantErr: "invalid extract"},
		{name: "invalid extract parent", data: tarGz(reg("tool")), extract: "../tool", wantErr: "invalid extract"},
		{name: "invalid extract embedded parent", data: tarGz(reg("tool")), extract: "a/../tool", wantErr: "invalid extract"},
		{name: "invalid extract dot", data: tarGz(reg("tool")), extract: ".", wantErr: "invalid extract"},
		{name: "invalid extract dot prefix", data: tarGz(reg("tool")), extract: "./tool", wantErr: "invalid extract"},
		{name: "invalid extract trailing slash", data: tarGz(reg("tool")), extract: "tool/", wantErr: "invalid extract"},
		{name: "invalid extract double slash", data: tarGz(reg("a/tool")), extract: "a//tool", wantErr: "invalid extract"},
		{name: "invalid extract backslash", data: tarGz(reg("tool")), extract: `a\tool`, wantErr: "invalid extract"},
		{name: "plain text is not an archive", data: []byte("hello world, not an archive"), extract: "tool", wantErr: "unrecognized"},
		{name: "empty source", data: nil, extract: "tool", wantErr: "unrecognized"},
		{name: "bare tar is not accepted", data: extractTarBytes(t, []tarEntry{reg("tool")}, true), extract: "tool", wantErr: "unrecognized"},
		{name: "gzip of garbage", data: extractGzipBytes(t, []byte("not a tar archive at all, just text")), extract: "tool", wantErr: "tar"},
		{name: "gzip with truncated stream", data: tarGz(reg("tool"), reg("tail"))[:60], extract: "tool", wantErr: "tar"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var dst bytes.Buffer
			err := Copy(&dst, extractSource(t, tt.data), tt.extract)
			if tt.wantErr != "" {
				extractErrContains(t, err, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("Copy() error = %v", err)
			}
			if dst.String() != extractPayload {
				t.Fatalf("dst = %q; want %q", dst.String(), extractPayload)
			}
		})
	}
}

func TestCopyExtractBounds(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", 4096)
	lim := limits{file: 1024, work: 8192, metadata: 1 << 20, entries: 10}

	tests := []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{
			name:    "tar.gz selected file over the file limit",
			data:    buildTarGz(t, []tarEntry{{name: "tool", typeflag: tar.TypeReg, body: big[:1025]}}),
			wantErr: "exceeds",
		},
		{
			name:    "zip selected file over the file limit",
			data:    extractZipBytes(t, []zipEntry{{name: "tool", mode: 0o755, method: zip.Deflate, body: big[:1025]}}),
			wantErr: "exceeds",
		},
		{
			name: "tar.gz total decompression over the work limit",
			data: buildTarGz(t, []tarEntry{
				{name: "pad1", typeflag: tar.TypeReg, body: big},
				{name: "pad2", typeflag: tar.TypeReg, body: big},
				{name: "tool", typeflag: tar.TypeReg, body: extractPayload},
			}),
			wantErr: "decompressed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var dst bytes.Buffer
			err := copyLimited(&dst, extractSource(t, tt.data), "tool", lim)
			extractErrContains(t, err, tt.wantErr)
		})
	}

	t.Run("tar.gz selected file exactly at the file limit", func(t *testing.T) {
		t.Parallel()
		data := buildTarGz(t, []tarEntry{{name: "tool", typeflag: tar.TypeReg, body: big[:1024]}})
		var dst bytes.Buffer
		if err := copyLimited(&dst, extractSource(t, data), "tool", lim); err != nil || dst.Len() != 1024 {
			t.Fatalf("copyLimited() = %v, %d bytes; want nil, 1024", err, dst.Len())
		}
	})
}

func TestCopyExtractMalformed(t *testing.T) {
	t.Parallel()

	t.Run("tar entry shorter than its header size", func(t *testing.T) {
		t.Parallel()
		raw := extractTarBytes(t, []tarEntry{{name: "tool", typeflag: tar.TypeReg, body: strings.Repeat("y", 600)}}, false)
		data := extractGzipBytes(t, raw[:512+100])
		err := Copy(&bytes.Buffer{}, extractSource(t, data), "tool")
		extractErrContains(t, err, "unexpected EOF")
	})

	t.Run("gzip trailer missing after the selected file", func(t *testing.T) {
		t.Parallel()
		data := buildTarGz(t, []tarEntry{
			{name: "tool", typeflag: tar.TypeReg, body: extractPayload},
			{name: "pad", typeflag: tar.TypeReg, body: strings.Repeat("z", 2000)},
		})
		err := Copy(&bytes.Buffer{}, extractSource(t, data[:len(data)-12]), "tool")
		if err == nil {
			t.Fatal("Copy() error = nil; want truncated gzip to fail")
		}
	})

	t.Run("gzip checksum mismatch", func(t *testing.T) {
		t.Parallel()
		data := buildTarGz(t, []tarEntry{{name: "tool", typeflag: tar.TypeReg, body: extractPayload}})
		data[len(data)-8] ^= 0xff // CRC32 in the gzip trailer
		err := Copy(&bytes.Buffer{}, extractSource(t, data), "tool")
		extractErrContains(t, err, "checksum")
	})

	t.Run("zip truncated", func(t *testing.T) {
		t.Parallel()
		data := extractZipBytes(t, []zipEntry{{name: "tool", mode: 0o755, method: zip.Deflate, body: extractPayload}})
		err := Copy(&bytes.Buffer{}, extractSource(t, data[:len(data)-10]), "tool")
		extractErrContains(t, err, "zip")
	})

	t.Run("zip content corrupted", func(t *testing.T) {
		t.Parallel()
		data := extractZipBytes(t, []zipEntry{{name: "tool", mode: 0o755, method: zip.Store, body: extractPayload}})
		i := bytes.Index(data, []byte(extractPayload))
		if i < 0 {
			t.Fatal("stored payload not found in zip")
		}
		data[i] ^= 0xff
		err := Copy(&bytes.Buffer{}, extractSource(t, data), "tool")
		extractErrContains(t, err, "checksum")
	})
}

func TestCopyZipDirectoryBounds(t *testing.T) {
	t.Parallel()

	manyEntries := func(n int) []byte {
		entries := make([]zipEntry, n)
		for i := range entries {
			entries[i] = zipEntry{name: fmt.Sprintf("dir/file-%04d", i), mode: 0o644, method: zip.Store}
		}
		entries[n-1] = zipEntry{name: "tool", mode: 0o755, method: zip.Store, body: extractPayload}
		return extractZipBytes(t, entries)
	}
	data := manyEntries(200)

	t.Run("accepts a directory within both limits", func(t *testing.T) {
		t.Parallel()
		var dst bytes.Buffer
		err := copyLimited(&dst, extractSource(t, data), "tool", limits{file: 1024, work: 1024, metadata: 1 << 20, entries: 200})
		if err != nil || dst.String() != extractPayload {
			t.Fatalf("copyLimited() = %v, %q; want nil, payload", err, dst.String())
		}
	})

	t.Run("rejects too many entries", func(t *testing.T) {
		t.Parallel()
		err := copyLimited(&bytes.Buffer{}, extractSource(t, data), "tool", limits{file: 1024, work: 1024, metadata: 1 << 20, entries: 199})
		extractErrContains(t, err, "entries")
	})

	t.Run("stops reading the directory at the metadata budget", func(t *testing.T) {
		t.Parallel()
		// The entry limit is far above the entry count, so only the budget on
		// reads made while zip.NewReader builds its metadata can stop this.
		err := copyLimited(&bytes.Buffer{}, extractSource(t, data), "tool", limits{file: 1024, work: 1024, metadata: 4096, entries: 1_000_000})
		extractErrContains(t, err, "metadata")
	})

	t.Run("budget does not apply to reading the selected entry", func(t *testing.T) {
		t.Parallel()
		body := strings.Repeat("b", 64<<10)
		small := extractZipBytes(t, []zipEntry{{name: "tool", mode: 0o755, method: zip.Store, body: body}})
		var dst bytes.Buffer
		err := copyLimited(&dst, extractSource(t, small), "tool", limits{file: 1 << 20, work: 1 << 20, metadata: 2048, entries: 10})
		if err != nil || dst.Len() != len(body) {
			t.Fatalf("copyLimited() = %v, %d bytes; want nil, %d", err, dst.Len(), len(body))
		}
	})
}
