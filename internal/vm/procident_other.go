//go:build !linux && !darwin

package vm

import "errors"

// processIdentity is unavailable: records carry no identity, so a PID alone
// decides liveness.
func processIdentity(int) (string, error) {
	return "", errors.New("process identity is not supported on this platform")
}
