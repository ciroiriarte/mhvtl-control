package transports

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// FabricsStatus is what mhvtl-fabrics status prints (mhvtl-fabrics(1)
// status, and tests/fabrics-status.schema.json in the mhVTL tree, which
// describes both schemas). Schema 1 is the iSCSI object, "fabric":"iscsi"
// and no schema member; schema 2, printed when fabrics.conf has an FC
// record, adds the FC members (markh794/mhvtl#383). Members either schema
// leaves out are empty here, never nil; members a later mhvtl-fabrics adds
// to schema 2 are ignored.
type FabricsStatus struct {
	Schema       int                 `json:"schema"`
	ISCSITargets []StatusISCSITarget `json:"targets"`
	// ISCSIStale are the iSCSI targets an earlier apply created that are
	// no longer configured.
	ISCSIStale      []string `json:"stale"`
	AllowedNetworks []string `json:"allowed_networks"`
	// FirewallLoaded is nil when nft cannot tell, or without Allowed
	// network.
	FirewallLoaded *bool `json:"firewall_loaded"`
	// Error is schema 2's error member: what status could not read.
	Error     string     `json:"error,omitempty"`
	FCTargets []FCTarget `json:"fc_targets"`
	FCPorts   []FCPort   `json:"ports"`
	FCStale   []FCStale  `json:"fc_stale"`
	Warnings  []string   `json:"warnings"`
}

// StatusISCSITarget is one configured iSCSI target as status reports it.
type StatusISCSITarget struct {
	ID         int               `json:"id"`
	WWN        string            `json:"wwn"`
	Present    bool              `json:"present"`
	Enabled    bool              `json:"enabled"`
	Endpoints  []StatusEndpoint  `json:"endpoints"`
	LUNs       []StatusLUN       `json:"luns"`
	Initiators []StatusInitiator `json:"initiators"`
}

// StatusEndpoint is an iSCSI portal and the MTU of the interface holding
// its address (nil when unknown).
type StatusEndpoint struct {
	Portal string `json:"portal"`
	MTU    *int   `json:"mtu"`
}

// StatusLUN is a planned LUN: its backstore, whether the backstore exists
// and whether the LUN is linked to it.
type StatusLUN struct {
	LUN            int    `json:"lun"`
	Backstore      string `json:"backstore"`
	BackstoreReady bool   `json:"backstore_ready"`
	Mapped         bool   `json:"mapped"`
}

// StatusInitiator is an iSCSI initiator of a target; CHAP as booleans.
type StatusInitiator struct {
	Name       string `json:"name"`
	Present    bool   `json:"present"`
	CHAP       bool   `json:"chap"`
	MutualCHAP bool   `json:"mutual_chap"`
	LoggedIn   bool   `json:"logged_in"`
}

// FCTarget is an "FC target:" record: the device.conf ID it exports, the
// ports it is limited to (empty: every port of the FC record), its LUN
// base and its initiator WWPNs.
type FCTarget struct {
	ID         int      `json:"id"`
	Ports      []string `json:"ports"`
	LUNBase    int      `json:"lun_base"`
	Initiators []string `json:"initiators"`
}

// FCPort is a Port of the FC record and the target mhvtl-fabrics keeps on
// it. The pointer members are null in the status when unknown: Fabric when
// no supported driver runs the port, Host, LinkState and Speed when
// /sys/class/fc_host has no such port, DemoAttributes for any fabric but
// efct.
type FCPort struct {
	WWPN   string  `json:"wwpn"`
	Fabric *string `json:"fabric"`
	Driver *string `json:"driver"`
	Host   *string `json:"host"`
	// LinkState and Speed are fc_host's port_state and speed, as the
	// kernel prints them ("Online", "16 Gbit").
	LinkState *string `json:"link_state"`
	Speed     *string `json:"speed"`
	// DegradedReason is why apply leaves the port alone; nil when it
	// does not. Degraded is whether it has one.
	DegradedReason *string `json:"degraded_reason"`
	Degraded       bool    `json:"degraded"`
	FCTape         *bool   `json:"fc_tape"`
	Experimental   bool    `json:"experimental"`
	RTPI           *int    `json:"rtpi"`
	// Present and Enabled are the target's: whether its configfs
	// directory exists and its TPG is enabled.
	Present           bool `json:"present"`
	Enabled           bool `json:"enabled"`
	GenerateNodeACLs  *int `json:"generate_node_acls"`
	CacheDynamicACLs  *int `json:"cache_dynamic_acls"`
	DemoModeLoginOnly *int `json:"demo_mode_login_only"`
	// DemoAttributes is, for efct, whether the demo mode attributes apply
	// set read back: verified, mismatch or unverifiable.
	DemoAttributes *string `json:"demo_attributes"`
	// FenceStuck names the fence step on the target itself that never
	// returned.
	FenceStuck *string     `json:"fence_stuck"`
	LUNs       []StatusLUN `json:"luns"`
	ACLs       []FCACL     `json:"acls"`
}

