//go:build darwin || linux

package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// streamEncoder encodes desktop frames into access units for the stream
// ring.
type streamEncoder interface {
	// encode submits a BGRA frame of the encoder's size; the frame memory
	// is free again when encode returns.
	encode(frame []byte, seq, captureNs uint64, key bool) error
	setRate(kbps int, fps float64)
	// close flushes pending frames and releases the encoder.
	close()
}

// auSink receives every access unit; encoders may call it from any thread,
// one call at a time.
type auSink func(h auRecord, payload []byte)

type serveOptions struct {
	encoder    string
	lowLatency bool
	profile    string
	keyint     int
}

// serveCmd encodes the frames of every `daxbench capture` run in the share
// and writes the access units back into its stream ring, until killed.
func serveCmd(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("dir", "", "host directory of the frames share (<state dir>/frames)")
	var o serveOptions
	fs.StringVar(&o.encoder, "encoder", "vt", "vt (VideoToolbox H.264; macOS) or null (fake access units; protocol test)")
	fs.BoolVar(&o.lowLatency, "low-latency", true, "VideoToolbox low-latency rate control")
	fs.StringVar(&o.profile, "profile", "baseline", "H.264 profile: baseline (constrained), main or high")
	fs.IntVar(&o.keyint, "keyint", 0, "maximum frames between key frames; 0: key frames only when the client asks")
	poll := fs.Duration("poll", 200*time.Microsecond, "sleep between empty polls")
	statsEvery := fs.Duration("stats", 5*time.Second, "statistics interval")
	_ = fs.Parse(args)
	if *dir == "" {
		return errors.New("-dir is required")
	}
	if o.encoder != "vt" && o.encoder != "null" {
		return fmt.Errorf("-encoder %q: want vt or null", o.encoder)
	}
	for _, name := range []string{desktopRingName, streamRingName} {
		if err := os.Remove(filepath.Join(*dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale %s: %w", name, err)
		}
	}
	st := &serveStats{}
	go st.report(*statsEvery)
	fmt.Fprintf(os.Stderr, "serve: waiting for `daxbench capture` in %s (encoder %s)\n", *dir, o.encoder)
	var last uint64
	for {
		sess, err := openSession(*dir, last)
		if err != nil {
			return err
		}
		last = sess.run
		err = sess.serve(o, *poll, st)
		sess.close()
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "serve: capture run %#x ended\n", last)
	}
}

type session struct {
	run     uint64
	r       *ring
	s       *stream
	f, sf   *os.File
	path    string
	needKey atomic.Bool
}

// openSession maps the rings of the next capture run, one whose ID is not
// skip, and tells the guest it is ready.
func openSession(dir string, skip uint64) (*session, error) {
	path := filepath.Join(dir, desktopRingName)
	mem, f, err := openShared(path, 365*24*time.Hour, skip, func(hdr []byte) (int, error) {
		frameSize := int(binary.LittleEndian.Uint64(hdr[wFrameSize*8:])) //nolint:gosec // G115: guest-written, checked by checkRing
		slots := int(binary.LittleEndian.Uint64(hdr[wSlots*8:]))         //nolint:gosec // G115: guest-written, checked by checkRing
		if err := checkRing(frameSize, slots, maxDesktopSlots); err != nil {
			return 0, err
		}
		_, size := ringSize(frameSize, slots)
		return size, nil
	})
	if err != nil {
		return nil, err
	}
	frameSize := int(binary.LittleEndian.Uint64(mem[wFrameSize*8:])) //nolint:gosec // G115: checked by checkRing when mapped
	slots := int(binary.LittleEndian.Uint64(mem[wSlots*8:]))         //nolint:gosec // G115: checked by checkRing when mapped
	stride, _ := ringSize(frameSize, slots)
	r := &ring{mem: mem, frameSize: frameSize, slots: slots, stride: stride}
	run := r.word(wMagic).Load()
	smem, sf, err := openShared(filepath.Join(dir, streamRingName), 10*time.Second, 0, func(hdr []byte) (int, error) {
		if got := binary.LittleEndian.Uint64(hdr[sMagic*8:]); got != run {
			return 0, fmt.Errorf("stream ring belongs to run %#x, the desktop ring to %#x", got, run)
		}
		c := binary.LittleEndian.Uint64(hdr[sCap*8:])
		if c == 0 || c > 1<<30 {
			return 0, fmt.Errorf("stream ring header: capacity %d; want 1 B to 1 GiB", c)
		}
		return headerSize + int(c), nil //nolint:gosec // G115: checked above
	})
	if err != nil {
		_ = unix.Munmap(mem)
		_ = f.Close()
		return nil, err
	}
	s := &stream{mem: smem, cap: binary.LittleEndian.Uint64(smem[sCap*8:])}
	sess := &session{run: run, r: r, s: s, f: f, sf: sf, path: path}
	r.word(wReady).Store(run)
	fmt.Fprintf(os.Stderr, "serve: capture run %#x: slots=%d max=%dx%d stream=%dMiB\n",
		run, slots, r.word(wWidth).Load(), r.word(wHeight).Load(), s.cap>>20)
	return sess, nil
}

