package procutil

import (
	"errors"
	"fmt"
	"syscall"
	"time"
)

// AfterFunc schedules a timer channel (compatible with clock.After and time.After).
type AfterFunc func(time.Duration) <-chan time.Time

// PGIDAlive reports whether any process in the given process group still exists.
func PGIDAlive(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return !errors.Is(err, syscall.ESRCH)
}

// KillProcessGroup sends SIGTERM to -pgid, waits up to sigtermGrace (bounded by
// wallBudget) for the leader and all group descendants to exit, then escalates
// to SIGKILL and waits up to reapWindow for kernel reaping.
func KillProcessGroup(
	pgid int,
	after AfterFunc,
	sigtermGrace, wallBudget, reapWindow time.Duration,
	waitDone <-chan error,
) error {
	if pgid <= 0 {
		return nil
	}
	if pgid == 1 {
		return fmt.Errorf("procutil: invalid process group %d", pgid)
	}
	if after == nil {
		after = time.After
	}
	if sigtermGrace < 0 {
		sigtermGrace = 0
	}
	if wallBudget <= 0 {
		wallBudget = sigtermGrace
	}
	if reapWindow <= 0 {
		reapWindow = 2 * time.Second
	}

	var waitErr error
	leaderReaped := waitDone == nil
	escalated := false

	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		escalated = true
		waitErr = errors.Join(waitErr, err)
	}

	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()

	if !escalated {
		deadlineCh := after(sigtermGrace)
		wallTimer := time.NewTimer(wallBudget)
		defer wallTimer.Stop()
		waitDoneCh := waitDone

		for {
			if waitDoneCh != nil {
				select {
				case waitErr = <-waitDoneCh:
					leaderReaped = true
					waitDoneCh = nil
				default:
				}
			}
			if leaderReaped && !PGIDAlive(pgid) {
				return waitErr
			}
			select {
			case waitErr = <-waitDoneCh:
				leaderReaped = true
				waitDoneCh = nil
			case <-deadlineCh:
				escalated = true
			case <-wallTimer.C:
				escalated = true
			case <-poll.C:
			}
			if escalated {
				break
			}
		}
	}

	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		waitErr = errors.Join(waitErr, err)
	}
	reapTimer := time.NewTimer(reapWindow)
	defer reapTimer.Stop()
	if !leaderReaped && waitDone != nil {
		select {
		case werr := <-waitDone:
			leaderReaped = true
			if werr != nil {
				waitErr = errors.Join(waitErr, werr)
			}
		case <-reapTimer.C:
			return errors.Join(waitErr, fmt.Errorf("procutil: process group -%d survived SIGKILL reap window", pgid))
		}
	}
	for PGIDAlive(pgid) {
		select {
		case <-reapTimer.C:
			return errors.Join(waitErr, fmt.Errorf("procutil: process group -%d survived SIGKILL reap window", pgid))
		case <-poll.C:
		}
	}
	return waitErr
}
