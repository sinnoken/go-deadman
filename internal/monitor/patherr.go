// Probe path errors: why a target fails because the probe cannot run, not because the network drops packets.

package monitor

import (
	"errors"
	"io/fs"
	"os/exec"
	"syscall"

	probing "github.com/prometheus-community/pro-bing"
)

// PathErr is the cause of a probe path that cannot work at all, as opposed to ordinary packet loss.
type PathErr int

// The PathErr causes.
const (
	PathOK            PathErr = iota // no known path error
	PathPingNotFound                 // the system ping executable is missing
	PathNoPermission                 // no permission to open an ICMP socket or run ping
	PathDFUnsupported                // native ICMP cannot set DF here
	PathOther                        // any other error from starting a probe
)

// String is the short ASCII reason shown in HISTORY; empty for PathOK.
func (e PathErr) String() string {
	switch e {
	case PathPingNotFound:
		return "ping not found"
	case PathNoPermission:
		return "no ICMP permission"
	case PathDFUnsupported:
		return "DF unsupported"
	case PathOther:
		return "probe error"
	}
	return ""
}

// classifyPathErr maps an error from starting a probe (session creation, Run or exec) to a PathErr; nil gives PathOK.
func classifyPathErr(err error) PathErr {
	switch {
	case err == nil:
		return PathOK
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return PathPingNotFound
	case errors.Is(err, errDFUnsupported), errors.Is(err, probing.ErrDFNotSupported):
		return PathDFUnsupported
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES), permanentNativeError(err):
		return PathNoPermission
	}
	return PathOther
}

// setPathErr records the path error for the probe generation epoch; a stale epoch is ignored, like record.
func (d *Device) setPathErr(epoch uint64, e PathErr) {
	d.mu.Lock()
	if d.probeEpoch != epoch || d.PathErr == e {
		d.mu.Unlock()
		return
	}
	d.PathErr = e
	d.mu.Unlock()
	signalUpdate()
}