func (s *session) close() {
	_ = unix.Munmap(s.r.mem)
	_ = unix.Munmap(s.s.mem)
	_ = s.f.Close()
	_ = s.sf.Close()
}

// replaced reports whether a newer capture run renamed its ring over ours.
func (s *session) replaced() bool {
	cur, err := os.Stat(s.path)
	if err != nil {
		return true
	}
	ours, err := s.f.Stat()
	return err != nil || !os.SameFile(cur, ours)
}

func (s *session) serve(o serveOptions, poll time.Duration, st *serveStats) error {
	var mu sync.Mutex
	sink := func(h auRecord, payload []byte) {
		mu.Lock()
		defer mu.Unlock()
		deadline := time.Now().Add(50 * time.Millisecond)
		for {
			ok, err := s.s.put(h, payload)
			if err != nil {
				fmt.Fprintf(os.Stderr, "serve: %v\n", err)
			}
			if ok {
				st.au(h, len(payload))
				return
			}
			if err != nil || time.Now().After(deadline) {
				// The guest is not reading: drop it, and start over with a
				// key frame so the client can decode again.
				st.dropAU()
				s.needKey.Store(true)
				return
			}
			time.Sleep(200 * time.Microsecond)
		}
	}

	var (
		enc         streamEncoder
		curW, curH  int
		consumed    uint64
		lastIDR     = s.r.word(wIDR).Load()
		kbps        int
		fps         float64
		lastCheck   time.Time
		forceKey    bool
		encodeError error
	)
	defer func() {
		if enc != nil {
			enc.close()
		}
	}()
	for {
		if consumed < s.r.word(wWrite).Load() {
			w, h := int(s.r.meta(consumed, mWidth).Load()), int(s.r.meta(consumed, mHeight).Load()) //nolint:gosec // G115: guest-written size, checked against the slot below
			captured := s.r.meta(consumed, mCapture).Load()
			if w <= 0 || h <= 0 || w > s.r.frameSize/4/h { // no overflow for any guest value
				return fmt.Errorf("frame %d: size %dx%d does not fit the %d-byte slot", consumed, w, h, s.r.frameSize)
			}
			k, f := int(s.r.word(wBitrate).Load()), float64(s.r.word(wFrameRate).Load())/1000 //nolint:gosec // G115: guest-written bit rate; VideoToolbox clamps it
			if enc == nil || w != curW || h != curH {
				if enc != nil {
					enc.close()
				}
				var err error
				if enc, err = newStreamEncoder(o, w, h, k, f, sink); err != nil {
					return err
				}
				curW, curH, kbps, fps, forceKey = w, h, k, f, true
				fmt.Fprintf(os.Stderr, "serve: encoder %s %dx%d %dkbit/s %gfps\n", o.encoder, w, h, k, f)
			}
			if k != kbps || f != fps {
				enc.setRate(k, f)
				kbps, fps = k, f
			}
			if idr := s.r.word(wIDR).Load(); idr != lastIDR {
				lastIDR, forceKey = idr, true
			}
			if s.needKey.Swap(false) {
				forceKey = true
			}
			t := time.Now()
			encodeError = enc.encode(s.r.slot(consumed)[:w*h*4], consumed, captured, forceKey)
			st.frame(time.Since(t))
			if encodeError != nil {
				return encodeError
			}
			forceKey = false
			consumed++
			s.r.word(wAck).Store(consumed)
			continue
		}
		if s.r.word(wDone).Load() == 1 {
			return nil
		}
		if time.Since(lastCheck) > 200*time.Millisecond {
			if s.replaced() {
				return nil
			}
			lastCheck = time.Now()
		}
		time.Sleep(poll)
	}
}

