//go:build darwin || linux

// Command daxbench measures how fast raw video frames move from a jailoc
// desktop VM to the host through the DAX-mapped frames share
// (/run/jailoc/frames in the guest, <state dir>/frames on the host).
//
// The guest side ("daxbench guest") maps a ring file in the share and writes
// frames into it; the host side ("daxbench host") maps the same file, reads
// each frame and acknowledges it. With DAX both sides map the same physical
// pages, so a frame crosses the VM boundary without a copy and the
// acknowledgement is a plain atomic store. On a share without DAX the guest
// only measures how fast it can push frames to the host file (msync or
// fdatasync per frame); the host side is not used.
//
// The host can hand every frame to a VideoToolbox H.264 encoder (-consume vt
// or vt-copy, macOS with cgo only), and the guest can write the same frames
// to stdout instead (-mode stdout) to feed an encoder inside the VM, so both
// encoders see the same input.
//
// Ring file layout: a 4 KiB header of little-endian uint64 words (see the w*
// constants), then slots page-aligned frame slots. The guest stamps the frame
// sequence number into the first and last 8 bytes of every frame; the host
// checks both stamps, which catches stale or torn frames.
package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	headerSize = 4096
	// fileAlign rounds the ring file up to the 2 MiB granule the Linux
	// virtio-fs DAX code maps, so no mapping reaches past the end of the file.
	fileAlign = 2 << 20
	ringName  = "bench.ring"
)

// Header words.
const (
	wMagic     = iota // run ID, stored last by the guest; zero until the header is valid
	wFrameSize        // bytes per frame
	wSlots            // number of slots
	wWrite            // frames published by the guest
	wAck              // frames consumed by the host
	wDone             // 1 once the guest published its last frame
	wReady            // run ID, stored by the host once it polls the ring
	wWidth            // frame width in pixels
	wHeight           // frame height in pixels
	wFormat           // formatBGRA or formatNV12
)

// Pixel formats in the wFormat header word.
const (
	formatBGRA = 1 + iota
	formatNV12
)

type ring struct {
	mem       []byte
	frameSize int
	slots     int
	stride    int
	width     int
	height    int
	format    int
}

func ringSize(frameSize, slots int) (stride, size int) {
	stride = roundUp(frameSize, 4096)
	return stride, roundUp(headerSize+slots*stride, fileAlign)
}

func roundUp(n, to int) int { return (n + to - 1) / to * to }

// maxBenchSlots bounds -slots of the bench ring.
const maxBenchSlots = 1024

// checkRing rejects ring geometry from a header the other side wrote,
// before it sizes a mapping or divides by the slot count.
func checkRing(frameSize, slots, maxSlots int) error {
	if frameSize <= 0 || frameSize > 1<<30 || slots < 1 || slots > maxSlots {
		return fmt.Errorf("ring header: %d slots of %d bytes; want 1-%d slots of up to 1 GiB", slots, frameSize, maxSlots)
	}
	return nil
}

func (r *ring) word(i int) *atomic.Uint64 {
	return (*atomic.Uint64)(unsafe.Pointer(&r.mem[i*8])) //nolint:gosec // G103: aligned header word of the shared mapping, accessed atomically on both sides
}

func (r *ring) slot(seq uint64) []byte {
	off := headerSize + int(seq%uint64(r.slots))*r.stride //nolint:gosec // G115: the slot count is positive
	return r.mem[off : off+r.frameSize]
}

func stamp(frame []byte, seq uint64) {
	binary.LittleEndian.PutUint64(frame, seq)
	binary.LittleEndian.PutUint64(frame[len(frame)-8:], seq)
}

