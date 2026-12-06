# mhvtl-control is built with the distribution's Go, links only the standard library,
# and is stripped (the Makefile's -s -w): there is no debug information to
# package.
%global debug_package %{nil}

Name:           mhvtl-control
Version:        0.7.0
Release:        1%{?dist}
Summary:        Management daemon and web dashboard for the mhVTL virtual tape library
License:        Apache-2.0
URL:            https://github.com/ciroiriarte/mhvtl-control
Source0:        %{url}/archive/v%{version}/%{name}-%{version}.tar.gz

BuildRequires:  make
BuildRequires:  systemd-rpm-macros
%if 0%{?suse_version}
BuildRequires:  go >= 1.22
%{?systemd_ordering}
%else
BuildRequires:  golang >= 1.22
%{?systemd_requires}
%endif
# mhvtl-utils provides mhvtl, and openSUSE's own package is called mhvtl.
Recommends:     mhvtl

%description
mhvtl-control is a REST API and web dashboard for mhVTL. It shows libraries, drives,
slots and the import/export station live from the SCSI medium changer; loads
and unloads cartridges and moves them between slots and drives; creates and
edits media; reports drive statistics and device nodes; and formats raw disks
as cartridges.

It is a single binary with the dashboard built in. It listens on 127.0.0.1 by
default and is not enabled on install.

%prep
%autosetup

%build
# No network and no writes outside the build tree: mhvtl-control uses only the Go
# standard library.
export GOCACHE=%{_builddir}/.gocache GOTOOLCHAIN=local GOPROXY=off
# PIE, as distributions expect; it links no libraries, only needs ld.so.
# LDFLAGS is passed explicitly: EL10's %%build exports the C linker's flags
# in LDFLAGS (-Wl,-z,relro ...), which the Makefile would hand to Go's linker.
make build GO=go VERSION=%{version} LDFLAGS="-s -w" GOBUILDFLAGS="-trimpath -buildvcs=false -buildmode=pie"

%check
export GOCACHE=%{_builddir}/.gocache GOTOOLCHAIN=local GOPROXY=off
go test ./...

%install
# LIBEXECDIR is /usr/libexec, which the helper's units name, rather than
# %%{_libexecdir}: that is /usr/lib on openSUSE Leap.
make install DESTDIR=%{buildroot} BINDIR=%{_bindir} UNITDIR=%{_unitdir} \
    TMPFILESDIR=%{_tmpfilesdir} SYSCONFDIR=%{_sysconfdir} \
    LOCALSTATEDIR=%{_localstatedir} MANDIR=%{_mandir} LIBEXECDIR=%{_prefix}/libexec
# Keep the config-apply helper disabled whatever the vendor presets say.
install -Dpm 0644 dist/mhvtl-control.preset %{buildroot}%{_presetdir}/50-mhvtl-control.preset

# The options file moved from /etc/mhvtl to /etc/mhvtl-control after 0.2.0.
# rpm decides each file's fate before %%pre runs, so a copy %%pre put at the
# new path would be overwritten by the new default. Instead %%pre stages the
# old file, only when the new path is absent (an upgrade from 0.2.0, never a
# reinstall or a later upgrade), and %%posttrans, after the old package's
# erase has removed the old file or kept an edited one as .rpmsave, puts the
# staged copy in place. The new default stays beside it as .rpmnew if they
# differ, and the .rpmsave is dropped when it is the staged copy, so no stray
# copy of the token is left in /etc/mhvtl. Where the systemd macros restart
# in %%postun rather than deferring it to systemd-update-helper, that restart
# ran on the default file, so a running daemon is restarted again once its
# options are in place. systemd still holds 0.2.0's unit at that point, which
# reads the old path, until something reloads it, so reload first; otherwise
# the restart starts 0.3.x with no options and no token.
%pre
if [ -f %{_sysconfdir}/mhvtl/mhvtl-control.env ] && [ ! -e %{_sysconfdir}/mhvtl-control/mhvtl-control.env ]; then
    mkdir -p -m 0750 %{_sysconfdir}/mhvtl-control
    cp -p %{_sysconfdir}/mhvtl/mhvtl-control.env %{_sysconfdir}/mhvtl-control/mhvtl-control.env.rpm-migrate
fi
%if 0%{?suse_version}
%service_add_pre mhvtl-control.service mhvtl-control-apply.socket mhvtl-control-apply-recover.service
%endif

%posttrans
f=%{_sysconfdir}/mhvtl-control/mhvtl-control.env
if [ -f $f.rpm-migrate ]; then
    if cmp -s $f.rpm-migrate $f; then
        rm -f $f.rpm-migrate
    else
        mv -f $f $f.rpmnew
        mv -f $f.rpm-migrate $f
        if [ -d /run/systemd/system ]; then
            systemctl daemon-reload >/dev/null 2>&1 || :
            systemctl try-restart mhvtl-control.service >/dev/null 2>&1 || :
        fi
    fi
    if cmp -s %{_sysconfdir}/mhvtl/mhvtl-control.env.rpmsave $f; then
        rm -f %{_sysconfdir}/mhvtl/mhvtl-control.env.rpmsave
    fi