// FCACL is an initiator's ACL on an FC port: a configured one, or one the
// configuration dropped that is still there.
type FCACL struct {
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
	Present    bool   `json:"present"`
	// LoggedIn is nil when the driver cannot tell.
	LoggedIn *bool `json:"logged_in"`
	// ACLRetained is why a dropped ACL is still there: "session active",
	// "session unknown" or "pending"; nil for a configured ACL or one that
	// is gone.
	ACLRetained *string `json:"acl_retained"`
	FenceStuck  *string `json:"fence_stuck"`
	// MappedLUNs are the mappings configfs holds now, PlannedLUNs those
	// apply would make; the counts are their lengths.
	MappedLUNs      []LUNMapping `json:"mapped_luns"`
	PlannedLUNs     []LUNMapping `json:"planned_luns"`
	MappedLUNCount  int          `json:"mapped_lun_count"`
	PlannedLUNCount int          `json:"planned_lun_count"`
}

// LUNMapping is a mapped LUN the initiator sees and the TPG LUN behind it.
type LUNMapping struct {
	MappedLUN int `json:"mapped_lun"`
	TPGLUN    int `json:"tpg_lun"`
}

// FCStale is a port an earlier apply created a target on that is no longer
// configured.
type FCStale struct {
	Fabric string `json:"fabric"`
	WWPN   string `json:"wwpn"`
}

// ErrStatusSchema is a status of a schema ParseFabricsStatus does not
// read: printed by an mhvtl-fabrics newer than this mhvtl-control.
var ErrStatusSchema = errors.New("unsupported mhvtl-fabrics status schema")

// ParseFabricsStatus parses mhvtl-fabrics status: one JSON object, schema 1
// or 2. Any other schema is ErrStatusSchema, with the schema named.
func ParseFabricsStatus(data []byte) (*FabricsStatus, error) {
	var probe struct {
		Schema *json.RawMessage `json:"schema"`
		Fabric *string          `json:"fabric"`
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return nil, errors.New("mhvtl-fabrics status: not a JSON object")
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("mhvtl-fabrics status: %w", err)
	}
	schema := 1
	switch {
	case probe.Schema != nil:
		if err := json.Unmarshal(*probe.Schema, &schema); err != nil {
			return nil, fmt.Errorf("%w %s; this mhvtl-control reads schemas 1 and 2", ErrStatusSchema, *probe.Schema)
		}
	case probe.Fabric == nil || *probe.Fabric != "iscsi":
		return nil, errors.New("mhvtl-fabrics status: neither schema 1 (fabric iscsi) nor a schema member")
	}
	if schema != 1 && schema != 2 {
		return nil, fmt.Errorf("%w %d; this mhvtl-control reads schemas 1 and 2", ErrStatusSchema, schema)
	}
	s := &FabricsStatus{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("mhvtl-fabrics status schema %d: %w", schema, err)
	}
	s.Schema = schema
	s.normalize()
	return s, nil
}

// orEmpty is s, or an empty slice for nil, so that JSON shows [].
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// normalize makes every list non-nil and sets the derived members.
func (s *FabricsStatus) normalize() {
	s.ISCSITargets = orEmpty(s.ISCSITargets)
	s.ISCSIStale = orEmpty(s.ISCSIStale)
	s.AllowedNetworks = orEmpty(s.AllowedNetworks)
	s.FCTargets = orEmpty(s.FCTargets)
	s.FCPorts = orEmpty(s.FCPorts)
	s.FCStale = orEmpty(s.FCStale)
	s.Warnings = orEmpty(s.Warnings)
	for i := range s.ISCSITargets {
		t := &s.ISCSITargets[i]
		t.Endpoints, t.LUNs, t.Initiators = orEmpty(t.Endpoints), orEmpty(t.LUNs), orEmpty(t.Initiators)
	}
	for i := range s.FCTargets {
		t := &s.FCTargets[i]
		t.Ports, t.Initiators = orEmpty(t.Ports), orEmpty(t.Initiators)
	}
	for i := range s.FCPorts {
		p := &s.FCPorts[i]
		p.Degraded = p.DegradedReason != nil
		p.LUNs, p.ACLs = orEmpty(p.LUNs), orEmpty(p.ACLs)
		for j := range p.ACLs {
			a := &p.ACLs[j]
			a.MappedLUNs, a.PlannedLUNs = orEmpty(a.MappedLUNs), orEmpty(a.PlannedLUNs)
			a.MappedLUNCount, a.PlannedLUNCount = len(a.MappedLUNs), len(a.PlannedLUNs)
		}
	}
}
