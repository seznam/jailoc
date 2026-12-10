//go:build linux

package main

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// captureCmd grabs the X display into desktop.ring at a fixed rate and
// writes the access units "daxbench serve" encodes on the host to stdout,
// each behind its 32-byte record header. Commands on stdin, one per line:
// "idr", "bitrate KBITS", "fps RATE", "region X Y W H" (W 0: whole screen),
// "quit". EOF on stdin ends it too. Statistics go to stderr.
func captureCmd(args []string) error {
	fs := flag.NewFlagSet("capture", flag.ExitOnError)
	dir := fs.String("dir", "/run/jailoc/frames", "directory of the DAX share")
	display := fs.String("display", displayFromEnv(), "X display")
	fps := fs.Float64("fps", 60, "capture rate")
	bitrate := fs.Int("bitrate", 8000, "initial encoder bit rate (kbit/s)")
	maxSize := fs.String("max", "3840x2160", "largest frame the slots hold, WIDTHxHEIGHT")
	slots := fs.Int("slots", 3, "frame slots")
	region := fs.String("region", "", "initial capture area X,Y,WxH; empty: the whole screen")
	streamSize := fs.Int("stream-size", 8<<20, "bytes of the encoded stream ring")
	statsEvery := fs.Duration("stats", 5*time.Second, "statistics interval")
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for `daxbench serve` on the host")
	shared := fs.Bool("assume-shared", false, "allow a directory without DAX; only valid when serve runs on the same machine (protocol self-test)")
	_ = fs.Parse(args)

	maxW, maxH, err := parseSize(*maxSize)
	if err != nil {
		return err
	}
	if *slots < 1 || *slots > maxDesktopSlots {
		return fmt.Errorf("-slots must be 1-%d", maxDesktopSlots)
	}
	c := &capturer{maxW: maxW, maxH: maxH}
	if *region != "" {
		if err := c.setRegion(strings.NewReplacer(",", " ", "x", " ").Replace(*region)); err != nil {
			return err
		}
	}
	c.setFPS(*fps)

	var idb [8]byte
	if _, err := rand.Read(idb[:]); err != nil {
		return fmt.Errorf("run id: %w", err)
	}
	run := binary.LittleEndian.Uint64(idb[:]) | 1

	frameSize := maxW * maxH * 4
	stride, size := ringSize(frameSize, *slots)
	if err := checkRing(frameSize, *slots, maxDesktopSlots); err != nil {
		return fmt.Errorf("-max %s: %w", *maxSize, err)
	}
	if size >= 1<<32 {
		return fmt.Errorf("-max %s with %d slots needs a %d-byte ring; MIT-SHM offsets are 32-bit", *maxSize, *slots, size)
	}
	mem, f, publish, err := createShared(*dir, desktopRingName, size)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if dax, err := isDAX(f.Name()); err != nil {
		return err
	} else if !dax && !*shared {
		return fmt.Errorf("%s is not on a DAX mount; the X server would write frames the host never sees", *dir)
	}
	r := &ring{mem: mem, frameSize: frameSize, slots: *slots, stride: stride, width: maxW, height: maxH, format: formatBGRA}
	r.word(wFrameSize).Store(uint64(frameSize)) //nolint:gosec // G115: positive, from parseSize
	r.word(wSlots).Store(uint64(*slots))
	r.word(wWidth).Store(uint64(maxW))  //nolint:gosec // G115: positive, from parseSize
	r.word(wHeight).Store(uint64(maxH)) //nolint:gosec // G115: positive, from parseSize
	r.word(wFormat).Store(formatBGRA)
	r.word(wBitrate).Store(uint64(*bitrate)) //nolint:gosec // G115: a positive flag or size, validated at startup
	r.word(wFrameRate).Store(uint64(*fps * 1000))
	r.word(wMagic).Store(run)

	smem, sf, spublish, err := createShared(*dir, streamRingName, headerSize+roundUp(*streamSize, 4096))
	if err != nil {
		return err
	}
	defer func() { _ = sf.Close() }()
	s := &stream{mem: smem, cap: uint64(roundUp(*streamSize, 4096))} //nolint:gosec // G115: a positive flag or size, validated at startup
	s.word(sCap).Store(s.cap)
	s.word(sMagic).Store(run)
	// The stream ring goes first: the host maps desktop.ring, then waits for a
	// stream ring of the same run.
	if err := spublish(); err != nil {
		return err
	}
	if err := publish(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "capture: published %s (max %dx%d, %d slots, %d MiB) and %s (%d MiB); waiting for the host\n",
		filepath.Join(*dir, desktopRingName), maxW, maxH, *slots, size>>20, streamRingName, s.cap>>20)
	deadline := time.Now().Add(*wait)
	for r.word(wReady).Load() != run {
		if time.Now().After(deadline) {
			return fmt.Errorf("the host did not map the rings within %s (is `daxbench serve` running?)", *wait)
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer r.word(wDone).Store(1)

	x, err := dialX11(*display)
	if err != nil {
		return err
	}
	defer func() { _ = x.Close() }()
	if err := x.initShm(); err != nil {
		return err
	}
	seg, err := x.attachFd(int(f.Fd()))
	if err != nil {
		return err
	}

	stop := make(chan error, 2)
	go func() { stop <- c.control(os.Stdin, r) }()
	go func() { stop <- c.forward(s, r) }()
	go c.report(*statsEvery)
	return c.loop(x, seg, r, stop)
}

type capturer struct {
	maxW, maxH int

	mu         sync.Mutex
	x, y, w, h int // region; w 0 is the whole screen
	interval   time.Duration
	rateChange bool

	// statistics since the last report
	frames, skipped, aus, keys int
	auBytes                    uint64
	grab, latency              []time.Duration
	width, height              int
}

func (c *capturer) setFPS(fps float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interval = time.Duration(float64(time.Second) / max(fps, 1))
	c.rateChange = true
}

func (c *capturer) setRegion(spec string) error {
	var v [4]int
	fields := strings.Fields(spec)
	if len(fields) != 4 {
		return fmt.Errorf("region %q: want X Y W H", spec)
	}
	for i, f := range fields {
		// X11 coordinates and sizes are 16-bit.
		n, err := strconv.ParseUint(f, 10, 16)
		if err != nil {
			return fmt.Errorf("region %q: bad number %q (want 0-65535)", spec, f)
		}
		v[i] = int(n)
	}
	c.mu.Lock()
	c.x, c.y, c.w, c.h = v[0], v[1], v[2], v[3]
	c.mu.Unlock()
	return nil
}

// area clips the region to the screen and the slot size, with even sides
// for 4:2:0 encoding.
func (c *capturer) area(screenW, screenH int) (x, y, w, h int) {
	c.mu.Lock()
	x, y, w, h = c.x, c.y, c.w, c.h
	c.mu.Unlock()
	if w == 0 || h == 0 {
		x, y, w, h = 0, 0, screenW, screenH
	}
	x, y = min(x, screenW), min(y, screenH)
	w = min(w, screenW-x, c.maxW) &^ 1
	h = min(h, screenH-y, c.maxH) &^ 1
	return x, y, w, h
}

func (c *capturer) control(in *os.File, r *ring) error {
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		cmd, arg, _ := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		var err error
		switch cmd {
		case "":
		case "idr":
			r.word(wIDR).Add(1)
		case "bitrate":
			var kbps int
			if kbps, err = strconv.Atoi(arg); err == nil && kbps > 0 {
				r.word(wBitrate).Store(uint64(kbps))
			}
		case "fps":
			var fps float64
			if fps, err = strconv.ParseFloat(arg, 64); err == nil && fps > 0 {
				c.setFPS(fps)
				r.word(wFrameRate).Store(uint64(fps * 1000))
			}
		case "region":
			err = c.setRegion(arg)
		case "quit":
			return nil
		default:
			err = errors.New("unknown command")
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "capture: command %q: %v\n", sc.Text(), err)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read commands: %w", err)
	}
	return nil
}

// forward copies encoded access units from the stream ring to stdout.
func (c *capturer) forward(s *stream, r *ring) error {
	out := bufio.NewWriterSize(os.Stdout, 1<<20)
	hdr := make([]byte, recHeader)
	for {
		h, payload, after, ok := s.next()
		if !ok {
			if r.word(wDone).Load() == 1 {
				return nil
			}
			time.Sleep(200 * time.Microsecond)
			continue
		}
		now := monotonicNs()
		h.put(hdr, len(payload))
		_, err := out.Write(hdr)
		if err == nil {
			_, err = out.Write(payload)
		}
		s.word(sRead).Store(after)
		if err == nil {
			err = out.Flush()
		}
		if err != nil {
			return fmt.Errorf("write access unit %d: %w", h.seq, err)
		}
		c.mu.Lock()
		c.aus++
		c.auBytes += uint64(len(payload))
		if h.flags&auKey != 0 {
			c.keys++
		}
		if now > h.captureNs {
			c.latency = append(c.latency, time.Duration(now-h.captureNs)) //nolint:gosec // G115: CLOCK_MONOTONIC difference of a few ms
		}
		c.mu.Unlock()
	}
}

func (c *capturer) loop(x *x11, seg uint32, r *ring, stop <-chan error) error {
	var seq uint64
	var next time.Time
	for {
		select {
		case err := <-stop:
			return err
		default:
		}
		c.mu.Lock()
		interval, reset := c.interval, c.rateChange
		c.rateChange = false
		c.mu.Unlock()
		if reset || next.IsZero() {
			next = time.Now()
		}
		if d := time.Until(next); d > 0 {
			time.Sleep(d)
		}
		next = next.Add(interval)
		if late := time.Since(next); late > interval {
			// Behind by more than a frame: drop the backlog, keep the rate.
			next = time.Now().Add(interval)
		}

		if seq-r.word(wAck).Load() >= uint64(r.slots) { //nolint:gosec // G115: slot counts are 1..maxDesktopSlots
			c.mu.Lock()
			c.skipped++
			c.mu.Unlock()
			continue
		}
		sw, sh, err := x.geometry()
		if err != nil {
			return err
		}
		x0, y0, w, h := c.area(sw, sh)
		if w == 0 || h == 0 {
			continue
		}
		slot := seq % uint64(r.slots) //nolint:gosec // G115: slot counts are 1..maxDesktopSlots
		t := time.Now()
		captured := monotonicNs()
		if err := x.getImage(seg, headerSize+int(slot)*r.stride, x0, y0, w, h); err != nil { //nolint:gosec // G115: slot < r.slots, an int
			return err
		}
		grab := time.Since(t)
		r.meta(seq, mWidth).Store(uint64(w))  //nolint:gosec // G115: capture area, clipped to the screen and the slot
		r.meta(seq, mHeight).Store(uint64(h)) //nolint:gosec // G115: capture area, clipped to the screen and the slot
		r.meta(seq, mCapture).Store(captured)
		seq++
		r.word(wWrite).Store(seq)

		c.mu.Lock()
		c.frames++
		c.grab = append(c.grab, grab)
		c.width, c.height = w, h
		c.mu.Unlock()
	}
}

func (c *capturer) report(every time.Duration) {
	ru0, t0 := rusage(), time.Now()
	for range time.Tick(every) {
		ru1, t1 := rusage(), time.Now()
		wall := t1.Sub(t0)
		c.mu.Lock()
		line := fmt.Sprintf("capture: %dx%d fps=%.1f skipped=%d grab %s | aus=%d keyframes=%d %.2fMbit/s capture->au %s | cpu=%.1f%% of one vCPU",
			c.width, c.height, rate(uint64(c.frames), wall), c.skipped, percentiles(c.grab), //nolint:gosec // G115: frame and byte counts of one run
			c.aus, c.keys, float64(c.auBytes)*8/1e6/wall.Seconds(), percentiles(c.latency), cpuPercent(ru1-ru0, wall))
		c.frames, c.skipped, c.aus, c.keys, c.auBytes = 0, 0, 0, 0, 0
		c.grab, c.latency = c.grab[:0], c.latency[:0]
		c.mu.Unlock()
		fmt.Fprintln(os.Stderr, line)
		ru0, t0 = ru1, t1
	}
}