fi

%post
# The unit masks /run/mhvtl-control-apply, so create it before any restart.
# None of the units is enabled on install (50-mhvtl-control.preset
# disables the helper's, the distributions' default presets the daemon):
# enabling mhvtl-control-apply.socket and
# mhvtl-control-apply-recover.service is what turns configuration writes on.
# The helper's template is started by its socket alone.
%tmpfiles_create %{_tmpfilesdir}/mhvtl-control.conf
%if 0%{?suse_version}
%service_add_post mhvtl-control.service mhvtl-control-apply.socket mhvtl-control-apply-recover.service
%else
%systemd_post mhvtl-control.service mhvtl-control-apply.socket mhvtl-control-apply-recover.service
%endif

%preun
%if 0%{?suse_version}
%service_del_preun mhvtl-control.service mhvtl-control-apply.socket mhvtl-control-apply-recover.service
%else
%systemd_preun mhvtl-control.service mhvtl-control-apply.socket mhvtl-control-apply-recover.service
%endif

%postun
%if 0%{?suse_version}
%service_del_postun mhvtl-control.service mhvtl-control-apply.socket mhvtl-control-apply-recover.service
%else
%systemd_postun_with_restart mhvtl-control.service mhvtl-control-apply.socket
%systemd_postun mhvtl-control-apply-recover.service
%endif

%files
%license LICENSE
%doc README.md
%{_bindir}/mhvtl-control
%if 0%{?suse_version} == 1500
# No SLE 15 / Leap 15 package owns /usr/libexec (its libexecdir is /usr/lib).
%dir %{_prefix}/libexec
%endif
%dir %{_prefix}/libexec/mhvtl-control
%{_prefix}/libexec/mhvtl-control/mhvtl-control-apply
%{_unitdir}/mhvtl-control.service
%{_unitdir}/mhvtl-control-apply.socket
%{_unitdir}/mhvtl-control-apply@.service
%{_unitdir}/mhvtl-control-apply-recover.service
# Ordering drop-ins for mhVTL's instances (after boot recovery).
%dir %{_unitdir}/vtllibrary@.service.d
%{_unitdir}/vtllibrary@.service.d/50-mhvtl-control-apply-recover.conf
%dir %{_unitdir}/vtltape@.service.d
%{_unitdir}/vtltape@.service.d/50-mhvtl-control-apply-recover.conf
%dir %{_unitdir}/mhvtl-fabrics.service.d
%{_unitdir}/mhvtl-fabrics.service.d/50-mhvtl-control-reload.conf
%{_tmpfilesdir}/mhvtl-control.conf
%{_presetdir}/50-mhvtl-control.preset
%{_mandir}/man8/mhvtl-control.8*
%dir %attr(0750,root,root) %{_sysconfdir}/mhvtl-control
# The options file may hold the API token.
%config(noreplace) %attr(0600,root,root) %{_sysconfdir}/mhvtl-control/mhvtl-control.env
# The config-apply helper's state; mhvtl-control.service masks it.
%dir %attr(0700,root,root) %{_sharedstatedir}/mhvtl-control-apply

