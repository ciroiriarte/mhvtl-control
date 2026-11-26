package drivestats

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"mhvtl-control/internal/config"
	"mhvtl-control/internal/scsi"
)

// writeAttributeTimeout bounds one WRITE ATTRIBUTE.
const writeAttributeTimeout = 30 * time.Second

// ErrMediumChanged means the drive may not hold the cartridge the caller
// expected: its medium serial number differs or is absent, or READ or
// WRITE ATTRIBUTE met UNIT ATTENTION, as after a load. Nothing was written.
var ErrMediumChanged = errors.New("the cartridge in the drive changed")

// ErrWriteUnverified means WRITE ATTRIBUTE succeeded but the drive no
// longer showed the expected cartridge right after, so the attributes may
// have gone to another one.
var ErrWriteUnverified = errors.New("the write could not be verified")

// attrSerial is the MEDIUM SERIAL NUMBER MAM attribute (0401h, SPC-4),
// which no initiator can write: mhVTL sets it when the cartridge is made
// (usr/cmd/mktape.c:235, usr/vtlcart_raw.c:1087 at 2c40a93).
const attrSerial = 0x0401

// attrLoadCount is the LOAD COUNT MAM attribute (0003h, SPC-4).
const attrLoadCount = 0x0003

// WriteAttributes writes MAM attributes to the cartridge loaded in d with
// WRITE ATTRIBUTE, through the sg node Read uses, for partition 0 (the host
// attributes are not per partition in mhVTL: usr/cmd/vtltape.c:442 at
// 2c40a93). vtltape rewrites the cartridge's MAM files once the command
// succeeds (usr/ssc.c:1463 at 2c40a93). want is the cartridge's medium
// serial number (0401h) and load count (0003h) as its MAM file holds them:
// vtltape saves the MAM on every load (usr/cmd/vtltape.c:1388), so while
// the cartridge is loaded the file's load count is the drive's.
//
// A backup application can swap the cartridge through the changer at any
// time, so the cartridge in the drive is identified before the write by its
// medium serial number and its MAM load count (0003h), which vtltape bumps
// on every load (usr/cmd/vtltape.c:1355 at 2c40a93); both must be want's,
// and both are read again after the write and must be unchanged.
// Nothing makes the check and the write atomic: mhVTL keeps one pending
// UNIT ATTENTION per drive, not one per initiator (usr/ssc.c:2068 at
// 2c40a93), and the library's unload ignores PREVENT
// (usr/cmd/vtltape.c:1977). A swap between the first read and the write
// whose UNIT ATTENTION is still pending fails the write, so nothing is
// written; one that another initiator's command acknowledged lets the write
// reach the other cartridge, and the second read reports it as
// ErrWriteUnverified, including a swap and swap back (the load count
// moved); so does an unload and reload of the same cartridge. Only a
// cartridge with the same serial number and load count as the expected
// one, such as a cartridge directory copied by hand, can pass the checks,
// or a cartridge whose MAM vtltape cannot save (its load count then moves
// only in memory, so the file's no longer matches and the edit is refused
// until it is reloaded).
//
// UNIT ATTENTION is not retried: on the first read it is ErrMediumChanged
// (a cartridge was just loaded, or the drive had another one pending; the
// caller may send the edit again, once per pending one), on the
// write ErrMediumChanged, and on the second read ErrWriteUnverified.
// Reporting it clears it for every initiator, as with any command mhVTL does
// not exempt (usr/cmd/vtltape.c:1399,1476 at 2c40a93).
//
// Errors are as Read's: ErrUnavailable when the node cannot be found or
// opened, ErrReserved on RESERVATION CONFLICT, and a *scsi.SenseError on
// CHECK CONDITION, such as NOT READY when no cartridge is loaded; and
// ErrMediumChanged and ErrWriteUnverified.
func (r *Reader) WriteAttributes(d config.Drive, want Identity, attrs []scsi.Attribute) error {
	params, err := scsi.WriteAttributeParams(attrs)
	if err != nil {
		return err
	}
	path, err := r.Locate(d)
	if err != nil {
		return err
	}
	if r.Open == nil {
		return fmt.Errorf("%w: drive %d: no opener", ErrUnavailable, d.ID)
	}
	dev, err := r.Open(path)
	if err != nil {
		return fmt.Errorf("%w: drive %d: open %s: %w", ErrUnavailable, d.ID, path, err)
	}
	defer dev.Close()
	out, ok := dev.(scsi.DataOutDevice)
	if !ok {
		return fmt.Errorf("%w: drive %d: %s cannot send data", ErrUnavailable, d.ID, path)
	}
	wrap := func(op string, err error) error {
		var st *scsi.StatusError
		if errors.As(err, &st) && st.Status == statusReservationConflict {
			return fmt.Errorf("drive %d: %w: %w", d.ID, ErrReserved, err)
		}
		return fmt.Errorf("drive %d: %s: %w", d.ID, op, err)
	}
	if want.Serial == "" || want.Loads == "" {
		return fmt.Errorf("drive %d: %w: no medium serial number and load count to check the cartridge against", d.ID, ErrMediumChanged)
	}
	before, err := readIdentity(dev)
	switch {
	case isUnitAttention(err):
		return fmt.Errorf("drive %d: %w: %s (%v); send the edit again", d.ID, ErrMediumChanged, uaCause(err), err)
	case err != nil:
		return wrap("read attribute", err)
	case before.Serial != want.Serial:
		return fmt.Errorf("drive %d: %w: it holds medium serial %q, not %q", d.ID, ErrMediumChanged, before.Serial, want.Serial)
	case before.Loads != want.Loads:
		return fmt.Errorf("drive %d: %w: medium serial %q at load count %s, not %s as in its MAM file (reloaded since, or another cartridge with that serial)",
			d.ID, ErrMediumChanged, before.Serial, loadCount(before.Loads), loadCount(want.Loads))
	}
	_, err = out.DoOut(scsi.WriteAttributeCDB(0, uint32(len(params))), params, writeAttributeTimeout)
	if isUnitAttention(err) {
		return fmt.Errorf("drive %d: %w: UNIT ATTENTION before the write (%v)", d.ID, ErrMediumChanged, err)
	}
	if err != nil {
		return wrap("write attribute", err)
	}
	after, err := readIdentity(dev)
	switch {
	case err != nil:
		return fmt.Errorf("drive %d: %w: reading the cartridge's identity after the write: %v", d.ID, ErrWriteUnverified, err)
	case after != before:
		return fmt.Errorf("drive %d: %w: before the write it held medium serial %q at load count %s, after it %q at load count %s; the cartridge was reloaded or swapped, and the attributes may have been written to another cartridge",
			d.ID, ErrWriteUnverified, before.Serial, loadCount(before.Loads), after.Serial, loadCount(after.Loads))
	}
	return nil
}

