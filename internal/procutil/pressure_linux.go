//go:build linux

package procutil

import (
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// ReadSystemPressure collects host memory availability, 1-minute load average,
// CPU count, and optional filesystem free space for path.
func ReadSystemPressure(path string) (SystemPressure, error) {
	p := SystemPressure{
		CPUs: runtime.NumCPU(),
	}
	var errs []error

	memData, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		errs = append(errs, fmt.Errorf("procutil: read /proc/meminfo: %w", err))
	} else if memBytes, perr := parseProcMemInfo(memData); perr != nil {
		errs = append(errs, perr)
	} else {
		p.MemAvailableBytes = memBytes
	}

	loadData, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		errs = append(errs, fmt.Errorf("procutil: read /proc/loadavg: %w", err))
	} else if load1, perr := parseProcLoadAvg1(loadData); perr != nil {
		errs = append(errs, perr)
	} else {
		p.LoadAvg1 = load1
	}

	if trimmedPath := strings.TrimSpace(path); trimmedPath != "" {
		var st syscall.Statfs_t
		if err := syscall.Statfs(trimmedPath, &st); err != nil {
			errs = append(errs, fmt.Errorf("procutil: statfs %s: %w", trimmedPath, err))
		} else if st.Bsize > 0 {
			bsize := uint64(st.Bsize)
			bavail := uint64(st.Bavail)
			if bavail > math.MaxUint64/bsize {
				p.DiskFreeBytes = math.MaxUint64
			} else {
				p.DiskFreeBytes = bavail * bsize
			}
		} else {
			errs = append(errs, fmt.Errorf("procutil: statfs %s: non-positive block size %d", trimmedPath, st.Bsize))
		}
	}

	return p, errors.Join(errs...)
}

func parseProcMemInfo(data []byte) (uint64, error) {
	var (
		hasFree bool
		freeStr string
	)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "MemAvailable:":
			availKiB, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("procutil: parse /proc/meminfo MemAvailable %q: %w", fields[1], err)
			}
			if availKiB > math.MaxUint64/1024 {
				return 0, fmt.Errorf("procutil: /proc/meminfo MemAvailable overflow: %d KiB", availKiB)
			}
			return availKiB * 1024, nil
		case "MemFree:":
			freeStr = fields[1]
			hasFree = true
		}
	}
	if hasFree {
		freeKiB, err := strconv.ParseUint(freeStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("procutil: parse /proc/meminfo MemFree %q: %w", freeStr, err)
		}
		if freeKiB > math.MaxUint64/1024 {
			return 0, fmt.Errorf("procutil: /proc/meminfo MemFree overflow: %d KiB", freeKiB)
		}
		return freeKiB * 1024, nil
	}
	return 0, errors.New("procutil: /proc/meminfo missing MemAvailable and MemFree")
}

func parseProcLoadAvg1(data []byte) (float64, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, errors.New("procutil: /proc/loadavg is empty")
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("procutil: parse /proc/loadavg %q: %w", fields[0], err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("procutil: invalid /proc/loadavg value %q", fields[0])
	}
	return v, nil
}
