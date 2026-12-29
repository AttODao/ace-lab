//go:build !linux

package procutil

import "runtime"

// ReadSystemPressure returns minimal host telemetry on non-Linux platforms.
func ReadSystemPressure(path string) (SystemPressure, error) {
	return SystemPressure{CPUs: runtime.NumCPU()}, nil
}