// Identity tells one load of one cartridge from another: its medium serial
// number (scsi.TrimField of 0401h) and MAM load count (0003h, hex of the
// raw bytes), "" when not reported.
type Identity struct{ Serial, Loads string }

// loadCount shows a hex load count as a number where it is one.
func loadCount(h string) string {
	if b, err := hex.DecodeString(h); err == nil && len(b) == 8 {
		return strconv.FormatUint(binary.BigEndian.Uint64(b), 10)
	}
	return h
}

// identityAllocation holds every attribute from 0003h on: vtltape answers
// about 1 KiB for an LTO cartridge.
const identityAllocation = 8192

// readIdentity reads the medium serial number and load count of the
// cartridge in dev with one READ ATTRIBUTE from 0003h, so both describe the
// same moment.
func readIdentity(dev scsi.Device) (Identity, error) {
	buf := make([]byte, identityAllocation)
	n, _, err := dev.Do(scsi.ReadAttributeCDB(0, attrLoadCount, uint32(len(buf))), buf, writeAttributeTimeout)
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	if v, ok := scsi.FindAttribute(buf[:n], attrSerial); ok {
		id.Serial = scsi.TrimField(v)
	}
	if v, ok := scsi.FindAttribute(buf[:n], attrLoadCount); ok && len(v) > 0 {
		id.Loads = hex.EncodeToString(v)
	}
	return id, nil
}

// uaCause names what a UNIT ATTENTION reports: a load for 28h, otherwise
// only that the drive had one pending (such as 29h after a reset or 3Fh
// after a change of its LUNs or inquiry data).
func uaCause(err error) string {
	var se *scsi.SenseError
	if errors.As(err, &se) && se.ASC == 0x28 {
		return "a cartridge was just loaded"
	}
	return "the drive had a UNIT ATTENTION pending"
}

func isUnitAttention(err error) bool {
	var se *scsi.SenseError
	return errors.As(err, &se) && se.Key == scsi.KeyUnitAttention
}
