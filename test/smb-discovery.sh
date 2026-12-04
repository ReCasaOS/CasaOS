#!/bin/bash
# Checks which program the SMB discovery script runs for Windows (wsdd, or wsdd2
# where the distribution has no wsdd) and with which arguments, and that the
# setup script leaves casaos-wsdd alone on the port with what it needs open.

set -u

readonly script=build/sysroot/usr/share/casaos/shell/smb-discovery.sh
readonly setup=build/scripts/setup/script.d/04-setup-smb-discovery.sh

cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

work=$(mktemp -d)
trap 'rm -rf "${work}"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# stand-ins: the programs write what they were called with; ip gives the routes in ROUTES
stub() {
	printf '#!/bin/bash\n%s\n' "$2" >"${work}/bin/$1"
	chmod +x "${work}/bin/$1"
}
# run_script <programs there> <default routes, one "dev" per line>
run_script() {
	rm -rf "${work}/bin" "${work}/called"
	mkdir -p "${work}/bin"
	local p
	for p in $1; do
		stub "${p}" "echo \"${p} \$*\" >${work}/called"
	done
	stub ip "[[ \"\$*\" == '-o route show default' ]] && printf '%s' \"\${ROUTES}\""
	stub hostname 'echo nasbox'
	stub testparm 'echo HOME'
	# no /usr/sbin: a wsdd of the machine running the test must not count
	err=$(PATH="${work}/bin:/usr/bin:/bin" ROUTES="$2" bash "${script}" 2>&1 >/dev/null)
	status=$?
	called=$(cat "${work}/called" 2>/dev/null)
}

route() { printf 'default via 192.168.1.1 dev %s proto dhcp metric 100\n' "$@"; }

# run_setup <programs there>: the setup script's enable_wsdd and configure_firewall,
# with a systemctl that logs and knows smbd as active, and an active ufw that logs its rules
run_setup() {
	rm -rf "${work}/bin"
	mkdir -p "${work}/bin"
	: >"${work}/log"
	local p
	for p in $1; do
		stub "${p}" ':'
	done
	stub systemctl "echo \"systemctl \$*\" >>${work}/log; [[ \$1 == list-unit-files && \$2 != smbd.service ]] && exit 1; exit 0"
	stub ufw "if [[ \$1 == status ]]; then echo 'Status: active'; else echo \"ufw \$*\" >>${work}/log; fi"
	(
		PATH="${work}/bin:/usr/bin:/bin"
		DISCOVERY_SERVICE=casaos-wsdd.service
		WSDD_DROPIN_DIR=${work}/dropin
		eval "$(sed -n '/^warning() {$/,/^}$/p;/^samba_unit() {$/,/^}$/p;/^write_samba_unit_dropin() {$/,/^}$/p;/^enable_wsdd() {$/,/^}$/p;/^configure_firewall() {$/,/^}$/p' "${setup}")"
		enable_wsdd
		configure_firewall
	) 2>/dev/null
}
at() { grep -nx "$1" "${work}/log" | head -n 1 | cut -d: -f1; }

# wsdd2: ours enabled, the packages' own units disabled (Debian starts them on install), then ours restarted onto the freed port
run_setup "wsdd2"
enabled=$(at 'systemctl enable casaos-wsdd.service')
off1=$(at 'systemctl disable --now wsdd.service')
off2=$(at 'systemctl disable --now wsdd2.service')
restarted=$(at 'systemctl restart casaos-wsdd.service')
[[ -n ${enabled} && -n ${off1} && -n ${off2} && -n ${restarted} ]] || fail "setup, wsdd2: not enabled, both package units disabled and restarted: $(tr '\n' '|' <"${work}/log")"
((enabled < off1 && enabled < off2 && off1 < restarted && off2 < restarted)) || fail "setup, wsdd2: wrong order: $(tr '\n' '|' <"${work}/log")"
grep -qx 'ufw allow 3702/tcp' "${work}/log" || fail "setup, wsdd2: its metadata port 3702/tcp is not opened"

# wsdd: the package's wsdd.service would hold 5357 beside ours
run_setup "wsdd"
[[ -n $(at 'systemctl disable --now wsdd.service') && -n $(at 'systemctl restart casaos-wsdd.service') ]] || fail "setup, wsdd: the package unit is not disabled or ours not restarted: $(tr '\n' '|' <"${work}/log")"
! grep -qx 'ufw allow 3702/tcp' "${work}/log" || fail "setup, wsdd: 3702/tcp opened for nothing"
grep -qx 'ufw allow 5357/tcp' "${work}/log" || fail "setup, wsdd: 5357/tcp no longer opened"

# neither: ours disabled, nothing restarted
run_setup ""
[[ -n $(at 'systemctl disable --now casaos-wsdd.service') ]] || fail "setup, neither: ours is not disabled: $(tr '\n' '|' <"${work}/log")"
[[ -z $(at 'systemctl restart casaos-wsdd.service') ]] || fail "setup, neither: ours was restarted"

# neither program: the script ends quietly, the unit does not restart in a loop
run_script "" "$(route eth0)"
[[ ${status} -eq 0 ]] || fail "neither: exit ${status}"
[[ -z ${called} ]] || fail "neither: something ran: ${called}"
[[ ${err} == *"neither wsdd nor wsdd2"* ]] || fail "neither: not said: ${err}"

# /etc/casaos/smb-discovery.conf is read where it is: the routes decide only when it is absent
if [[ -e /etc/casaos/smb-discovery.conf ]]; then
	echo "skip: /etc/casaos/smb-discovery.conf exists on this machine, the interface cases are not run"
	echo "ok: the discovery script runs wsdd or wsdd2"
	exit 0
fi

# wsdd there: as before, even with wsdd2 beside it
run_script "wsdd wsdd2" "$(route eth0)"
[[ ${called} == "wsdd --shortlog --workgroup HOME --hostname nasbox --interface eth0" ]] || fail "wsdd: called as '${called}'"

# no wsdd: wsdd2, WSD only (no LLMNR), the same workgroup, name and interface
run_script "wsdd2" "$(route eth0)"
[[ ${called} == "wsdd2 -w -G HOME -H nasbox -i eth0" ]] || fail "wsdd2: called as '${called}'"

# two interfaces: wsdd2 takes one, the first, and the log names the other
run_script "wsdd2" "$(route eth0 wlan0)"
[[ ${called} == "wsdd2 -w -G HOME -H nasbox -i eth0" ]] || fail "wsdd2, two interfaces: called as '${called}'"
[[ ${err} == *"not on: wlan0"* ]] || fail "wsdd2, two interfaces: wlan0 is not named: ${err}"

echo "ok: the discovery script runs wsdd or wsdd2"
