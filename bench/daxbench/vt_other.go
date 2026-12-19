//go:build !(darwin && cgo)

package main

import "errors"

func newVTEncoder(*ring, bool, vtOptions) (encoder, error) {
	return nil, errors.New("-consume vt and vt-copy need macOS and a cgo build (CGO_ENABLED=1)")
}
