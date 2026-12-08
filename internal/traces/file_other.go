//go:build !linux && !darwin

package traces

import "errors"

// ReadLocal is unsupported on this platform. The safe path walk needs
// openat with O_NOFOLLOW, which this build does not use.
func ReadLocal(string) ([]byte, error) {
	return nil, errors.New("trace file import requires Linux or macOS")
}
