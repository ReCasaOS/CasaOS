#!/bin/bash
# Checks that the shell helpers act on the Samba unit the system has: smbd or smb.

set -u

readonly helper=build/sysroot/usr/share/casaos/shell/helper.sh
readonly discovery=build/scripts/setup/script.d/04-setup-smb-discovery.sh

cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

work=$(mktemp -d)
trap 'rm -rf "${work}"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# A fake systemctl that logs its arguments and only knows the unit given as $1.
fake_systemctl() {
	mkdir -p "${work}/bin"
	: >"${work}/log"
	cat >"${work}/bin/systemctl" <<EOF
#!/bin/bash
echo "\$*" >>"${work}/log"
if [[ \$1 == list-unit-files ]]; then
	[[ \$2 == $1.service ]] && { echo "\$2 enabled"; exit 0; }
	echo "0 unit files listed."
	exit 1
fi
exit 0
EOF
	chmod +x "${work}/bin/systemctl"
}

for unit in smb smbd; do
	fake_systemctl "${unit}"
	export PATH="${work}/bin:${PATH}"
	( sudo_cmd=""; . "${helper}"; RestartSMBD ) || fail "RestartSMBD failed with ${unit}"
	grep -qx "restart ${unit}" "${work}/log" || fail "restart went to another unit than ${unit}"
	( sudo_cmd=""; . "${helper}"; ReloadSamba ) || fail "ReloadSamba failed with ${unit}"
	grep -qx "reload ${unit}" "${work}/log" || fail "reload did not go through systemctl on ${unit}"
	got=$(eval "$(sed -n '/^samba_unit() {$/,/^}$/p' "${discovery}")"; samba_unit)
	[[ ${got} == "${unit}" ]] || fail "discovery script chose ${got}, wanted ${unit}"
done

# Neither unit known: the default stays smbd.
fake_systemctl none
got=$(eval "$(sed -n '/^samba_unit() {$/,/^}$/p' "${discovery}")"; samba_unit)
[[ ${got} == smbd ]] || fail "no unit: discovery script chose ${got}, wanted smbd"

# The wsdd drop-in: written for smb only, removed otherwise.
dropin_dir=${work}/dropin
dropin=${dropin_dir}/10-samba-unit.conf
run_dropin() {
	(
		WSDD_DROPIN_DIR=${dropin_dir}
		eval "$(sed -n '/^samba_unit() {$/,/^}$/p;/^write_samba_unit_dropin() {$/,/^}$/p' "${discovery}")"
		write_samba_unit_dropin
	)
}
want_dropin=$'[Unit]
Requires=
Requires=smb.service
PartOf=
PartOf=smb.service
After=smb.service'

rm -rf "${dropin_dir}"
fake_systemctl smb
run_dropin || fail "drop-in function failed with smb"
[[ $(cat "${dropin}" 2>/dev/null) == "${want_dropin}" ]] || fail "smb: drop-in is not the expected one"

fake_systemctl smbd
run_dropin || fail "drop-in function failed with smbd"
[[ ! -e ${dropin} ]] || fail "smbd: the old drop-in was not removed"
run_dropin
[[ ! -e ${dropin} ]] || fail "smbd: a drop-in was written"

mkdir -p "${dropin_dir}"
cat >"${work}/bin/systemctl" <<'EOF2'
#!/bin/bash
[[ $1 == list-unit-files ]] && { echo "$2 enabled"; exit 0; }
exit 0
EOF2
run_dropin
[[ ! -e ${dropin} ]] || fail "both units: a drop-in was written (smbd must win)"

! grep -q 'init.d' "${helper}" || fail "helper.sh still calls /etc/init.d"

echo "ok: helper.sh and the discovery script follow the Samba unit"
