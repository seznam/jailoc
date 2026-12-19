//go:build linux

package main

// A minimal X11 client: the connection setup, GetGeometry and the MIT-SHM
// requests capture needs (QueryVersion, AttachFd, GetImage). It passes the
// ring file to the X server with ShmAttachFd, so ShmGetImage copies the
// framebuffer straight into a DAX slot.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type x11 struct {
	conn *net.UnixConn
	seq  uint16
	ridBase,
	ridMask uint32
	nextID   uint32
	root     uint32
	depth    uint8
	shmMajor uint8
	buf      [32]byte
}

// dialX11 connects to display (":N" or ":N.S") over its unix socket without
// authentication, as jailoc's Xvfb accepts.
func dialX11(display string) (*x11, error) {
	d := strings.TrimPrefix(display, ":")
	d, _, _ = strings.Cut(d, ".")
	if _, err := strconv.Atoi(d); err != nil {
		return nil, fmt.Errorf("display %q: want :N", display)
	}
	addr := "/tmp/.X11-unix/X" + d
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("connect to X display %s: %w", display, err)
	}
	x := &x11{conn: conn}
	if err := x.setup(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("connect to X display %s: %w", display, err)
	}
	return x, nil
}

func (x *x11) Close() error { return x.conn.Close() }

func (x *x11) setup() error {
	req := []byte{'l', 0, 11, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := x.conn.Write(req); err != nil {
		return fmt.Errorf("send setup: %w", err)
	}
	var head [8]byte
	if _, err := io.ReadFull(x.conn, head[:]); err != nil {
		return fmt.Errorf("read setup reply: %w", err)
	}
	extra := make([]byte, int(binary.LittleEndian.Uint16(head[6:]))*4)
	if _, err := io.ReadFull(x.conn, extra); err != nil {
		return fmt.Errorf("read setup reply: %w", err)
	}
	if head[0] != 1 {
		reason := extra
		if n := int(head[1]); n <= len(reason) {
			reason = reason[:n]
		}
		return fmt.Errorf("connection refused: %q", reason)
	}
	x.ridBase = binary.LittleEndian.Uint32(extra[4:])
	x.ridMask = binary.LittleEndian.Uint32(extra[8:])
	vendorLen := int(binary.LittleEndian.Uint16(extra[16:]))
	formats := int(extra[21])
	off := 32 + roundUp(vendorLen, 4) + 8*formats
	if extra[20] == 0 || off+40 > len(extra) {
		return errors.New("setup reply has no screen")
	}
	x.root = binary.LittleEndian.Uint32(extra[off:])
	x.depth = extra[off+38]
	return nil
}

// request sends one request and, when it has a reply, reads it. Events are
// skipped; an X error is returned as an error.
func (x *x11) request(req []byte, fd int, reply bool) ([]byte, error) {
	x.seq++
	var err error
	if fd >= 0 {
		_, _, err = x.conn.WriteMsgUnix(req, unix.UnixRights(fd), nil)
	} else {
		_, err = x.conn.Write(req)
	}
	if err != nil {
		return nil, fmt.Errorf("send request %d: %w", req[0], err)
	}
	if !reply {
		return nil, nil
	}
	for {
		if _, err := io.ReadFull(x.conn, x.buf[:]); err != nil {
			return nil, fmt.Errorf("read reply: %w", err)
		}
		switch x.buf[0] {
		case 0:
			return nil, fmt.Errorf("request %d.%d failed with X error %d (value %#x)", x.buf[10], binary.LittleEndian.Uint16(x.buf[8:]), x.buf[1], binary.LittleEndian.Uint32(x.buf[4:]))
		case 1:
			out := append([]byte(nil), x.buf[:]...)
			if n := binary.LittleEndian.Uint32(x.buf[4:]); n > 0 {
				more := make([]byte, n*4)
				if _, err := io.ReadFull(x.conn, more); err != nil {
					return nil, fmt.Errorf("read reply: %w", err)
				}
				out = append(out, more...)
			}
			if got := binary.LittleEndian.Uint16(out[2:]); got != x.seq {
				return nil, fmt.Errorf("reply for request %d, want %d", got, x.seq)
			}
			return out, nil
		}
	}
}

// sync makes a round trip, so an error of an earlier request without a
// reply (ShmAttachFd) shows up here.
func (x *x11) sync() error {
	_, _, err := x.geometry()
	return err
}

func (x *x11) geometry() (width, height int, err error) {
	req := make([]byte, 8)
	req[0] = 14 // GetGeometry
	binary.LittleEndian.PutUint16(req[2:], 2)
	binary.LittleEndian.PutUint32(req[4:], x.root)
	r, err := x.request(req, -1, true)
	if err != nil {
		return 0, 0, fmt.Errorf("GetGeometry: %w", err)
	}
	return int(binary.LittleEndian.Uint16(r[16:])), int(binary.LittleEndian.Uint16(r[18:])), nil
}

// initShm finds MIT-SHM and checks it is at least 1.2, which has AttachFd.
func (x *x11) initShm() error {
	name := "MIT-SHM"
	req := make([]byte, 8+roundUp(len(name), 4))
	req[0] = 98                                                // QueryExtension
	binary.LittleEndian.PutUint16(req[2:], uint16(len(req)/4)) //nolint:gosec // G115: request of a short constant extension name
	binary.LittleEndian.PutUint16(req[4:], uint16(len(name)))  //nolint:gosec // G115: short constant extension name
	copy(req[8:], name)
	r, err := x.request(req, -1, true)
	if err != nil {
		return fmt.Errorf("QueryExtension MIT-SHM: %w", err)
	}
	if r[8] == 0 {
		return errors.New("the X server has no MIT-SHM extension")
	}
	x.shmMajor = r[9]
	r, err = x.request([]byte{x.shmMajor, 0, 1, 0}, -1, true) // ShmQueryVersion
	if err != nil {
		return fmt.Errorf("ShmQueryVersion: %w", err)
	}
	major, minor := binary.LittleEndian.Uint16(r[8:]), binary.LittleEndian.Uint16(r[10:])
	if major < 1 || (major == 1 && minor < 2) {
		return fmt.Errorf("MIT-SHM %d.%d has no AttachFd (needs 1.2)", major, minor)
	}
	return nil
}

// attachFd attaches the file behind fd as a shared memory segment the X
// server maps read-write, and returns the segment ID.
func (x *x11) attachFd(fd int) (uint32, error) {
	x.nextID++
	seg := x.ridBase | (x.nextID & x.ridMask)
	req := make([]byte, 12)
	req[0], req[1] = x.shmMajor, 6 // ShmAttachFd
	binary.LittleEndian.PutUint16(req[2:], 3)
	binary.LittleEndian.PutUint32(req[4:], seg)
	if _, err := x.request(req, fd, false); err != nil {
		return 0, fmt.Errorf("ShmAttachFd: %w", err)
	}
	if err := x.sync(); err != nil {
		return 0, fmt.Errorf("ShmAttachFd: %w", err)
	}
	return seg, nil
}

// getImage copies the root window area at x0,y0 of w by h pixels as
// ZPixmap (BGRX on a little-endian 24/32-bit server) to offset in seg.
func (x *x11) getImage(seg uint32, offset, x0, y0, w, h int) error {
	req := make([]byte, 32)
	req[0], req[1] = x.shmMajor, 4 // ShmGetImage
	binary.LittleEndian.PutUint16(req[2:], 8)
	binary.LittleEndian.PutUint32(req[4:], x.root)
	binary.LittleEndian.PutUint16(req[8:], uint16(x0))  //nolint:gosec // G115: capture area, clipped to the X screen
	binary.LittleEndian.PutUint16(req[10:], uint16(y0)) //nolint:gosec // G115: capture area, clipped to the X screen
	binary.LittleEndian.PutUint16(req[12:], uint16(w))  //nolint:gosec // G115: capture area, clipped to the X screen
	binary.LittleEndian.PutUint16(req[14:], uint16(h))  //nolint:gosec // G115: capture area, clipped to the X screen
	binary.LittleEndian.PutUint32(req[16:], 0xFFFFFFFF)
	req[20] = 2 // ZPixmap
	binary.LittleEndian.PutUint32(req[24:], seg)
	binary.LittleEndian.PutUint32(req[28:], uint32(offset)) //nolint:gosec // G115: capture refuses rings of 4 GiB or more
	r, err := x.request(req, -1, true)
	if err != nil {
		return fmt.Errorf("ShmGetImage %dx%d+%d+%d: %w", w, h, x0, y0, err)
	}
	if size := binary.LittleEndian.Uint32(r[12:]); int(size) != w*h*4 {
		return fmt.Errorf("ShmGetImage returned %d bytes for %dx%d at depth %d; want 32 bits per pixel", size, w, h, r[1])
	}
	return nil
}

// displayFromEnv is $DISPLAY, or :0.
func displayFromEnv() string {
	if d := os.Getenv("DISPLAY"); d != "" {
		return d
	}
	return ":0"
}
