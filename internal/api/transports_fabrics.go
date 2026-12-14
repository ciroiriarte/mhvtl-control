package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"mhvtl-control/internal/apply"
	"mhvtl-control/internal/applyclient"
	"mhvtl-control/internal/transports"
)

// fabricsStatusWait bounds GET /transports/fabrics/status's helper call:
// past the helper's own bound on mhvtl-fabrics status
// (fabricsStatusTimeout, 10 s).
const fabricsStatusWait = 12 * time.Second

// fabricsStatusDTO is GET /api/v1/transports/fabrics/status: what
// mhvtl-fabrics status prints, run as root by the apply helper
// (apply.OpFabricsStatus), with the members of transports.FabricsStatus:
// the iSCSI targets (targets), and with FC records in fabrics.conf the FC
// targets, the FC ports with their link, degraded reason and ACLs (ports),
// fc_stale and warnings. Read-only: FC records are edited by hand for now.
//
// Available is false, and the status members absent, when the status
// cannot be had or read; Reason says why: no helper, a helper error, or a
// schema this daemon does not read.
type fabricsStatusDTO struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	*transports.FabricsStatus
}

func (s *Server) handleFabricsStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.fabricsStatus(r.Context()))
}

func (s *Server) fabricsStatus(ctx context.Context) fabricsStatusDTO {
	if s.cfg.Helper == nil {
		return fabricsStatusDTO{Reason: applyclient.ErrAbsent.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, fabricsStatusWait)
	defer cancel()
	resp, err := s.helperDo(ctx, apply.Request{Op: apply.OpFabricsStatus})
	switch {
	case errors.Is(err, applyclient.ErrAbsent):
		return fabricsStatusDTO{Reason: applyclient.ErrAbsent.Error()}
	case err != nil:
		log.Printf("transports/fabrics: apply helper: %v", err)
		return fabricsStatusDTO{Reason: "the apply helper did not answer; the daemon log has the cause"}
	case resp.Result != apply.ResultOK:
		return fabricsStatusDTO{Reason: "the apply helper answered " + resp.Result + ": " + resp.Message}
	}
	st, err := transports.ParseFabricsStatus(resp.FabricsStatus)
	if err != nil {
		return fabricsStatusDTO{Reason: err.Error()}
	}
	return fabricsStatusDTO{Available: true, FabricsStatus: st}
}
