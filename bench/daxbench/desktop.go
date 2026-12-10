//go:build darwin || linux

package main

// The desktop prototype moves the frames of the real desktop to a host-side
// encoder and the encoded stream back, through two ring files in the DAX
// share:
//
//   - desktop.ring, written by "daxbench capture" in the guest: the bench
//     ring header plus control words (IDR requests, bit rate, frame rate) and
//     per-slot metadata (size, capture time), then frame slots the X server
//     fills straight from its framebuffer (MIT-SHM on the ring file).
//   - stream.ring, written by "daxbench serve" on the host: a byte ring of
//     encoded access units (Annex-B H.264), each behind a 32-byte record
//     header.
//
// The guest creates both files, so its DAX mappings exist before the host
// writes, and publishes them by renaming them into place once their headers
// are valid.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	desktopRingName = "desktop.ring"
	streamRingName  = "stream.ring"
)

// Control words and slot metadata of desktop.ring, after the bench words.
const (
	wIDR       = 16 // IDR requests: the guest increments it
	wBitrate   = 17 // target bit rate in kbit/s
	wFrameRate = 18 // target frame rate in mHz
	metaBase   = 64 // per-slot metadata, metaWords words per slot
	metaWords  = 4
)

// Slot metadata words.
const (
	mWidth   = iota // frame width; rows are width*4 bytes
	mHeight         // frame height
	mCapture        // guest CLOCK_MONOTONIC ns before the X server copied the frame
)

// maxDesktopSlots is how many slots fit the metadata area of the header.
const maxDesktopSlots = (headerSize/8 - metaBase) / metaWords

func (r *ring) meta(seq uint64, i int) *atomic.Uint64 {
	return r.word(metaBase + int(seq%uint64(r.slots))*metaWords + i) //nolint:gosec // G115: slot counts are 1..maxDesktopSlots
}

// Header words of stream.ring.
const (
	sMagic = iota // run ID of the desktop ring, stored last by the guest
	sCap          // data bytes after the header
	sWrite        // bytes written by the host, counting wrap padding
	sRead         // bytes consumed by the guest
)

const (
	recHeader = 32
	// recWrap in the length field means the rest of the ring is padding.
	recWrap = 0xFFFFFFFF
	auKey   = 1 // record flag: the access unit is a key frame
)

// auRecord is the header of one encoded access unit: length u32, flags u32,
// frame sequence u64, capture time u64 (guest clock), host encode time u32
// (ns from submit to output), width u16, height u16, little endian. capture
// writes the same header and the data to stdout.
type auRecord struct {
	flags         uint32
	seq           uint64
	captureNs     uint64
	encodeNs      uint32
	width, height uint16
}

func (h auRecord) put(b []byte, n int) {
	binary.LittleEndian.PutUint32(b[0:], uint32(n)) //nolint:gosec // G115: record length is below the stream ring size
	binary.LittleEndian.PutUint32(b[4:], h.flags)
	binary.LittleEndian.PutUint64(b[8:], h.seq)
	binary.LittleEndian.PutUint64(b[16:], h.captureNs)
	binary.LittleEndian.PutUint32(b[24:], h.encodeNs)
	binary.LittleEndian.PutUint16(b[28:], h.width)
	binary.LittleEndian.PutUint16(b[30:], h.height)
}

func parseAU(b []byte) (int, auRecord) {
	return int(binary.LittleEndian.Uint32(b[0:])), auRecord{
		flags:     binary.LittleEndian.Uint32(b[4:]),
		seq:       binary.LittleEndian.Uint64(b[8:]),
		captureNs: binary.LittleEndian.Uint64(b[16:]),
		encodeNs:  binary.LittleEndian.Uint32(b[24:]),
		width:     binary.LittleEndian.Uint16(b[28:]),
		height:    binary.LittleEndian.Uint16(b[30:]),
	}
}

type stream struct {
	mem []byte
	cap uint64
}

func (s *stream) word(i int) *atomic.Uint64 {
	return (*atomic.Uint64)(unsafe.Pointer(&s.mem[i*8])) //nolint:gosec // G103: aligned header word of the shared mapping, accessed atomically on both sides
}

func (s *stream) data() []byte { return s.mem[headerSize : headerSize+int(s.cap)] } //nolint:gosec // G115: cap is the size of the mapped ring, an int

