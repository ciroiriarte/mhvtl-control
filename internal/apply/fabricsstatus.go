package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"time"
)

// fabricsStatusTimeout bounds a fabrics_status request's mhvtl-fabrics
// call. status reads configfs, sysfs and the state file, normally in
// milliseconds; it waits for nothing an apply holds.
var fabricsStatusTimeout = 10 * time.Second

// maxFabricsStatus bounds the status answer so that the response fits what
// the daemon reads of one (applyclient, MaxRequest), with room for the
// rest of the response. Two ports with two ACLs of five LUNs each print
// about 3 KiB.
const maxFabricsStatus = MaxRequest - 64<<10

// ErrFabricsStatus: mhvtl-fabrics status did not answer, or did not answer
// JSON.
const ErrFabricsStatus = "fabrics_status"

// runFabricsStatus is Config.FabricsStatus as installed: mhvtl-fabrics
// status on the configuration directory's fabrics.conf and device.conf
// (mhvtl-fabrics(1) -c and -d). Its stderr is not kept: it may quote
// fabrics.conf.
func runFabricsStatus(configDir string) func(ctx context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		return exec.CommandContext(ctx, "mhvtl-fabrics",
			"-c", filepath.Join(configDir, fabricsConf),
			"-d", filepath.Join(configDir, deviceConf), "status").Output()
	}
}

// fabricsStatus answers OpFabricsStatus: what mhvtl-fabrics status prints,
// unparsed, as long as it is one JSON value. It runs as root because status
// reads the state file (0600) for the targets mhvtl-fabrics owns: run as
// another user it reports every target as not owned.
func (h *Helper) fabricsStatus(ctx context.Context) Response {
	if h.cfg.FabricsStatus == nil {
		return Response{Result: ResultError, Error: ErrFabricsStatus, Message: "mhvtl-fabrics status is not available"}
	}
	ctx, cancel := context.WithTimeout(ctx, fabricsStatusTimeout)
	defer cancel()
	out, err := h.cfg.FabricsStatus(ctx)
	var ee *exec.ExitError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return Response{Result: ResultError, Error: ErrFabricsStatus, Message: "mhvtl-fabrics is not installed"}
	case err != nil && ctx.Err() != nil:
		return Response{Result: ResultError, Error: ErrFabricsStatus, Message: "mhvtl-fabrics status timed out"}
	case errors.As(err, &ee):
		return Response{Result: ResultError, Error: ErrFabricsStatus,
			Message: fmt.Sprintf("mhvtl-fabrics status: %s; run it as root for the cause", runStatus(err))}
	case err != nil:
		return Response{Result: ResultError, Error: ErrFabricsStatus, Message: "mhvtl-fabrics status: " + runStatus(err)}
	case len(out) > maxFabricsStatus:
		return Response{Result: ResultError, Error: ErrFabricsStatus, Message: fmt.Sprintf("mhvtl-fabrics status printed more than %d bytes", maxFabricsStatus)}
	case !json.Valid(out):
		return Response{Result: ResultError, Error: ErrFabricsStatus, Message: "mhvtl-fabrics status did not print JSON"}
	}
	return Response{Result: ResultOK, FabricsStatus: json.RawMessage(out)}
}