// serveStats aggregates over one report interval.
type serveStats struct {
	mu                 sync.Mutex
	frames, aus, keys  int
	dropped            int
	bytes              uint64
	submit, encodeTime []time.Duration
}

func (st *serveStats) frame(submit time.Duration) {
	st.mu.Lock()
	st.frames++
	st.submit = append(st.submit, submit)
	st.mu.Unlock()
}

func (st *serveStats) au(h auRecord, n int) {
	st.mu.Lock()
	st.aus++
	st.bytes += uint64(n) //nolint:gosec // G115: frame and byte counts of one run
	if h.flags&auKey != 0 {
		st.keys++
	}
	st.encodeTime = append(st.encodeTime, time.Duration(h.encodeNs))
	st.mu.Unlock()
}

func (st *serveStats) dropAU() {
	st.mu.Lock()
	st.dropped++
	st.mu.Unlock()
}

func (st *serveStats) report(every time.Duration) {
	ru0, t0 := rusage(), time.Now()
	for range time.Tick(every) {
		ru1, t1 := rusage(), time.Now()
		wall := t1.Sub(t0)
		st.mu.Lock()
		if st.frames > 0 || st.aus > 0 {
			fmt.Fprintf(os.Stderr, "serve: fps=%.1f aus=%d keyframes=%d dropped_aus=%d %.2fMbit/s copy+submit %s encode %s cpu=%.1f%% of one core\n",
				rate(uint64(st.frames), wall), st.aus, st.keys, st.dropped, float64(st.bytes)*8/1e6/wall.Seconds(), //nolint:gosec // G115: frame and byte counts of one run
				percentiles(st.submit), percentiles(st.encodeTime), cpuPercent(ru1-ru0, wall))
		}
		st.frames, st.aus, st.keys, st.dropped, st.bytes = 0, 0, 0, 0, 0
		st.submit, st.encodeTime = st.submit[:0], st.encodeTime[:0]
		st.mu.Unlock()
		ru0, t0 = ru1, t1
	}
}

func newStreamEncoder(o serveOptions, w, h, kbps int, fps float64, sink auSink) (streamEncoder, error) {
	if o.encoder == "null" {
		return &nullEncoder{w: w, h: h, sink: sink}, nil
	}
	return newVTStream(o, w, h, kbps, fps, sink)
}

// nullEncoder emits a small fake access unit per frame: enough to test the
// rings and the Selkies glue, not decodable.
type nullEncoder struct {
	w, h int
	sink auSink
}

func (n *nullEncoder) encode(frame []byte, seq, captureNs uint64, key bool) error {
	nal := byte(0x41) // non-IDR slice
	var flags uint32
	if key {
		nal, flags = 0x65, auKey
	}
	payload := append([]byte{0, 0, 0, 1, nal}, frame[:min(len(frame), 64)]...)
	n.sink(auRecord{flags: flags, seq: seq, captureNs: captureNs, width: uint16(n.w), height: uint16(n.h)}, payload) //nolint:gosec // G115: frame sizes are clipped to the X screen, below 65536
	return nil
}

func (n *nullEncoder) setRate(int, float64) {}
func (n *nullEncoder) close()               {}
