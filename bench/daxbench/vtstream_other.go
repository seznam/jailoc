//go:build (darwin || linux) && !(darwin && cgo)

package main

import "errors"

func newVTStream(serveOptions, int, int, int, float64, auSink) (streamEncoder, error) {
	return nil, errors.New("-encoder vt needs macOS and a cgo build (CGO_ENABLED=1)")
}
