# mhVTL Control

mhVTL Control (`mhvtl-control`) is an independent web control plane for
[mhVTL](https://github.com/markh794/mhvtl): a REST API and a web dashboard for
its virtual tape libraries. It is not part of the mhVTL project. It shows each
library's drives, slots and import/export station live from the SCSI medium
changer, mounts and moves cartridges, creates and edits media, reports drive
statistics and device nodes, and formats raw disks as cartridges.

It is a single self-contained binary with the dashboard built in, and uses only
the Go standard library.

The dashboard refreshes itself while its tab is visible: libraries and system
every 10 seconds, media, disks and transports every 30, the configuration every minute. A
cartridge an application loads or moves shows up without clicking Refresh.
It skips a refresh while a dialog is open or a change is still running, keeps
scroll position, focus and expanded lists across refreshes, and redraws a panel
only when its data changed. The Auto-refresh button next to Refresh pauses it
in that browser.

## Install

### From the OBS repositories

mhvtl-control is built on the openSUSE Build Service in
[`home:ciriarte:mhvtl`](https://build.opensuse.org/project/show/home:ciriarte:mhvtl),
the same repositories that carry mhVTL itself, for openSUSE Tumbleweed, Slowroll
and Leap 16.0, Rocky Linux and AlmaLinux 9 and 10, Debian 12 and 13 (Proxmox VE 8
and 9) and Ubuntu 24.04 and 26.04, x86_64 only. These are personal builds, not
packages the mhVTL project supports. With the repository added, `zypper update`,
`dnf upgrade` and `apt upgrade` keep mhVTL and mhvtl-control current.

Add the repository and install mhVTL as described in mhVTL's
[OBS install guide](https://github.com/ciroiriarte/mhvtl/blob/fe28eb2/docs/packaging/install-from-obs.md),
which covers the repository path for each release, the kernel module (KMP or DKMS)
and the Slowroll repository priority. Then, as root:

```sh
zypper install mhvtl-control    # openSUSE
dnf install mhvtl-control       # Rocky, AlmaLinux
apt-get install mhvtl-control   # Debian, Ubuntu, Proxmox VE
```

The package recommends mhVTL, so installing it on its own also pulls in mhVTL's
user-space package, but not the kernel module; follow the guide for that. If dnf
pulled mhVTL in this way, `dnf remove mhvtl-control` removes it again. Install
mhVTL explicitly first, or keep it with `dnf mark install mhvtl-utils mhvtl-dkms`.

### From the release files

Packages for Debian/Ubuntu (`.deb`) and RHEL/Rocky/Alma and openSUSE (`.rpm`),
and static binaries, all for amd64 and arm64, are attached to each
[release](https://github.com/ciroiriarte/mhvtl-control/releases). Use them for
arm64, air-gapped hosts, or a release older than what the repositories carry.

```sh
# Debian, Ubuntu
sudo apt install ./mhvtl-control_0.7.0-1_amd64.deb
# RHEL, Rocky, Alma
sudo dnf install ./mhvtl-control-0.7.0-1.el9.x86_64.rpm
# openSUSE
sudo zypper install ./mhvtl-control-0.7.0-1.x86_64.rpm
```

The package installs `/usr/bin/mhvtl-control`, `mhvtl-control.service` and
`/etc/mhvtl-control/mhvtl-control.env`, and the configuration helper
`/usr/libexec/mhvtl-control/mhvtl-control-apply` with
`mhvtl-control-apply.socket` and its units. Nothing is enabled on install. The
helper's units stay disabled until you turn configuration writes on (see
[Configuration editor](#configuration-editor)). To start mhvtl-control:

```sh
sudo systemctl enable --now mhvtl-control
```

The dashboard is then at <http://127.0.0.1:8080/>. mhvtl-control needs a configured
mhVTL (`/etc/mhvtl/device.conf`) to show anything, but may start before it.

To install the static binary instead, copy it to `/usr/bin/mhvtl-control`,
`dist/mhvtl-control.service` from the source to `/usr/lib/systemd/system/`,
`dist/mhvtl-control.env` to `/etc/mhvtl-control/` (directory mode 0750, file
mode 0600), and `dist/mhvtl-control.tmpfiles` to
`/usr/lib/tmpfiles.d/mhvtl-control.conf`; then create `/var/lib/mhvtl-control-apply`
mode 0700 and run `systemd-tmpfiles --create mhvtl-control.conf`. The unit
refuses to start without those two directories. The static archive holds only
the daemon, not the configuration helper, so the configuration editor stays
read-only with it; for writes, install a package or use `make install`.

`make install` does the same from a source tree, except the `systemd-tmpfiles`
run, and keeps an existing `mhvtl-control.env`. It also installs the
configuration helper and its units, disabled. It does not install
`dist/mhvtl-control.preset`, which the RPM installs, so a later
`systemctl preset-all` may enable them where the preset policy enables by default.

## Configure

Options live in `/etc/mhvtl-control/mhvtl-control.env`. Restart mhvtl-control after changing them.
Up to 0.2.0 they lived in `/etc/mhvtl/mhvtl-control.env`; while the new file is
absent, mhvtl-control still reads the old one and logs that it is deprecated.

```sh
MHVTL_CONTROL_OPTS="--listen 0.0.0.0:8080 --tls-cert /etc/mhvtl/mhvtl-control.crt --tls-key /etc/mhvtl/mhvtl-control.key"
MHVTL_CONTROL_API_TOKEN=change-me
```

mhvtl-control binds the loopback interface by default, and refuses a non-loopback
address without a token (`--insecure` overrides that). `mhvtl-control -h` and
`man mhvtl-control` list every option.

Browsers can't make changes from another site: POST, PATCH and DELETE requests
whose `Sec-Fetch-Site` or `Origin` header names another origin get 403, unless
that origin is the `--cors-origin`. Scripts and curl send neither header and are
unaffected. `--cors-origin '*'` lets every origin through only when a token is
set. On loopback without a token, requests must also address the daemon
as `localhost` or a loopback IP, or they get 421; this stops DNS rebinding. Set a
token to serve it under another name, for example behind a reverse proxy that
passes the original `Host`, or have the proxy send `Host: localhost`.

The service runs as root, as the mhVTL message queue, the `/dev/sg*` nodes and
the disks it formats are root's. It drops every capability except
`CAP_DAC_OVERRIDE` and runs with systemd's sandboxing; `dist/mhvtl-control.service`
explains each exception. The sandbox hides `/home`, so media homes there aren't
supported.

## Configuration editor

The dashboard's Configuration view and the `/api/v1/config` routes show
mhVTL's configuration (`device.conf`, `library_contents.<id>` and
`mhvtl.conf`) and check it against the device personalities and the live
state of the libraries. With writes turned on, they also change it: add, edit
and delete libraries, drives, storage slots and MAP slots, and set `CAPACITY`,
`VERBOSE` and `VTL_DEBUG` in `mhvtl.conf`. A change takes three steps:

1. Stage: edits collect in a stage that mhvtl-control keeps in memory. A stage
   expires 30 minutes after its last use, and is lost when mhvtl-control
   restarts.
2. Check: a dry run sends the stage to the helper, which validates it and
   answers with the plan, the `vtllibrary@` and `vtltape@` units it would
   restart. Nothing changes yet.
3. Apply: the helper applies the stage as checked. An edit after the check
   needs a new check.

mhvtl-control itself cannot write `/etc/mhvtl` or restart units. The helper,
`mhvtl-control-apply`, does that: `mhvtl-control-apply.socket` starts one
instance per request, as root, and the helper accepts only root processes of
`mhvtl-control.service`. It logs each change to the journal and to
`/var/lib/mhvtl-control-apply/audit.jsonl`.

### Turn writes on

Writes are off by default. To turn them on:

1. Set `MHVTL_CONTROL_API_TOKEN` in `/etc/mhvtl-control/mhvtl-control.env` and
   restart mhvtl-control. Writes need a token, on loopback too.
2. If mhvtl-control listens on a non-loopback address, give it `--tls-cert`
   and `--tls-key`. Writes are refused there without TLS, `--insecure` or not.
3. Enable the helper's socket and its boot recovery:

   ```sh
   sudo systemctl enable --now mhvtl-control-apply.socket
   sudo systemctl enable mhvtl-control-apply-recover.service
   ```

`GET /api/v1/config/capabilities` reports in `writes` whether writes are
accepted. The first condition that holds wins:

| `writes`         | Condition |
|------------------|-----------|
| `helper_absent`  | No helper listens on `/run/mhvtl-control-apply.sock`: the socket unit is not running. |
| `tls_required`   | mhvtl-control listens on a non-loopback address without `--tls-cert` and `--tls-key`. |
| `token_required` | No API token is set. |
| `helper_blocked` | The helper refuses every change until you act: `/etc/mhvtl/mhvtl-control.env`, the 0.2.0 options file, still exists (`helper` is `legacy_env_blocks`; merge its settings into `/etc/mhvtl-control/mhvtl-control.env` and remove it), or an interrupted apply left an intent it cannot read (`intent_unreadable`, below). |
| `ok`             | Writes are accepted, and the dashboard offers edits. |

`helper` is `in_progress` while an apply runs and `incomplete_apply` after one
died; neither stops writes. It is `unreachable` when the socket exists but the
helper gave no usable answer; `writes` can still say `ok`, but the write routes
then answer `502 helper_unreachable`.

### What an apply does to running libraries

The check lists the units an apply restarts (`plan.units`) and the libraries
that go offline (`plan.offline_libraries`). For each, the helper takes the
library offline, reads where every cartridge is, stops the library's units,
writes the files, and starts the units again. Each library stays offline until
every restarted unit is active, then comes back online. Hosts cannot use an
affected library during the apply, so let its backup jobs finish first.

A check that finds a cartridge in a drive the apply would stop answers
`drive_loaded`, with a force token valid for 120 seconds. Unload the drive and
check again, or apply with that `force_token`: the helper then puts each
cartridge back in the slot or MAP slot it came from and restarts that drive's
`vtltape@` too. A standalone drive is stopped and its cartridge unloaded. The token
is bound to the change and to the cartridge positions, and works once.

The helper also refuses an apply while mhvtl-control is moving cartridges or
writing media (`busy`), while a media-home move journal under
`/var/lib/mhvtl-move-home` is planned or unfinished, and when the apply's
worst-case time, including a rollback, would exceed 1700 seconds (`budget`). If a step fails after a unit was stopped, it rolls back: it puts
the old files back and restarts the units that were running.

### Interrupted applies

The helper keeps its state in `/var/lib/mhvtl-control-apply`: `intent.json`,
the record of an apply under way; `rollback/`, the files each apply replaced,
for the last 50 applies; and `audit.jsonl`, rotated at 16 MiB.
`mhvtl-control.service` cannot read it.

If an apply dies, for instance with the host, `intent.json` stays behind:

- At boot, `mhvtl-control-apply-recover.service` puts the old files back
  before mhVTL starts. The drop-ins
  `vtllibrary@.service.d/50-mhvtl-control-apply-recover.conf` and
  `vtltape@.service.d/50-mhvtl-control-apply-recover.conf` order mhVTL's
  instances after it. It acts only on an apply from an earlier boot, and only
  while no `vtllibrary@` or `vtltape@` instance is active.
- Otherwise, the next check or apply recovers first, does nothing else, and
  answers `recovered`; check again. A file changed since the apply is left
  alone and listed in `conflicts` with its `current_sha256`; for
  `fabrics.conf` that is the opaque version the iSCSI routes answer (see
  below), not its SHA-256, and it is left out when the file cannot be read
  or another request to the helper is in progress.
- If `intent.json` cannot be read, `helper` is `intent_unreadable` and the
  helper refuses every change. Boot recovery fails too, and mhVTL may already be
  running on the partly written files: stop `mhvtl.target`, restore the files
  from `rollback/` by hand, then remove `intent.json`.

### Turn writes off

First check that `helper` in `GET /api/v1/config/capabilities` is neither
`incomplete_apply` nor `intent_unreadable`: with both units off, nothing
recovers an interrupted apply.

```sh
sudo systemctl disable --now mhvtl-control-apply.socket
sudo systemctl disable mhvtl-control-apply-recover.service
```

Stopping the socket removes `/run/mhvtl-control-apply.sock`; `writes` then
reports `helper_absent` and the Configuration view is read-only again.
Removing the Debian package keeps `/var/lib/mhvtl-control-apply`; purging it
deletes it. Removing the RPM package keeps it and its contents; delete it by
hand if you don't need the audit log or the rollback copies.

### Routes

All under `/api/v1`, with the API token when one is set (writes always need
one):

- Read and check, never write: `GET /config`, `GET /config/capabilities`,
  `GET /config/personalities`, `GET /config/libraries`,
  `GET /config/libraries/{id}`, `GET /config/libraries/{id}/drives`,
  `GET /config/libraries/{id}/slots`, `POST /config/validate`.
- Stage an edit (`stage` in the body names the stage; empty starts one):
  `POST /config/libraries`, `PATCH` and `DELETE /config/libraries/{id}`,
  `POST /config/libraries/{id}/drives`, `PATCH` and
  `DELETE /config/libraries/{id}/drives/{drive}`,
  `POST /config/libraries/{id}/slots`, `PATCH` and
  `DELETE /config/libraries/{id}/slots/{n}`, `PATCH /config/system`.
- `POST /config/apply`: `{"stage": "...", "dry_run": true}` checks; without
  `dry_run` it applies, with `force_token` after a `drive_loaded` check.
- `GET /config/stages/{id}` shows a stage and its last apply;
  `DELETE /config/stages/{id}` discards it. Its `dispositions` say where
  cartridges leaving a library go; `held_dispositions` are kept for a
  library the stage deletes and count again if the stage creates it anew.
- `PUT /config/stages/{id}/dispositions/{library}/{barcode}` with
  `{"to": "slot", "slot": N}`, `{"to": "export"}` or `{"to": "shelf"}` sets
  where that cartridge goes; `DELETE` on the same path removes the
  disposition.

## Monitoring

mhvtl-control serves three endpoints for monitoring:

- `GET /metrics`: library, media, home filesystem and drive metrics in the
  [Prometheus text format](https://prometheus.io/docs/instrumenting/exposition_formats/),
  plus mhvtl-control's own request counters. A collection is reused for 10
  seconds, so several scrapers don't each query the changers and drives.
  A scrape never waits behind a cartridge move: a changer busy with one
  reports `mhvtl_library_busy 1` and its last known state, and while a
  collection is still running the previous one is served, its age in
  `mhvtl_control_metrics_age_seconds`.
- `GET /readyz`: `200` when `device.conf` parses, every library's changer
  answers (or is busy with a move), every attached raw-disk cartridge has
  a readable superblock, and no running library holds a file-backed cartridge
  whose media is missing or incomplete; `503` otherwise. It reads the same cached collection,
  so probes add no SCSI or disk I/O of their own. The JSON body lists each
  check and why it failed. The message queue is not checked.
- `GET /healthz`: `200` while mhvtl-control is running, without checking
  mhVTL.

`/metrics` and `/readyz` need the API token when one is set, because they name
libraries, media homes and barcodes; `/healthz` never does. A scrape job:

```yaml
scrape_configs:
  - job_name: mhvtl-control
    authorization:
      credentials_file: /etc/prometheus/mhvtl-control.token
    static_configs:
      - targets: ["vtl.example.com:8080"]
```

Media metrics are labelled by home directory, since libraries can share one;
`mhvtl_library_info` maps each library to its home.

`mhvtl_media_missing_cartridges{library,reason}` counts the cartridges a
running library holds whose media is missing or incomplete; a library holds
what its changer reports. The media list marks each such cartridge with
`missing` and `missing_why`. When the changer can't be read, the list goes by
the file the library loads at its next start (`library_contents.<id>`, or its
`.persist`), and the metric and `/readyz` skip that library. The reasons:

- `directory_absent`: nothing at `<home>/<barcode>`. A drive cannot load it,
  and if `library_contents.<id>` lists the barcode in a slot, `make_vtl_media`
  creates it **blank** when the library next starts, so the backup
  application finds an empty tape where its catalog expects data. Restore the
  directory before restarting the library.
- `file_absent`: the directory lacks `data.0`, or the `indx` or `meta` file
  of a partition it has. Without `data.0`, `indx.0` or `meta.0` a drive
  cannot load it; with a later partition's file gone it loads, but that
  partition can't be read.
- `disk_absent`: a raw-disk cartridge whose disk is not attached, normal for
  a removable bay.
- `superblock_unreadable`: a raw-disk cartridge whose disk has no readable
  MVTL superblock.

The first two fail `/readyz` (check `cartridges:<id>`). The raw-disk reasons
don't fail that check: a detached disk is normal, and an unreadable
superblock already fails the home's `media:<home>` check. Drive statistics come from
LOG SENSE and never read the TapeAlert page, which would clear the flags for
the backup application. Example alert rules are in
`dist/prometheus/mhvtl-control.rules.yml`.

## Service status

`GET /api/v1/service` reports mhVTL's units and backend, read-only:

- `target` and `support`: `mhvtl.target` and the units besides the
  instances that are part of it (`mhvtl-load-modules`, `mhvtl-tcmu-handler`,
  `mhvtl-media`, `mhvtl-bay-monitor`), each with its load, active and sub
  state, result, main PID and uptime. A unit that is not installed shows
  `load_state: not-found`.
- `libraries`: each library of `device.conf` with its `vtllibrary@` unit,
  its drives' `vtltape@` units, `persist` (`PERSIST` in `device.conf`) and
  `ch_exposed` (whether starting it may leak drive references, see
  [The kernel ch driver](#the-kernel-ch-driver)); `standalone_drives` the
  drives of no library.
- `backend`: `MHVTL_BACKEND` from `mhvtl.conf` (`configured`, `mhvtl` when
  unset), whether `mhvtl.ko` is loaded and its reference count, and whether
  `target_core_user` is loaded. Both modules may be loaded after a backend
  change without a reboot.
- `queue.exists`: whether mhVTL's message queue exists.

mhvtl-control's own unit can't reach systemd, so it asks the apply helper
for the unit states (the helper's `units` request, which takes no lock and
isn't audited). Without the helper, `manager` is `unavailable` and the
units are left out; the rest is still reported. An answer is reused for 2
seconds, and a helper that doesn't answer within 6 seconds is reported in
`errors`. The dashboard shows it as the Service table of the System panel.

### Service actions

With writes turned on (see [the configuration editor](#configuration-editor)),
the same apply helper starts, stops and restarts mhVTL:

- `POST /api/v1/service/libraries/{id}/{action}` acts on one library's
  `vtllibrary@` and `vtltape@` units;
- `POST /api/v1/service/{action}` acts on `mhvtl.target`, every library
  and the support units.

`{action}` is `restart`, `stop` or `start`. The body is
`{"dry_run": true}` for the plan, then `{"units": [...]}` with the units the
plan listed, plus `force_token` after a `drive_loaded` plan; the units must
not have changed in between (`409 unit`). The answer has the fields of
`POST /config/apply`, plus `action` and `library` or `target`.

- A library being stopped first has its placement saved: with `PERSIST` off
  it is written to `library_contents.<id>` before the stop, so the library
  starts again with the cartridges where they are now.
- A cartridge in a drive the action stops answers `409 drive_loaded` with a
  force token, valid 120 seconds; the action then puts it back in its slot.
- `start` of a running library, or of the target while a running library
  has drives down, is refused with `409 use_restart`: restart the library,
  since a drive started alone stays out of its library until the library
  starts.
- An action that, with its rollback, may not fit the helper's 30-minute
  `RuntimeMaxSec=` is refused with `422 budget` (act on the libraries one at
  a time), and a placement the helper cannot save with `422 placement`.
- A failed action is rolled back (`500 rolled_back`, with `failed_unit`, and
  `journal_tail` when that unit is a `vtllibrary@`, `vtltape@` or
  `mhvtl-media.service`); one interrupted by a crash is recovered by the next
  request (`409 recovered`). No journal lines are answered for
  `mhvtl.target`, whose start pulls in `mhvtl-fabrics.service`, or for the
  other support units: see `journalctl -u <unit>`.
- A stopped library or target stays down until started, and starts again at
  boot. A stop interrupted by a crash is undone by its recovery, which starts
  the units it had stopped again: the library ends up running, so retry the
  stop.
- A target restart brings back what ran plus what `mhvtl.target` wants
  (every `device.conf` instance under the generator, else the enabled ones),
  each drive with its library; a library with nothing running or wanted
  stays down.

While an action runs, the daemon holds the affected libraries: cartridge
moves and other queue commands for them wait for it to end. An action
waits at most a minute for a library a move or queue command holds, then
answers `503 busy`. The dashboard
offers the actions on the Service table's target and library rows.

## Cartridge attributes

`GET /api/v1/libraries/{id}/media/{barcode}/attributes` reports a
cartridge's MAM (Medium Auxiliary Memory) attributes, read-only from its
`mam` and `mhvtl_data` files, or from the MAM region of a raw-disk
cartridge:

```json
{
  "barcode": "E01001L8", "backend": "file",
  "tape_format_version": 3, "mam_format_version": 4,
  "attributes": [
    {"id": "0x0801", "name": "Application name", "group": "host", "format": "ascii",
     "read_only": false, "editable": true, "length": 32, "value": "Bareos", "raw": "426172656f732020..."},
    {"id": "0x0408", "name": "Medium type", "group": "medium", "format": "binary",
     "read_only": false, "editable": false, "length": 1, "value": "data", "raw": "00"}
  ],
  "loaded_in": {"library": 10, "position": 1, "drive": 11},
  "note": "Values as of the cartridge's last MAM write: ..."
}
```

- `group` is the attribute's range: `device`, `medium`, `host`,
  `device_vendor`, `medium_vendor`, `host_vendor`, or `mhvtl` for mhVTL's
  private records (`mhvtl_data`).
- `value` is decoded: numbers in decimal, strings without their padding,
  the medium type by name, volume coherency information summarized, other
  binary values in hex. `raw` is the stored value in hex. The AES-GCM key
  salt is left out.
- `loaded_in` names the drive the cartridge is in, from the live changer
  state of every library sharing its media home; `live_error` says why
  that is unknown.
- The values are those of the last MAM write. vtltape rewrites the files after
  every WRITE ATTRIBUTE and when it unloads the cartridge. While the cartridge
  is loaded, its counters may be ahead of the files.
- `error` says why the attributes are incomplete. The answer is `404` when
  the library has no such cartridge.

`PATCH` on the same path writes attributes with WRITE ATTRIBUTE through
the drive the cartridge is loaded in, then answers like `GET`:

```json
{"attributes": {"0x0801": "Bareos", "0x0808": "Full"}}
```

- Only the ASCII and TEXT host attributes an application may write can be
  set: `0x0800` application vendor, `0x0801` application name, `0x0802`
  application version, `0x0803` user medium text label, `0x0804` date and
  time last written, `0x0806` barcode, `0x0807` owning host textual name,
  `0x0808` media pool, `0x080b` application format version. Any other id,
  including the binary ones (text localization, volume coherency, volume
  lock, medium type) and vendor ids, is refused with `400`.
- A value longer than its field or ASCII outside `0x20`-`0x7E` is refused
  with `400`. TEXT follows the cartridge's text localization identifier
  (`0x0805`): printable ASCII unless it is `81h` (UTF-8), then UTF-8 without
  NUL. Values are sent
  padded to the full field width (ASCII with spaces, TEXT with NULs), as
  mhVTL copies only the bytes sent: a shorter value replaces a longer one
  whole. An empty string clears the attribute.
- The cartridge is identified by its medium serial number (`0x0401`), which
  no host can write, not by the barcode attribute, and by its MAM load count
  (`0x0003`), which mhVTL bumps and saves on every load. Both are read from
  the drive in one command before the write and must match the cartridge's
  MAM file. A different or missing value (a backup application swapped the
  cartridge, or reloaded it since), or UNIT ATTENTION on that read or on the
  write (a cartridge was just loaded, or the drive had another one pending,
  such as after a restart), answers `409 conflict` and nothing is written;
  send the edit again. Each pending UNIT ATTENTION costs one such answer.
- A cartridge whose MAM cannot be read whole answers `503 media_unavailable`
  with the reason (such as a raw disk that is not attached, or a truncated
  `mam` file); one whose MAM has no serial number or load count answers `500
  media_error`.
- Both are read again after the write. If either changed, the answer is `500
  write_unverified`: the cartridge was reloaded or swapped, and the
  attributes may have gone to another cartridge. mhVTL offers no way to make
  the check and the write atomic (one pending UNIT ATTENTION per drive,
  shared by all initiators; the library's unload ignores PREVENT). A swap
  whose UNIT ATTENTION is still pending fails the write, so nothing is
  written; one that another initiator acknowledged first, including a swap
  and swap back, is reported afterwards. Only a cartridge with the same
  serial number and load count as the one expected, such as a cartridge
  directory copied by hand, can pass unnoticed.
- Like any command mhVTL does not exempt, the edit reports and so clears a
  pending UNIT ATTENTION for every initiator, including the one a backup
  application would see after its own load.
- A cartridge that is not loaded in a drive answers `409 not_loaded`: mount it
  first. mhVTL has no way to change these attributes on a cartridge outside a
  drive.
- A drive another initiator holds a reservation on answers `409 conflict`, a
  drive that refuses the command `422 scsi_error` with the sense, and an
  unreachable drive or changer `503`.

The dashboard's Attributes button on each media row shows them; while the
cartridge is in a drive the application attributes can be edited there.

## Transport map

`GET /api/v1/transports` reports how mhVTL's devices are exported, read-only
from the LIO configuration in configfs (`/sys/kernel/config/target`):

- `backstores`: the TCMU user backstores (`core/user_*/<name>`), each with
  `enabled`, `dev_config` and `unit_serial`. mhVTL's TCMU handler names them
  `lib<id>` and `tape<id>` with `dev_config` `mhvtl/<id>`; `minor` is that
  id and `device` the library or drive of `device.conf` it names.
- `fabrics`: `loopback` (the devices on this host, transport `local`),
  `iscsi`, `qla2xxx`, `qla2xxx_npiv`, `efct`, `efct_npiv` and `fc` (FCoE)
  (transport `fc`) and `usb_gadget` (`usb`), the ones present. Any other
  fabric module's directory (`srpt`, `vhost`, ...) is listed with transport
  `other`, with its portal groups named `tpgt_<N>` as targetcli creates them
  (a group named otherwise is not read). Each target lists its portal groups with `enabled`, `portals`,
  `luns` (the backstore each links to), `acls` (each initiator's mapped LUNs
  and, for iSCSI, its session from the ACL's `info`; `session_reported` is
  false on the other fabrics, which have no `info`, and the dashboard shows
  their session as "not reported" rather than "none") and `dynamic_sessions`
  (initiators logged in without an ACL). A LUN or mapped LUN not linked yet
  has no backstore or `tpg_lun`. A LUN, mapped LUN, ACL, portal group,
  target or backstore removed while it is read (an apply in progress) is
  left out. A LUN numbered above 2^53-1 (the kernel takes any u64; JSON
  readers hold numbers exactly only up to that) is not in `luns` but in
  `hidden_luns`, by entry name with its backstore, with a warning; a mapped
  LUN linked to one is left out.
- `active_transports`: `local` while `mhvtl.ko` is loaded, then each
  transport with an enabled portal group that has a LUN linked to a
  backstore. `GET /api/v1/system` reports the same list.
- `warnings`: the files that could not be read; what they hold is left out.

Without configfs or LIO the answer is empty (`"configfs": false`). The
dashboard shows it as the Transport Map panel.

### Export a library over iSCSI

mhVTL's [`mhvtl-fabrics`](https://github.com/markh794/mhvtl/blob/master/man/mhvtl-fabrics.1.in)
exports libraries to remote initiators as described in `/etc/mhvtl/fabrics.conf`
([`fabrics.conf(5)`](https://github.com/markh794/mhvtl/blob/master/man/fabrics.conf.5.in)),
with mhVTL's TCMU backend (`MHVTL_BACKEND=tcmu`, package `mhvtl-tcmu`).
mhvtl-control edits that file and has `mhvtl-fabrics.service` apply it; it
never writes configfs itself. These are writes, so they need what the
configuration editor needs (see [Turn writes on](#turn-writes-on)).

mhvtl-control reads `fabrics.conf` with the rules of mhVTL's RFC 7143
changes (fully validated iSCSI names, an `iqn.` Base name, per-initiator
CHAP lines, secrets of at least 12 octets, no secret used in both
directions). mhVTL versions without them accept files these rules refuse,
which the API then lists as problems, and refuse `Initiator CHAP` lines;
the API never writes those lines itself.

- `GET /api/v1/transports/iscsi/config`: the file as parsed: the portals, the
  base name, and per exported library its initiators, target name and
  derived IQN (`wwn`), whether CHAP and mutual CHAP are set, the
  `device.conf` device, and `demo_mode`: true when the record has
  `Demo mode: yes`, where any initiator can discover and log in to the
  target, listed or not (CHAP still applies when set; mhVTL's man page
  warns against it in production). Unlisted initiators use the record's
  CHAP and mutual CHAP, so a demo mode record whose initiators have CHAP
  of their own needs the record's CHAP too (a problem otherwise), and the
  record's secrets count for the rule against one secret in both
  directions (mhVTL #393). mhvtl-control reads it but never sets
  it, and keeps the line on every edit. `initiator_chap` lists the
  initiators with `Initiator CHAP` lines of their own, which replace the
  record's CHAP and mutual CHAP for them (left out when there are none;
  such lines are edited by hand). Secrets are never returned, and without
  `-api-token`, when any local user can read the route, neither are the
  CHAP names (`chap_name`, `mutual_chap_name`), nor a quoted field name in
  a problem's message that mentions CHAP or a secret (a CHAP name run into
  the field name would show there). `problems` lists what
  `mhvtl-fabrics` would refuse, each with a `kind`: `parse`, a line it would
  not read, which blocks every change until fixed by hand; or `plan`, a
  target it reads but would not export against `device.conf` (`target` is
  its ID), which an unbind of that target can fix. With more than one such
  target, each can be unbound in turn: an unbind is refused for a problem
  it adds, and while others remain the helper writes the file without
  reloading `mhvtl-fabrics.service` (its apply would fail on them),
  answering the action `not_applied`; the unbind that removes the last one
  reloads it, or starts it if it had failed on them. While a target is
  broken every other change is refused (422 `invalid`), an unbind of a
  healthy target included: written but not applied, it would leave that
  target exported. The message names the broken targets to unbind first.
  A problem that names no target (a `device.conf` limit) no unbind
  removes: fix `device.conf`.
- `PATCH /api/v1/transports/iscsi` `{"portals": [...], "base_name": "..."}`:
  the settings every target shares. `[]` removes every portal (targets then
  listen on `0.0.0.0:3260`), `""` removes the base name.
- `POST /api/v1/transports/iscsi/bind` `{"library": 10, "initiators": [...],
  "chap": {"name": "...", "secret": "..."}}`: export a library (or a
  standalone drive) to the initiators listed, or change its record. Also
  `target_name`, `mutual_chap`, `clear_chap` and `clear_mutual_chap`. A
  field left out stays as it is, CHAP included. `chap` and `mutual_chap`
  set the record's credentials, used by the initiators without lines of
  their own; an initiator's own lines stay, and go when the initiator is
  removed from `initiators`. `clear_chap` turns CHAP off for the target,
  removing every initiator's own lines too (LIO authenticates all
  initiators of a target or none), and `clear_mutual_chap` likewise
  removes every mutual CHAP line. Secrets must have 12 to 255 octets (RFC
  7143 section 9.2.1 asks for 96 random bits); generate one with
  `openssl rand -base64 12` (16 characters, the most the Windows
  initiator accepts).
- `POST /api/v1/transports/iscsi/unbind` `{"library": 10}`: stop exporting it.

Each takes `"dry_run": true` to see the change first: the diff of
`fabrics.conf`, with secrets shown as `********` (a value the client sets
and reads in clear, such as a CHAP name or an initiator, is shown as it is
even if it contains a stored secret, so the diff does not answer guesses)
and the text of every comment, whole-line or trailing, shown as
`# (comment not shown)`, as a comment may quote an old secret; what the apply would
do, and `sha256`, the version of the file the change was made against (`""`
when there is none). The version is opaque: an HMAC of the file under a
key the daemon makes when it starts, not the file's SHA-256, which would
let a client test guesses at the CHAP secrets in it. It changes when the
file changes, after every request mhvtl-control sends the helper that
reached it, whatever its answer and whatever the route (a preview or apply
of these routes, a stage's check or apply, a service action: any of them
may first recover an interrupted apply, which can put `fabrics.conf`
back; only the unit state queries are left out), even one that leaves the
file byte-identical, so the version never tells whether a CHAP secret sent
was the stored one (a request refused with `helper_absent`, or whose
connection to the helper failed, leaves it), and when mhvtl-control
restarts; an apply
sent with a version from before any of these gets 409, and a new preview
gives the current one. While such a request is in progress (an apply of
`fabrics.conf` writes the file and then reloads `mhvtl-fabrics`, which can
take minutes), `GET .../config` answers no `sha256`, and every preview
and apply gets 409 with `error.code` `apply_in_progress`, whatever it
sends; applies are never queued. A helper that hangs keeps it so for up
to 32 minutes (its 30-minute `RuntimeMaxSec=` and stop time, and a margin),
after which mhvtl-control stops waiting for it. From an apply's read of `fabrics.conf`
to its answer, a stage check or apply and a service action or dry run get
409 `apply_in_progress` too, without reaching the helper. A preview during which another such
request started or finished gets 409 `apply_in_progress` too, with no
version and no diff: preview again; an apply gets 409 with `"result": "unknown"` and `error.code`
`conflict`, without the helper's answer: it may have been made. Read
`GET .../config` again, or preview again, once it has finished.
`GET /api/v1/transports/iscsi/config` answers it too, but only with
`-api-token`. An answer from the helper (a preview's or an apply's)
holds the version of the file as read again after that answer: an apply's
is the one the next change takes as `base_sha256`. It is left out when
another request to the helper started or finished in between. A bind's
apply also answers the target as configfs shows it afterwards. To apply exactly what was
previewed, send the same body with `"dry_run": false` and
`"base_sha256"` set to the preview's `sha256`: if `fabrics.conf` changed in
between, the answer is 409 with `error.code` `conflict` and
`current_sha256`, the version of the file now (left out when the daemon
cannot read the file at that point; read `GET .../config` again), and
nothing is written. A change that leaves the file as
it is answers `"result": "unchanged"`, except a bind that sends a CHAP or
mutual CHAP secret: it always goes to the helper, and its diff shows the
secret line removed and added, so the answer is the same whether or not the
secret sent is the one stored. `fabrics.conf(5)` forbids a CHAP secret
that is a mutual CHAP secret; so that this never compares a secret sent
with the other one of the same record, a bind that sets one of the two on
a target where the other is set must send both (`chap` and
`mutual_chap`), or `clear_mutual_chap`, and is otherwise refused (422)
whatever the values. That covers only the record's own pair. The rule
also holds across records and initiators, the initiators of the same
record included, so a bind is refused (422, "a CHAP secret is already used
for the other direction") when the secret it sends is a secret of the
other direction stored elsewhere: that refusal answers one equality guess
against a stored secret per request. It does not say where the secret is
stored, and the daemon logs each such refusal to the journal: the client's
address, the library, which secrets the request sent and whether it was a
dry run, never a secret or where the other one is stored. A bind that
sends no secret can still make a stored CHAP secret one of the other
direction: an initiator added without CHAP of its own uses the record's,
which an earlier bind may have set without it being compared. It is
refused (422, field `initiators`, "a CHAP secret of this record would
then also be used for the other direction"), which also answers one
equality guess, against that record secret set earlier; it names no
target and is logged the same way. A bind with `"initiators": []` is
refused: a record without an initiator exports nothing unless it has
`Demo mode: yes`, which the API does not set (it only reads it, as
`demo_mode`, and keeps the line on every edit); use unbind.

The helper writes `fabrics.conf` mode 0600 (it may hold CHAP secrets), keeps
the previous copy for rollback (only the latest: a successful apply removes
older copies of `fabrics.conf`, which may hold secrets since rotated), and
records the change in its audit log with secrets masked. A secret rotated
out by a change therefore stays in that kept copy (root, mode 0600, under
`/var/lib/mhvtl-control-apply/rollback/`) until the next successful iSCSI
change. Then:

- with `mhvtl-fabrics.service` active, it runs `systemctl reload`, which runs
  `mhvtl-fabrics apply`: targets, LUNs and ACLs follow the file, and sessions
  to the targets the change leaves alone stay up. mhVTL's unit has no reload
  of its own yet, so the package installs the drop-in
  `mhvtl-fabrics.service.d/50-mhvtl-control-reload.conf` that adds it. A
  restart would remove every target first and is never used;
- on the first export, when the unit did not start because the file did not
  exist, it starts the unit;
- while `mhvtl.target` is stopped, it only writes the file, applied when
  mhVTL starts;
- while the file keeps targets that would not plan, which it had before
  the change, it only writes the file (`not_applied`); the change must
  remove at least one of them, or it is refused.

Before it writes anything, for a dry run too, the helper checks the new
file against `device.conf` as `mhvtl-fabrics` plans it (each target names a
library or standalone drive, names are unique, drive slots give distinct
LUNs) and refuses with `invalid` if it has a problem the current file does
not have, or if `device.conf` is missing or unreadable. It also refuses with `invalid` a file that names a
target already in configfs that `mhvtl-fabrics` does not own (not listed in
`/run/mhvtl/fabrics.state`), such as one made with targetcli:
`mhvtl-fabrics apply` would take it over, remove the ACLs and LUNs the
record does not list, and delete it on unbind. Every reload the helper runs
on a file it did not just check (the file a rollback or a crash recovery
put back, or the one a retry finds) gets the same check first: when that
file names such a target the helper does not reload, and answers
`fabrics_recovery_required` naming it; remove that target, or change
`fabrics.conf` by hand, and the next iSCSI change retries. The other way round, a
configuration apply that changes `device.conf` so that a target of
`fabrics.conf` would no longer plan (its library deleted, two of its drives
given the same Slot) is refused with `invalid`, naming the target: stop
exporting it first. So is one that makes `fabrics.conf` name a target it
did not name before (a derived name ends in `.lib<ID>` or `.tape<ID>` after
the device kind) which exists in configfs and `mhvtl-fabrics` does not own.
These `device.conf` checks apply only while iSCSI export is in use
(`MHVTL_BACKEND=tcmu` and `mhvtl-fabrics.service` installed): otherwise
nothing applies `fabrics.conf`. When the helper cannot tell what
`MHVTL_BACKEND` systemd passes (an `mhvtl.conf` with a backslash, a
non-ASCII byte or a line over 4096 bytes, even in a comment), the
ownership checks here and below still run, but a target left without a
plan is not refused. A configuration apply that sets `MHVTL_BACKEND=tcmu` has every target `fabrics.conf` plans checked for
ownership, as `device.conf` may have changed unchecked meanwhile; so does
any change of `mhvtl.conf` from a backend other than `tcmu` after which the
helper cannot tell the backend. A
restart of `mhvtl.target` through `POST /api/v1/service/{action}`, and a start of it while
`mhvtl-fabrics.service` is not active, start that unit, so they are refused
with `invalid`, naming the target, when `fabrics.conf` plans one that
exists in configfs and `mhvtl-fabrics` does not own. A `fabrics.conf` with
problems, which `mhvtl-fabrics` should refuse, is checked all the same, for
every name its target records could get (each `Target name`, and each
`Base name` with `.lib<ID>` and `.tape<ID>`), here and for the
configuration apply that sets `MHVTL_BACKEND=tcmu`; when a target record's
name cannot be told at all (no `Target name`, and no `Base name` or no ID
that parses), they are refused with `invalid`, and starting or restarting
`mhvtl.target` through the helper stays blocked until `fabrics.conf` is
fixed. Every name is checked the same way, here, for an iSCSI bind and for a
`device.conf` edit, when `mhvtl-fabrics` may read `device.conf`
differently from the helper: a `device.conf` with problems, or with a line
longer than 1023 bytes (which `mhvtl-fabrics` reads as two lines) or
holding a NUL byte. A rollback or crash
recovery of a target restart or stop that would start `mhvtl.target` again
is checked the same way: it then leaves `mhvtl.target` (and the bay
monitor) stopped, completes, and answers `500 fabrics_recovery_required`
naming the target (a rollback keeps `"result": "rolled_back"` and its
details, the cause's code in the message); remove that target or unbind it, then start
`mhvtl.target`. A start
of `mhvtl-fabrics.service` outside the helper (at boot, or by hand) is not
checked at all. The ownership checks look at configfs when
the helper checks, not when `mhvtl-fabrics` applies: a target someone
creates with targetcli in between is still taken over.

If the reload fails, the previous file is put back and the unit reloaded
with it, unless that file has targets `mhvtl-fabrics` would not export:
it is then left not applied, as `not_applied` leaves it, and the change
that leaves none applies it. A rollback, a retry or a crash recovery never
reloads such a file, which would fail and refuse every iSCSI change after
it, the unbind that fixes it included. Left so after a failed reload,
configfs may still hold part of the failed change until the next change
that leaves no such targets applies the file. If a first start fails, the new file is removed and the unit is
left failed, its targets removed by its `ExecStopPost`; the next export
starts it again. Either way the answer is `rolled_back` with
`failed_unit` `mhvtl-fabrics.service`. Fabrics failures return no log
text: no answer of an iSCSI route, of a retry or of a crash recovery
quotes the unit's journal, systemctl's output or the state file, which may
quote `fabrics.conf`, its CHAP secrets and the names a client chose. The
message says which systemctl verb failed and how it ended (its exit status),
and ends with "see journalctl -u mhvtl-fabrics.service and the mhvtl-control
audit log": the journal has the unit's output, and
`/var/lib/mhvtl-control-apply/audit.jsonl` (root only; no route serves it)
has, in each record's `detail`, systemctl's output, the journal lines and
the state file as the helper read them, with CHAP secrets masked. Of the
targets a state file lists, an answer names only those a client knows (a
target name or derived name of the file, or another clear value of it) and
counts the others. When the reload of the restored file fails too,
configfs may not match `fabrics.conf`: the answer is
`fabrics_recovery_required`; check `journalctl -u mhvtl-fabrics` and fix
the cause. The helper records this, and the next iSCSI change retries the
reload first (a stop, if the rollback removed a file the change had
created and there is still none) and is refused while it fails; other
requests go ahead. A dry run does not retry: it says what the apply's
retry will do (and is refused when the retry would be), and answers the
action the apply runs after it, a start after the retry's stop.
The record is cleared when that retry succeeds or finds the unit stopped,
and ignored after a reboot (mhVTL then applies the file afresh); a reload
or stop by hand does not clear it, the next iSCSI change does.
When the unit is left failed and its state file `/run/mhvtl/fabrics.state`
still lists targets (its `ExecStopPost=mhvtl-fabrics remove` failed too) or
cannot be read, the answer is also `fabrics_recovery_required`: targets from
the failed run are still exported until `systemctl restart mhvtl-fabrics`
(its apply removes the targets it owns that the file no longer names) or
`mhvtl-fabrics remove`. The helper does not keep that apply's intent: the
state file holds what to remove. The
helper refuses, changing nothing, when `MHVTL_BACKEND` is not `tcmu`
(`mhvtl-fabrics` would do nothing), when `mhvtl-fabrics.service` is
missing, has no reload, has failed with `fabrics.conf` in place (check
`journalctl -u mhvtl-fabrics`, fix the cause, then
`systemctl restart mhvtl-fabrics`) or was stopped while mhVTL runs (check
the journal, then `systemctl start mhvtl-fabrics`; a stopped unit whose
file has targets that do not plan is started by the change that removes
them, as a failed one is), both
`fabrics_recovery_required`, and when `base_sha256` is not the file's
(409). `MHVTL_BACKEND` is read from `mhvtl.conf` as systemd's
`EnvironmentFile=` passes it to the unit: quotes and trailing blanks go, but
text after an unquoted value stays, so `MHVTL_BACKEND=tcmu # TCMU` passes
`tcmu # TCMU` and is refused; write `MHVTL_BACKEND=tcmu` alone on its line.
A `mhvtl.conf` with a backslash, a byte other than printable ASCII and tab,
or a line over 4096 bytes is refused too: the helper checks only what every
supported systemd reads the same way.

An initiator name is not a credential: any host can claim one. Without CHAP
a listed initiator can read and write every tape, so use CHAP unless the
portals are on a trusted storage network (`fabrics.conf(5)`, SECURITY).

The map names the initiators allowed in, the sessions logged in and the
addresses they connect from. Without `-api-token` any local user can read it
(and every other `/api/v1` route), so set a token on a host other users log
in to.

## The kernel ch driver

Linux's `ch` driver (`/dev/sch*`) leaks references. Each time it attaches to a
changer, which happens whenever mhVTL starts a library with `ch` loaded, it
takes a reference to every drive the changer reports and never releases it.
A drive mhVTL later removes (on the kernel-module backend, `vtltape` removes
its device at exit) then stays allocated until a reboot:

- `mhvtl.ko` can't be unloaded (`rmmod`: in use);
- `target_core_pscsi` refuses a new device at that address.

Linux 7.3-rc7 fixes it
([27c0f718d3b3](https://git.kernel.org/torvalds/c/27c0f718d3b3)). Older
kernels may carry a backport, which mhvtl-control can't tell from the version.
mhVTL's changers work through `/dev/sg*`, as PBS and Bareos use them, so the
simplest fix is not to load `ch`:

```sh
echo "blacklist ch" | sudo tee /etc/modprobe.d/mhvtl-no-ch.conf
sudo rmmod ch   # or reboot
```

`GET /api/v1/system` reports it in `kernel_ch`: whether `ch` is loaded
(`ch_loaded`), the libraries whose changer it is bound to (`changers`),
whether the kernel release is 7.3-rc7 or later (`kernel_fixed`), and
`mhvtl.ko`'s reference count next to the number of mhVTL devices. A count
with no device left (`leaked`) is what leaked references look like; an
application that still holds a `/dev/sg*` of a removed drive open shows the
same until it closes it. The dashboard's system panel shows a warning for
these, and a configuration check or apply that starts, stops or restarts a
library while `ch` is loaded warns about it. The TCMU backend never removes
a device, so none of this applies to it.

## Upgrade and roll back

Upgrade by installing the newer package. The .deb restarts mhvtl-control if it is
enabled; the RPM restarts it if it is running. An edited `/etc/mhvtl-control/mhvtl-control.env` is kept. If the
packaged default changed too, dpkg asks which to keep, and RPM keeps yours and
writes the new default next to it as `mhvtl-control.env.rpmnew`.

Upgrading from 0.2.0 moves an edited `/etc/mhvtl/mhvtl-control.env` to
`/etc/mhvtl-control/mhvtl-control.env` and restarts a running mhvtl-control on
it. The new packaged default is kept beside it as `mhvtl-control.env.dpkg-new`
or `mhvtl-control.env.rpmnew`. An unedited old file is simply replaced by the
new default.

mhvtl-control keeps no state of its own: libraries, media and configuration belong to
mhVTL. Rolling back is therefore just installing the older package. 0.3.1 and
earlier have no configuration helper: before rolling back to them, turn writes
off (see [Configuration editor](#turn-writes-off)) and check that `helper` in
`GET /api/v1/config/capabilities` is neither `incomplete_apply` nor
`intent_unreadable`. 0.2.0
reads its options from `/etc/mhvtl/mhvtl-control.env`, so before rolling back
to it, copy `/etc/mhvtl-control/mhvtl-control.env` there (mode 0600):

```sh
# Debian, Ubuntu
sudo apt install ./mhvtl-control_<old-version>_amd64.deb
# RHEL, Rocky, Alma
sudo dnf downgrade ./mhvtl-control-<old-version>.el9.x86_64.rpm
# openSUSE
sudo zypper install --oldpackage ./mhvtl-control-<old-version>.x86_64.rpm
```

`mhvtl-control --version`, and `version` in `GET /api/v1/system`, report the running
version.

## Build

```sh
make build        # bin/mhvtl-control and bin/mhvtl-control-apply, version from git describe
make test         # Go tests and the dashboard's JavaScript tests (Node 18+)
make install DESTDIR=/tmp/stage
```

Packaging is in `debian/` and `rpm/mhvtl-control.spec`. Releases are built by
`.github/workflows/release.yml` when a `v*` tag is pushed.

## License

Apache License 2.0; see [LICENSE](LICENSE).