func stamped(frame []byte, seq uint64) bool {
	return binary.LittleEndian.Uint64(frame) == seq && binary.LittleEndian.Uint64(frame[len(frame)-8:]) == seq
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "guest":
		err = guestCmd(os.Args[2:])
	case "host":
		err = hostCmd(os.Args[2:])
	case "info":
		err = infoCmd(os.Args[2:])
	case "capture":
		err = captureCmd(os.Args[2:])
	case "serve":
		err = serveCmd(os.Args[2:])
	case "respawn":
		err = respawnCmd(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "daxbench:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  daxbench guest [flags]   write frames into the ring (in the VM)
  daxbench host  [flags]   read and acknowledge frames (on the host)
  daxbench info  DIR       show the mount and DAX state of DIR (in the VM)
  daxbench capture [flags] grab the X display into the DAX share, print encoded access units (in the VM)
  daxbench serve [flags]   encode captured desktop frames with VideoToolbox (on the host)
  daxbench respawn [flags] -- [--flag=value...]
                           restart a program with changed flags and environment (in the VM)`)
	os.Exit(2)
}

// frameBytes returns the bytes per frame of a WIDTHxHEIGHT size in format.
func frameBytes(size, format string) (int, error) {
	w, h, err := parseSize(size)
	if err != nil {
		return 0, err
	}
	switch format {
	case "bgra":
		return w * h * 4, nil
	case "nv12":
		if w%2 != 0 || h%2 != 0 {
			return 0, fmt.Errorf("size %q: nv12 needs an even width and height", size)
		}
		return w * h * 3 / 2, nil
	}
	return 0, fmt.Errorf("format %q: want bgra or nv12", format)
}

func parseSize(size string) (width, height int, err error) {
	w, h, ok := strings.Cut(size, "x")
	if !ok {
		return 0, 0, fmt.Errorf("size %q: want WIDTHxHEIGHT", size)
	}
	width, err = strconv.Atoi(w)
	if err != nil || width <= 0 {
		return 0, 0, fmt.Errorf("size %q: bad width", size)
	}
	height, err = strconv.Atoi(h)
	if err != nil || height <= 0 {
		return 0, 0, fmt.Errorf("size %q: bad height", size)
	}
	return width, height, nil
}

func formatCode(format string) int {
	if format == "nv12" {
		return formatNV12
	}
	return formatBGRA
}

// vtOptions configures the VideoToolbox consumer of the host side.
type vtOptions struct {
	bitrate    int  // average bit rate in bit/s
	fps        int  // expected frame rate, also the time base
	keyint     int  // maximum frames between key frames
	lowLatency bool // kVTVideoEncoderSpecification_EnableLowLatencyRateControl
}

// encoder is a frame consumer that keeps the slot until it is done with it.
type encoder interface {
	// encode hands over the frame in the slot for seq.
	encode(frame []byte, seq uint64) error
	// ownsAck reports whether the encoder acknowledges frames itself, once it
	// no longer reads their slots.
	ownsAck() bool
	// idle runs when no new frame is waiting.
	idle()
	// finish waits for all frames and returns a summary line.
	finish() (string, error)
}

func hostCmd(args []string) error {
	fs := flag.NewFlagSet("host", flag.ExitOnError)
	dir := fs.String("dir", "", "host directory of the frames share (<state dir>/frames)")
	consume := fs.String("consume", "copy", "what to do with each frame: touch (read one byte per cache line), copy (into a buffer), stdout (write raw frames to stdout, e.g. into ffmpeg), vt (VideoToolbox H.264 straight from the slot; macOS), vt-copy (copy into a VideoToolbox IOSurface buffer, then encode; macOS)")
	poll := fs.Duration("poll", 0, "sleep between empty polls; 0 spins")
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for the guest")
	vo := vtOptions{}
	fs.IntVar(&vo.bitrate, "vt-bitrate", 8_000_000, "VideoToolbox average bit rate (bit/s)")
	fs.IntVar(&vo.fps, "vt-fps", 60, "VideoToolbox expected frame rate")
	fs.IntVar(&vo.keyint, "vt-keyint", 120, "VideoToolbox maximum key frame interval (frames)")
	fs.BoolVar(&vo.lowLatency, "vt-low-latency", true, "VideoToolbox low-latency rate control (H.264)")
	_ = fs.Parse(args)
	if *dir == "" {
		return errors.New("-dir is required")
	}
	switch *consume {
	case "touch", "copy", "stdout", "vt", "vt-copy":
	default:
		return fmt.Errorf("-consume %q: want touch, copy, stdout, vt or vt-copy", *consume)
	}
	path := filepath.Join(*dir, ringName)
	// A ring left by an earlier run must not be mistaken for this run's.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale ring: %w", err)
	}

	r, run, f, err := hostOpen(path, *wait)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	defer func() { _ = unix.Munmap(r.mem) }()

	var enc encoder
	if strings.HasPrefix(*consume, "vt") {
		if enc, err = newVTEncoder(r, *consume == "vt", vo); err != nil {
			return err
		}
	}
	buf := make([]byte, r.frameSize)
	var sink byte
	var consumed, bad uint64
	var first, last time.Time
	ru0 := rusage()
	r.word(wReady).Store(run)
	for {
		if consumed < r.word(wWrite).Load() {
			if consumed == 0 {
				first = time.Now()
			}
			frame := r.slot(consumed)
			if !stamped(frame, consumed) {
				bad++
			}
			switch *consume {
			case "touch":
				for i := 0; i < len(frame); i += 64 {
					sink += frame[i]
				}
			case "copy":
				copy(buf, frame)
			case "stdout":
				if _, err := os.Stdout.Write(frame); err != nil {
					return fmt.Errorf("write frame %d to stdout: %w", consumed, err)
				}
			default:
				if err := enc.encode(frame, consumed); err != nil {
					return err
				}
			}
			consumed++
			if enc == nil || !enc.ownsAck() {
				r.word(wAck).Store(consumed)
			}
			last = time.Now()
			continue
		}
		if r.word(wDone).Load() == 1 && consumed == r.word(wWrite).Load() {
			break
		}
		if enc != nil {
			enc.idle()
		}
		if *poll > 0 {
			time.Sleep(*poll)
		}
	}
	if enc != nil {
		summary, err := enc.finish()
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, summary)
	}
	ru1 := rusage()
	elapsed := last.Sub(first)
	cpu := ru1 - ru0
	fmt.Fprintf(os.Stderr, "host: frames=%d bad_stamps=%d elapsed=%s fps=%.1f throughput=%.0fMiB/s cpu=%s (%.0f%% of one core) consume=%s sink=%d\n",
		consumed, bad, elapsed.Round(time.Millisecond), rate(consumed, elapsed), mib(consumed*uint64(r.frameSize), elapsed), //nolint:gosec // G115: frame and byte counts of one run
		cpu.Round(time.Millisecond), 100*cpu.Seconds()/max(elapsed.Seconds(), 1e-9), *consume, sink)
	if bad > 0 {
		return fmt.Errorf("%d frames had wrong stamps", bad)
	}
	return nil
}

// hostOpen waits for the guest to publish an initialised ring, then maps it.
func hostOpen(path string, wait time.Duration) (*ring, uint64, *os.File, error) {
	deadline := time.Now().Add(wait)
	hdr := make([]byte, headerSize)
	seen := "no ring file"
	for {
		if time.Now().After(deadline) {
			return nil, 0, nil, fmt.Errorf("guest did not initialise %s within %s (last seen: %s)", path, wait, seen)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: ring file in the share the user names
		if errors.Is(err, os.ErrNotExist) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil {
			return nil, 0, nil, fmt.Errorf("open ring: %w", err)
		}
		n, err := f.ReadAt(hdr, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			_ = f.Close()
			return nil, 0, nil, fmt.Errorf("read ring header: %w", err)
		}
		if n < headerSize || binary.LittleEndian.Uint64(hdr[wMagic*8:]) == 0 {
			// The guest has not sized or initialised the ring yet, or its
			// writes through the DAX window do not reach this file.
			seen = fmt.Sprintf("%d header bytes, magic 0", n)
			_ = f.Close()
			time.Sleep(10 * time.Millisecond)
			continue
		}
		frameSize := int(binary.LittleEndian.Uint64(hdr[wFrameSize*8:])) //nolint:gosec // G115: guest-written, checked by checkRing
		slots := int(binary.LittleEndian.Uint64(hdr[wSlots*8:]))         //nolint:gosec // G115: guest-written, checked by checkRing
		if err := checkRing(frameSize, slots, maxBenchSlots); err != nil {
			_ = f.Close()
			return nil, 0, nil, err
		}
		stride, size := ringSize(frameSize, slots)
		mem, err := unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			_ = f.Close()
			return nil, 0, nil, fmt.Errorf("map ring: %w", err)
		}
		r := &ring{mem: mem, frameSize: frameSize, slots: slots, stride: stride}
		r.width = int(r.word(wWidth).Load())   //nolint:gosec // G115: header word the guest wrote; a bogus value fails the size checks or the mmap
		r.height = int(r.word(wHeight).Load()) //nolint:gosec // G115: header word the guest wrote; a bogus value fails the size checks or the mmap
		r.format = int(r.word(wFormat).Load()) //nolint:gosec // G115: header word the guest wrote; a bogus value fails the size checks or the mmap
		fmt.Fprintf(os.Stderr, "host: mapped %s: frame=%dx%d (%dB) slots=%d file=%dMiB\n", path, r.width, r.height, frameSize, slots, size>>20)
		return r, r.word(wMagic).Load(), f, nil
	}
}

// rusage returns the user plus system CPU time of this process.
func rusage() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func rate(n uint64, d time.Duration) float64 { return float64(n) / max(d.Seconds(), 1e-9) }

func mib(bytes uint64, d time.Duration) float64 {
	return float64(bytes) / (1 << 20) / max(d.Seconds(), 1e-9)
}

func percentiles(d []time.Duration) string {
	if len(d) == 0 {
		return "n/a"
	}
	slices.Sort(d)
	p := func(q float64) time.Duration { return d[min(len(d)-1, int(q*float64(len(d))))] }
	return fmt.Sprintf("p50=%s p90=%s p99=%s max=%s", p(0.50), p(0.90), p(0.99), d[len(d)-1])
}