// put appends one record; it reports false when the guest has not consumed
// enough to make room. Only one goroutine may call it.
func (s *stream) put(h auRecord, payload []byte) (bool, error) {
	need := uint64(roundUp(recHeader+len(payload), 8)) //nolint:gosec // G115: record lengths are below the stream ring size
	if need > s.cap {
		return false, fmt.Errorf("access unit of %d bytes exceeds the %d-byte stream ring", len(payload), s.cap)
	}
	w, rd := s.word(sWrite).Load(), s.word(sRead).Load()
	pos := w % s.cap
	var skip uint64
	if pos+need > s.cap {
		skip = s.cap - pos
	}
	if w-rd+skip+need > s.cap {
		return false, nil
	}
	d := s.data()
	if skip > 0 {
		binary.LittleEndian.PutUint32(d[pos:], recWrap)
		w += skip
		pos = 0
	}
	h.put(d[pos:], len(payload))
	copy(d[pos+recHeader:], payload)
	s.word(sWrite).Store(w + need)
	return true, nil
}

// next returns the oldest record and the read position after it, or ok false
// when the ring is empty. The payload aliases the ring until the caller
// stores the new read position.
func (s *stream) next() (h auRecord, payload []byte, after uint64, ok bool) {
	rd, w := s.word(sRead).Load(), s.word(sWrite).Load()
	d := s.data()
	if rd != w && binary.LittleEndian.Uint32(d[rd%s.cap:]) == recWrap {
		rd += s.cap - rd%s.cap
		s.word(sRead).Store(rd)
	}
	if rd == w {
		return auRecord{}, nil, rd, false
	}
	pos := rd % s.cap
	n, h := parseAU(d[pos:])
	payload = d[pos+recHeader : pos+recHeader+uint64(n)]          //nolint:gosec // G115: record lengths are below the stream ring size
	return h, payload, rd + uint64(roundUp(recHeader+n, 8)), true //nolint:gosec // G115: record lengths are below the stream ring size
}

// monotonicNs is CLOCK_MONOTONIC, the clock Selkies and pixelflux use for
// their frame timestamps (Python's time.monotonic_ns).
func monotonicNs() uint64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts) // cannot fail for CLOCK_MONOTONIC
	return uint64(ts.Nano())                         //nolint:gosec // G115: CLOCK_MONOTONIC is never negative
}

// openShared waits until path holds a header whose word 0 (the magic) is
// non-zero and differs from skip, then maps size(header) bytes of it.
func openShared(path string, wait time.Duration, skip uint64, size func(hdr []byte) (int, error)) ([]byte, *os.File, error) {
	deadline := time.Now().Add(wait)
	hdr := make([]byte, headerSize)
	for {
		if time.Now().After(deadline) {
			return nil, nil, fmt.Errorf("guest did not publish %s within %s", path, wait)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: ring file in the share the caller names
		if errors.Is(err, os.ErrNotExist) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("open %s: %w", path, err)
		}
		n, err := f.ReadAt(hdr, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			_ = f.Close()
			return nil, nil, fmt.Errorf("read %s header: %w", path, err)
		}
		magic := binary.LittleEndian.Uint64(hdr)
		if n < headerSize || magic == 0 || magic == skip {
			_ = f.Close()
			time.Sleep(20 * time.Millisecond)
			continue
		}
		sz, err := size(hdr)
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		mem, err := unix.Mmap(int(f.Fd()), 0, sz, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			_ = f.Close()
			return nil, nil, fmt.Errorf("map %s: %w", path, err)
		}
		return mem, f, nil
	}
}

// createShared builds a zeroed file of size bytes under a temporary name in
// dir and maps it; publish renames it into place.
func createShared(dir, name string, size int) (mem []byte, f *os.File, publish func() error, err error) {
	path := dir + "/" + name
	tmp := path + ".tmp"
	f, err = os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: ring file the bench creates in the directory it is given
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create %s: %w", tmp, err)
	}
	if err := f.Truncate(int64(size)); err != nil {
		_ = f.Close()
		return nil, nil, nil, fmt.Errorf("size %s: %w", tmp, err)
	}
	mem, err = unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, fmt.Errorf("map %s: %w", tmp, err)
	}
	publish = func() error {
		if err := os.Rename(tmp, path); err != nil {
			return fmt.Errorf("publish %s: %w", path, err)
		}
		return nil
	}
	return mem, f, publish, nil
}

// cpuPercent is the CPU use of this process between two rusage samples.
func cpuPercent(cpu, wall time.Duration) float64 {
	return 100 * cpu.Seconds() / max(wall.Seconds(), 1e-9)
}
