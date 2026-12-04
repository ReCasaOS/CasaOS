#!/bin/bash
# Checks which setup directory the install script picks for each os-release.

set -u

readonly svc=casaos
readonly script=build/scripts/setup/script.d/03-setup-casaos.sh
readonly setup=build/scripts/setup/service.d/${svc}

cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1

work=$(mktemp -d)
trap 'rm -rf "${work}"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# Run the selection function on an os-release made of the given lines.
select_dir() {
	printf '%s\n' "$@" >"${work}/os-release"
	(
		APP_NAME_SHORT=${svc}
		CASAOS_OS_RELEASE_FILE=${work}/os-release
		CASAOS_SETUP_SERVICE_DIRECTORY=${setup}
		eval "$(sed -n '/^__get_setup_script_directory_by_os_release() {$/,/^}$/p' "${script}")"
		__get_setup_script_directory_by_os_release
	) 2>&1
}

expect_dir() {
	local want=$1 got
	shift
	got=$(select_dir "$@") || fail "$* -> ${got}"
	[[ $(basename "${got}") == "${want}" ]] || fail "$* -> ${got} (wanted ${want})"
	echo "ok: $* -> ${want}"
}

expect_fail() {
	local want=$1 got
	shift
	got=$(select_dir "$@") && fail "$* -> ${got} (wanted a failure)"
	[[ ${got} == *"${want}"* ]] || fail "$* -> ${got} (wanted ${want})"
	echo "ok: $* -> ${want}"
}

expect_dir rhel 'ID="rocky"' 'ID_LIKE="rhel centos fedora"' 'VERSION_ID="9.5"'
expect_dir rhel 'ID="almalinux"' 'ID_LIKE="rhel centos fedora"' 'VERSION_ID="10.0"'
expect_dir debian 'ID=debian' 'VERSION_CODENAME=bookworm'
expect_dir ubuntu 'ID=ubuntu' 'VERSION_CODENAME=noble'
expect_fail 'Unsupported OS' 'ID=fedora' 'VERSION_ID=43'

link=${setup}/rhel/setup-${svc}.sh
if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
	[[ $(git ls-files -s "${link}" | cut -d' ' -f1) == 120000 ]] || fail "rhel is not a link"
	[[ $(git cat-file -p ":${link}") == "../debian/setup-${svc}.sh" ]] || fail "rhel does not point at debian"
else
	echo "note: not a git work tree, the two git assertions on the link are skipped"
fi
# On disk: a real link, or the text a checkout without symlinks leaves in its place.
if [[ -L ${link} ]]; then
	[[ $(readlink -f "${link}") == "$(readlink -f "${setup}/debian/setup-${svc}.sh")" ]] || fail "rhel link does not resolve to debian"
else
	[[ $(cat "${link}") == "../debian/setup-${svc}.sh" ]] || fail "rhel file is not the debian link text"
fi
echo "ok: rhel/setup-${svc}.sh points at debian"
