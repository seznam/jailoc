//go:build darwin && cgo

package main

/*
#cgo LDFLAGS: -framework VideoToolbox -framework CoreMedia -framework CoreVideo -framework CoreFoundation
#include <stddef.h>
#include <stdint.h>

typedef struct vtenc vtenc;

int32_t vt_open(int32_t width, int32_t height, int32_t nv12, int32_t fps, int32_t bitrate, int32_t keyint,
		int32_t low_latency, int32_t profile, int32_t emit, vtenc **out, char *warn, size_t warnlen);
int32_t vt_encode_wrap(vtenc *e, void *base, uint64_t seq);
int32_t vt_encode_copy(vtenc *e, void *base, uint64_t seq, int32_t key, int64_t pts_us);
void vt_set_rate(vtenc *e, int32_t bitrate, int32_t fps);
int32_t vt_flush(vtenc *e);
void vt_close(vtenc *e);
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"
)

// vtEncoder feeds ring slots to a hardware VideoToolbox H.264 session. In
// wrap mode the CVPixelBuffer points straight into the slot, so the slot is
// acknowledged only when VideoToolbox releases the buffer; in copy mode the
// frame is copied into an IOSurface-backed buffer from the session's pool
// and the slot is free at once.
type vtEncoder struct {
	e    *C.vtenc
	r    *ring
	wrap bool
	opts vtOptions

	mu        sync.Mutex
	submitted []time.Time // by seq
	released  []bool      // by seq, wrap mode
	acked     uint64      // wrap mode: contiguous released prefix
	encLat    []time.Duration
	relLat    []time.Duration
	outputs   int
	bytes     uint64
	keys      int
	dropped   int
	failed    int
	firstErr  int32
	flushes   int
	idleSince time.Time
}

// active is the encoder the C callbacks report to; one per process.
var active *vtEncoder

func newVTEncoder(r *ring, wrap bool, opts vtOptions) (encoder, error) {
	if r.width == 0 || r.height == 0 || r.format == 0 {
		return nil, errors.New("the ring header has no frame size or format; rebuild the guest daxbench")
	}
	var e *C.vtenc
	warn := make([]byte, 512)
	nv12 := C.int32_t(0)
	if r.format == formatNV12 {
		nv12 = 1
	}
	low := C.int32_t(0)
	if opts.lowLatency {
		low = 1
	}
	st := C.vt_open(C.int32_t(r.width), C.int32_t(r.height), nv12, C.int32_t(opts.fps), C.int32_t(opts.bitrate),
		C.int32_t(opts.keyint), low, 0, 0, &e, (*C.char)(unsafe.Pointer(&warn[0])), C.size_t(len(warn)))
	if st != 0 {
		return nil, fmt.Errorf("create VideoToolbox H.264 session %dx%d: OSStatus %d", r.width, r.height, int32(st))
	}
	if w := C.GoString((*C.char)(unsafe.Pointer(&warn[0]))); w != "" {
		fmt.Fprintf(os.Stderr, "host: vt: warning: %s\n", w)
	}
	enc := &vtEncoder{e: e, r: r, wrap: wrap, opts: opts}
	active = enc
	return enc, nil
}

func (v *vtEncoder) ownsAck() bool { return v.wrap }

func (v *vtEncoder) encode(frame []byte, seq uint64) error {
	v.mu.Lock()
	v.submitted = append(v.submitted, time.Now())
	if v.wrap {
		v.released = append(v.released, false)
	}
	v.idleSince = time.Time{}
	v.mu.Unlock()
	// The slot lives in the mmapped ring, not in Go memory, so C may keep
	// the pointer after this call returns.
	base := unsafe.Pointer(&frame[0])
	var st C.int32_t
	if v.wrap {
		st = C.vt_encode_wrap(v.e, base, C.uint64_t(seq))
	} else {
		st = C.vt_encode_copy(v.e, base, C.uint64_t(seq), 0, -1)
	}
	if st != 0 {
		return fmt.Errorf("encode frame %d: OSStatus %d", seq, int32(st))
	}
	return nil
}

// idle flushes the session when slots stay held while no new frame comes:
// an encoder that keeps source buffers would otherwise stall the guest,
// which waits for a free slot. flushes in the summary counts these.
func (v *vtEncoder) idle() {
	v.mu.Lock()
	pending := v.wrap && v.acked < uint64(len(v.submitted))
	if !pending {
		v.idleSince = time.Time{}
		v.mu.Unlock()
		return
	}
	if v.idleSince.IsZero() {
		v.idleSince = time.Now()
	}
	// Two frame intervals: shorter than that is normal encoder latency.
	stuck := time.Since(v.idleSince) > 2*time.Second/time.Duration(max(v.opts.fps, 1))
	if stuck {
		v.flushes++
		v.idleSince = time.Time{}
	}
	v.mu.Unlock()
	if stuck {
		C.vt_flush(v.e)
	}
}

func (v *vtEncoder) finish() (string, error) {
	if st := C.vt_flush(v.e); st != 0 {
		return "", fmt.Errorf("complete VideoToolbox frames: OSStatus %d", int32(st))
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		v.mu.Lock()
		done := !v.wrap || v.acked == uint64(len(v.submitted))
		v.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			return "", errors.New("VideoToolbox did not release all frame buffers within 10s")
		}
		time.Sleep(time.Millisecond)
	}
	C.vt_close(v.e)
	active = nil

	v.mu.Lock()
	defer v.mu.Unlock()
	mode := "vt-copy (slot copied into an IOSurface buffer)"
	if v.wrap {
		mode = "vt (pixel buffer wraps the DAX slot)"
	}
	var span time.Duration
	if n := len(v.submitted); n > 1 {
		span = v.submitted[n-1].Sub(v.submitted[0])
	}
	s := fmt.Sprintf("host: vt %s: frames=%d outputs=%d keyframes=%d dropped=%d errors=%d avg=%.1fKiB/frame bitrate=%.1fMbit/s flushes=%d\n",
		mode, len(v.submitted), v.outputs, v.keys, v.dropped, v.failed,
		float64(v.bytes)/1024/float64(max(v.outputs, 1)), float64(v.bytes)*8/1e6/max(span.Seconds(), 1e-9), v.flushes)
	s += fmt.Sprintf("host: vt submit->encoded %s", percentiles(v.encLat))
	if v.wrap {
		s += fmt.Sprintf("\nhost: vt submit->slot released %s", percentiles(v.relLat))
	}
	if v.failed > 0 {
		return s, fmt.Errorf("%d frames failed to encode (first OSStatus %d)", v.failed, v.firstErr)
	}
	return s, nil
}

//export goVTOutput
func goVTOutput(seq C.uint64_t, status C.int32_t, bytes C.size_t, key, dropped C.int) {
	v := active
	if v == nil {
		return
	}
	now := time.Now()
	v.mu.Lock()
	defer v.mu.Unlock()
	if i := int(seq); i < len(v.submitted) {
		v.encLat = append(v.encLat, now.Sub(v.submitted[i]))
	}
	switch {
	case status != 0:
		if v.failed == 0 {
			v.firstErr = int32(status)
		}
		v.failed++
	case dropped != 0:
		v.dropped++
	default:
		v.outputs++
		v.bytes += uint64(bytes)
		if key != 0 {
			v.keys++
		}
	}
}

//export goVTRelease
func goVTRelease(seq C.uint64_t) {
	v := active
	if v == nil {
		return
	}
	now := time.Now()
	v.mu.Lock()
	defer v.mu.Unlock()
	i := int(seq)
	if i >= len(v.released) {
		return
	}
	v.released[i] = true
	v.relLat = append(v.relLat, now.Sub(v.submitted[i]))
	// The ring's ack word is a count, so it only moves past frames whose
	// slots are all released.
	for v.acked < uint64(len(v.released)) && v.released[v.acked] {
		v.acked++
	}
	v.r.word(wAck).Store(v.acked)
}