%changelog
* Thu Nov 19 2026 Ciro Iriarte <ciro.iriarte@gmail.com> - 0.7.0-1
- iSCSI export (#6 phase 2): GET /api/v1/transports/iscsi/config reads /etc/mhvtl/fabrics.conf; PATCH /api/v1/transports/iscsi sets portals and base name; POST .../iscsi/bind and .../iscsi/unbind export a library or standalone drive to initiators, with optional CHAP and mutual CHAP. Each write previews a diff (secrets masked) and is applied by the configuration helper, which has mhvtl-fabrics reload the file, so sessions to untouched targets stay up. A target already in configfs but not created by mhvtl-fabrics is refused. The Transport Map panel previews and applies the same changes. The package adds a mhvtl-fabrics.service drop-in with ExecReload=/usr/bin/mhvtl-fabrics apply (#96).
- Transport map (#6 phase 1): GET /api/v1/transports lists TCMU backstores and the loopback, iSCSI, Fibre Channel and USB gadget targets from configfs with their LUNs, ACLs and iSCSI sessions; the dashboard shows it, and GET /api/v1/system reports the real active transports (#93).
- Dashboard: the Media panel renders again; it hit a call-stack overflow since 0.5.0 (#94).
- Web UI files carry Cache-Control: no-cache and a content ETag, so a browser does not run a cached app.js against an upgraded daemon (#95).

* Sat Oct 31 2026 Ciro Iriarte <ciro.iriarte@gmail.com> - 0.6.0-1
- Service control (#14): GET /api/v1/service reports mhvtl.target, its support units, each vtllibrary@ and vtltape@ unit, the configured backend next to the loaded modules, and the message queue; the System panel shows it (#89).
- Restart, stop and start a library or the whole mhvtl.target from the API (POST /api/v1/service/...) and the dashboard, through the configuration helper and behind the same gate as configuration writes. With PERSIST off a library's live cartridge placement is written to library_contents first, so a restart keeps it; a cartridge in a drive is put back in its slot with a force token; a failed action is rolled back and an interrupted one recovered. A stop leaves units enabled (#90-#92).
- Configuration apply: recovery no longer leaves a standalone drive down when the apply died before stopping it, and a rollback no longer starts a standalone drive that was down before the apply (#91).
- Report each drive's encryption (aes-gcm, simulated, none) from what its vtltape binary and personality support, and mark cartridges that have held AES-GCM data (#75).
- Find vtltape in /usr/libexec/mhvtl, where mhVTL installs its daemons since markh794/mhvtl 0d1a744; encryption read "unknown" on those installs (#88).
- Releases refresh the OBS package from the tag (#68).

* Wed Oct 28 2026 Ciro Iriarte <ciro.iriarte@gmail.com> - 0.5.0-1
- Refuse cross-site writes: a POST, PATCH, PUT or DELETE whose Sec-Fetch-Site or Origin names another origin gets 403, so a web page cannot change libraries through a token-less daemon on loopback. On loopback without a token, a Host other than localhost or a loopback address gets 421 (DNS rebinding). --cors-origin '*' now requires an API token.
- Dashboard: keeps scroll positions, focus and open lists across redraws (#77) and refreshes itself every 10 s while the tab is visible, with an indicator and a pause button next to Refresh (#76).
- Report cartridges whose media is missing, in the media list, /readyz and the mhvtl_media_missing_cartridges metric, including one held by a picker (#43, #71).
- Warn in /api/v1/system and before an apply when the kernel ch driver is loaded, as it pins mhVTL drives until a reboot (#42).
- Support LTO-8 Type M (M8) media, from upstream mhVTL ebbda22 (markh794/mhvtl#307) (#74).
- Edit MHVTL_BACKEND (mhvtl or tcmu) in the system settings (#3).
- README: install from the OBS repositories (#32).

* Mon Oct 19 2026 Ciro Iriarte <ciro.iriarte@gmail.com> - 0.4.0-1
- Configuration editor (#3): show, check and change device.conf, library_contents and mhvtl.conf from the API and the dashboard (#46, #60-#64). Changes are staged, checked by a dry run and applied by a privileged helper, mhvtl-control-apply, which restarts the affected mhVTL units, rolls back a failed apply and recovers an interrupted one, also at boot (#47-#49, #57-#59).
- Configuration writes are off by default. They need an API token, TLS on a non-loopback listen address, and mhvtl-control-apply.socket enabled; the README says how. A vendor preset keeps the helper's units disabled.
- Locate changers and drives by the VPD page 80h serial mhVTL reports, preferring the mhvtl HBA when a device is also exported elsewhere (#52, #56).
- Word the 04/04/03 hint for a failed load or unload (#51).
- Follow upstream mhVTL 852b78a in citations, personality tables and CI (#50).
- Upgrade from 0.2.0: reload systemd before restarting on the migrated options file, so mhvtl-control no longer runs without its options and API token until the next restart.

* Fri Oct 16 2026 Ciro Iriarte <ciro.iriarte@gmail.com> - 0.3.1-1
- Release workflow: install pkgconf and systemd-dev for the deb build. v0.3.0's release run failed there, so 0.3.0 has no GitHub release; 0.3.1 is otherwise the same as 0.3.0.

* Fri Oct 16 2026 Ciro Iriarte <ciro.iriarte@gmail.com> - 0.3.0-1
- Read raw-disk cartridges' superblock and MAM: capacity, usage and MAM in the media list (#33).
- Serve Prometheus metrics at /metrics and readiness at /readyz (#34).
- Debian: install the unit where the release's systemd looks for it, and build with golang-1.23-go from bookworm-backports, so the package builds on Debian 12 (#35).
- RPM: keep the C linker flags EL10 exports out of Go's linker.
- Add a lossless model of mhVTL's configuration files and validation of a proposed configuration: personality table, identity generation and checks (#38, #39, #40). Not yet exposed in the API.
- Move the options file to /etc/mhvtl-control/mhvtl-control.env; an upgrade from 0.2.0 moves an edited file (#41).
- Confine mhvtl-control.service away from systemd, D-Bus and the config-apply helper (#41).

* Fri Oct 16 2026 Ciro Iriarte <ciro.iriarte@gmail.com> - 0.2.0-1
- Initial release.
