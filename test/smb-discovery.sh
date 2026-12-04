#!/bin/bash
# Checks which program the SMB discovery script runs for Windows (wsdd, or wsdd2
# where the distribution has no wsdd) and with which arguments.

set -u

readonly script=build/sysroot/usr/share/casaos/shell/smb-discovery.sh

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
