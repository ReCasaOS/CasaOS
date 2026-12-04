package service

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/ReCasaOS/CasaOS/pkg/dockerpkg"
	"github.com/ReCasaOS/CasaOS/pkg/nvidiatoolkit"
)

// The unit that installs the NVIDIA Container Toolkit runs a script that is a constant, like the Docker
// update's: what varies travels in the unit's environment (systemd-run --setenv), checked by the core and
// again by the script. It adds NVIDIA's repository, with a key it installs only when the key has the
// fingerprint pinned here, installs the toolkit, and waits for Docker to list the card. It never touches
// Docker's service or its configuration: the toolkit's own nvidia-cdi-refresh writes the CDI spec, which
// Docker reads while it runs.

const (
	nvidiaToolkitKeyring = "/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg"
	nvidiaToolkitSource  = "/etc/apt/sources.list.d/nvidia-container-toolkit.list"
	// nvidiaToolkitWait is how long the unit waits for Docker to list the card, nvidiaToolkitPoll the
	// seconds between two looks.
	nvidiaToolkitWait = 60
	nvidiaToolkitPoll = 2
	// nvidiaToolkitMaxSeconds is how long the unit may run at all: a download, apt's lock (120 s), an
	// install and the wait above take minutes; a hung apt must not keep the box's maintenance busy.
	nvidiaToolkitMaxSeconds = 900
)

// nvidiaToolkitScript is run as `/bin/sh -c <this>`, through systemdShellArg. It is POSIX sh, for dash:
// no arrays, no [[ ]], no local, no pipefail, no set -e: every command whose failure matters is tested and
// goes to fail with its code. Every line that is the unit's word is "CASAOS_NVIDIA_TOOLKIT_<NAME> <nonce>
// <time> [code]", one name of nvidiatoolkit.ParseRun, and the last one is the one terminal marker.
//
// A failure leaves the box as it was before the step that failed: the repository step puts back the
// keyring and the source as they were (removed when this run created them, their old content when they
// were there), also when the unit is stopped during that step. A failed install does the same when dpkg
// has none of the toolkit's packages on the box, and leaves the repository to a package that is there; a
// card Docker does not list leaves the toolkit installed: the box is then "Docker not set", which the help
// page takes over.
//
// The keyring and the source are written at the paths the environment gives (CASAOS_NT_KEYRING and
// CASAOS_NT_SOURCE, the constants above in production), which the script refuses unless they are a .gpg
// of /usr/share/keyrings and a .list of /etc/apt/sources.list.d. The tests put those folders under
// CASAOS_NT_ROOT, which the core never sets; the source names the production keyring all the same.
const nvidiaToolkitScript = `set -fu
: "${CASAOS_NT_NONCE:?}" "${CASAOS_NT_LOG:?}" "${CASAOS_NT_ARCH:?}" "${CASAOS_NT_FINGERPRINT:?}" "${CASAOS_NT_KEYRING:?}" "${CASAOS_NT_SOURCE:?}"
exec >> "$CASAOS_NT_LOG" 2>&1

keyring=$CASAOS_NT_KEYRING
source_file=$CASAOS_NT_SOURCE
key_url=https://nvidia.github.io/libnvidia-container/gpgkey
wait_s=${CASAOS_NT_WAIT:-60}
poll=${CASAOS_NT_POLL:-2}

work=
in_repo=
undo=
installing=
had_keyring=
had_source=

ts() { date -u +%Y-%m-%dT%H:%M:%SZ; }
mark() { printf 'CASAOS_NVIDIA_TOOLKIT_%s %s %s%s\n' "$1" "$CASAOS_NT_NONCE" "$(ts)" "${2:+ $2}"; }
# A command that can hang (a driver that does not answer, a socket whose service will not start) is bounded.
bound() { n=$1; shift; if command -v timeout >/dev/null 2>&1; then timeout "$n" "$@"; else "$@"; fi; }

# toolkit_on_box prints, one to a line, the packages of the toolkit that dpkg has on the box in any state but
# not installed ("n") or configuration files only ("c"): installed, unpacked, half installed or configured,
# awaiting triggers. dpkg-query is asked for the four names alone, as held_among of the Docker update asks;
# it says 1 for a name it does not know, so what it prints is what tells.
toolkit_on_box() {
	dpkg-query -W -f='${db:Status-Abbrev} ${Package}\n' nvidia-container-toolkit nvidia-container-toolkit-base libnvidia-container-tools libnvidia-container1 2>/dev/null | while read -r st pkg; do
		case $st in ?[!nc]*) printf '%s\n' "$pkg" ;; esac
	done
}

# undo_repository puts the keyring and the .list file back as they were before this run, once it started to
# write them; before that it only removes its own temporary files. It stays armed through the install: an
# install that fails or is stopped takes the repository back when nothing of the toolkit got on the box, and
# leaves it to a package that did, which needs that repository for its updates.
undo_repository() {
	[ -n "$in_repo" ] || return 0
	rm -f "$keyring.casaos-new" "$source_file.casaos-new"
	[ -n "$undo" ] || return 0
	if [ -n "$installing" ]; then
		on_box=$(toolkit_on_box)
		if [ -n "$on_box" ]; then
			echo "the toolkit's packages are on the box ($(echo $on_box)): NVIDIA's repository and key stay, for their updates"
			undo=
			return 0
		fi
	fi
	if [ -n "$had_source" ]; then mv -f "$work/source.prev" "$source_file"; else rm -f "$source_file"; fi
	if [ -n "$had_keyring" ]; then mv -f "$work/keyring.prev" "$keyring"; else rm -f "$keyring"; fi
	undo=
}

# step is the code of the step under way: what a run that ends without its terminal marker failed at.
step=guard
over=
# fail, finish and the success branch first ignore the signals: once over is set, a signal would exit
# with the undo half done and no terminal marker written. An ignored signal stays ignored in the commands
# they run.
fail() { trap '' TERM INT HUP; over=1; undo_repository; mark FAILED "$1"; exit 1; }
# A run that ends any other way (the unit stopped, a shell error) undoes the step under way and says so;
# dash runs the EXIT trap on exit, not on a signal, so a signal is made an exit.
finish() {
	trap '' TERM INT HUP
	if [ -z "$over" ]; then
		over=1
		undo_repository
		mark FAILED "$step"
	fi
	rm -rf "$work"
}
trap finish EXIT
trap 'exit 1' TERM INT HUP

mark STARTED

# 1. The guard: what the core validated, again, and a driver that answers.
case $CASAOS_NT_ARCH in
amd64 | arm64) ;;
*) echo "the architecture is not one NVIDIA's repository serves"; fail guard ;;
esac
case $CASAOS_NT_FINGERPRINT in *[!0-9A-Fa-f]*) fail guard ;; esac
[ "${#CASAOS_NT_FINGERPRINT}" -eq 40 ] || fail guard
for n in "$wait_s" "$poll"; do
	case $n in '' | 0* | *[!0-9]*) echo "the wait and the poll are whole numbers of seconds above 0"; fail guard ;; esac
done
# The two files the job writes, and removes on a failure, as root: a .gpg in apt's keyrings and a .list in
# its lists, nowhere else. CASAOS_NT_ROOT is a folder the tests put those under; the core never sets it.
root=${CASAOS_NT_ROOT:-}
case $root in '' | /*) ;; *) fail guard ;; esac
case "$root $keyring $source_file" in *..*) fail guard ;; esac
case $keyring in "$root"/usr/share/keyrings/?*.gpg) ;; *) fail guard ;; esac
case ${keyring#"$root"/usr/share/keyrings/} in */*) fail guard ;; esac
case $source_file in "$root"/etc/apt/sources.list.d/?*.list) ;; *) fail guard ;; esac
case ${source_file#"$root"/etc/apt/sources.list.d/} in */*) fail guard ;; esac
if ! bound 30 nvidia-smi -L >/dev/null 2>&1; then
	echo "nvidia-smi does not answer: the NVIDIA driver does not work"
	fail guard
fi
for tool in curl gpg; do
	if ! command -v "$tool" >/dev/null 2>&1; then
		echo "$tool is not installed: the key of NVIDIA's repository cannot be checked"
		fail guard
	fi
done

# 2. The repository. The key is downloaded to a folder of the run's own, and installed only when it is one
# key and that key has the pinned fingerprint. gpg keeps its files in that folder, not in root's home.
# Only the key itself says key (not the pinned one, not one key, a keyring gpg cannot make): a download
# that fails, or a file that cannot be written, is the repository that cannot be reached or set up.
step=repository
work=$(mktemp -d) || fail repository
in_repo=1
GNUPGHOME=$work/gnupg
export GNUPGHOME
mkdir -m 700 "$GNUPGHOME" || fail repository
if ! curl -fsSL --proto =https --proto-redir =https --max-filesize 65536 --connect-timeout 20 --max-time 120 -o "$work/key" "$key_url"; then
	echo "the key could not be downloaded from $key_url"
	fail repository
fi
want=$(printf '%s' "$CASAOS_NT_FINGERPRINT" | tr 'abcdef' 'ABCDEF')
# pinned_key says whether a file holds one key, and that key has the pinned fingerprint.
pinned_key() {
	shown=$(gpg --batch --show-keys --with-colons "$1" 2>/dev/null)
	keys=$(printf '%s\n' "$shown" | grep -c '^pub:')
	fpr=$(printf '%s\n' "$shown" | awk -F: '$1 == "fpr" { print $10; exit }' | tr 'abcdef' 'ABCDEF')
	[ "$keys" = 1 ] && [ -n "$fpr" ] && [ "$fpr" = "$want" ]
}
if ! pinned_key "$work/key"; then
	echo "the key downloaded from $key_url is not NVIDIA's: $keys key(s), fingerprint ${fpr:-none}, expected $want"
	fail key
fi

# What is there now is what a failure puts back.
[ ! -e "$keyring" ] || had_keyring=1
[ ! -e "$source_file" ] || had_source=1
if [ -n "$had_keyring" ]; then cp -a "$keyring" "$work/keyring.prev" || fail repository; fi
if [ -n "$had_source" ]; then cp -a "$source_file" "$work/source.prev" || fail repository; fi

# Both files are made next to where they go, then moved in place: no half-written file is ever read.
# The keyring is what gpg parsed, not the bytes downloaded: gpg imports the key without keeping it
# (import-export, no keyring and no agent) and writes, in binary, what its import kept; a packet that
# rides along in the download and binds to nothing is left out. What it wrote is checked again.
gpg --batch --no-autostart --import-options import-export --import "$work/key" > "$keyring.casaos-new" || fail key
if ! pinned_key "$keyring.casaos-new"; then
	echo "the keyring gpg made from the key is not NVIDIA's key alone: $keys key(s), fingerprint ${fpr:-none}"
	fail key
fi
chmod 0644 "$keyring.casaos-new" || fail repository
printf 'deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://nvidia.github.io/libnvidia-container/stable/deb/%s /\n' "$CASAOS_NT_ARCH" > "$source_file.casaos-new" || fail repository
chmod 0644 "$source_file.casaos-new" || fail repository
undo=1
mv -f "$keyring.casaos-new" "$keyring" || fail repository
mv -f "$source_file.casaos-new" "$source_file" || fail repository

# The index of this .list file alone. apt-get update says 0 when a download fails, so what tells is
# what apt knows afterwards, asked with all the box's lists, in the C locale whose words are read here:
# apt-cache policy must succeed (another entry for the same repository with another key makes apt refuse
# every list), name a candidate other than (none), and list a version from NVIDIA's repository for this
# architecture.
apt-get -o Dir::Etc::sourcelist="$source_file" -o Dir::Etc::sourceparts=- -o APT::Get::List-Cleanup=0 update || fail repository
repo_url=https://nvidia.github.io/libnvidia-container/stable/deb/$CASAOS_NT_ARCH
if ! policy=$(LC_ALL=C apt-cache policy nvidia-container-toolkit 2>&1); then
	printf '%s\n' "$policy"
	echo "apt cannot read the box's sources once NVIDIA's repository is added"
	fail repository
fi
candidate=$(printf '%s\n' "$policy" | awk '$1 == "Candidate:" { print $2; exit }')
case $policy in *" $repo_url "*) ours=1 ;; *) ours= ;; esac
if [ -z "$candidate" ] || [ "$candidate" = "(none)" ] || [ -z "$ours" ]; then
	printf '%s\n' "$policy"
	echo "apt does not know nvidia-container-toolkit from NVIDIA's repository ($repo_url) after the update: its index did not download"
	fail repository
fi
step=install
mark REPOSITORY

# 3. The toolkit: what apt would do, then the install. --no-remove: apt removes nothing to make room.
# The simulation is read as the Docker update reads its own: apt may install or upgrade the four packages
# the toolkit is made of, by those exact names, and nothing else; a removal refuses. A simulation that
# fails says nothing, and refuses; either installed nothing, and takes the repository back. Its install
# starts nvidia-cdi-refresh, which writes the CDI spec; no service is restarted here.
if ! sim=$(apt-get -s --no-remove --no-install-recommends -o Debug::NoLocking=true install nvidia-container-toolkit 2>&1); then
	printf '%s\n' "$sim"
	fail install
fi
refused=
while read -r kind pkg rest; do
	case $kind in
	Inst)
		case $pkg in
		nvidia-container-toolkit | nvidia-container-toolkit-base | libnvidia-container-tools | libnvidia-container1) ;;
		*) refused="$refused $pkg" ;;
		esac
		;;
	Remv | Purg) refused="$refused $pkg" ;;
	esac
done <<EOF
$sim
EOF
if [ -n "$refused" ]; then
	printf '%s\n' "$sim"
	echo "apt would install or remove more than the toolkit:$refused"
	fail install
fi
installing=1
apt-get -y --no-remove --no-install-recommends -o Dpkg::Use-Pty=0 -o Dpkg::Options::=--force-confold -o DPkg::Lock::Timeout=120 install nvidia-container-toolkit || fail install
undo=
in_repo=
step=configure
mark INSTALLED

# 4. Wait for Docker to list the card as AppManagement asks for it: the id nvidia.com/gpu=all, a whole JSON
# string. Half way, once, the refresh is run again, if the toolkit has it.
start=$(date +%s)
deadline=$((start + wait_s))
half=$((start + wait_s / 2))
refreshed=
said=
while :; do
	if devices=$(bound 20 docker info --format '{{json .DiscoveredDevices}}' 2>"$work/docker.err"); then
		case $devices in
		*'"nvidia.com/gpu=all"'*)
			trap '' TERM INT HUP
			over=1
			mark SUCCESS
			exit 0
			;;
		esac
	elif [ -z "$said" ]; then
		# an engine without that field (older than 28) fails at every look: said once
		said=1
		echo "docker info does not answer with the devices it discovered:"
		head -n 5 "$work/docker.err"
	fi
	now=$(date +%s)
	if [ "$now" -ge "$deadline" ]; then
		echo "Docker did not list nvidia.com/gpu=all among its devices within $wait_s seconds"
		fail configure
	fi
	if [ -z "$refreshed" ] && [ "$now" -ge "$half" ]; then
		refreshed=1
		if bound 20 systemctl cat nvidia-cdi-refresh.service >/dev/null 2>&1; then
			bound 120 systemctl restart nvidia-cdi-refresh.service
		fi
	fi
	sleep "$poll"
done
`

// nvidiaToolkitArgs are the arguments of systemd-run that start the unit, on the model of
// dockerUpdateArgs: everything the script needs goes in as --setenv, checked here first.
func nvidiaToolkitArgs(nonce, logPath, arch string) ([]string, error) {
	switch {
	case !dockerpkg.ValidNonce(nonce):
		return nil, errors.New("the NVIDIA toolkit job's nonce is not a nonce")
	case !dockerUpdatePathPattern.MatchString(logPath) || filepath.Clean(logPath) != logPath:
		return nil, fmt.Errorf("%q is not a path for the NVIDIA toolkit job's log", logPath)
	case arch != "amd64" && arch != "arm64":
		return nil, fmt.Errorf("%q is not an architecture of NVIDIA's repository", arch)
	}
	return []string{
		"--quiet",
		"--no-block",
		"--collect",
		"--unit=" + nvidiatoolkit.Unit,
		"--property=Type=exec",
		// at the limit systemd stops the unit as systemctl stop does: SIGTERM to the whole unit, whose trap
		// undoes the step under way and writes FAILED, then SIGKILL after the stop timeout (90 s by default)
		"--property=RuntimeMaxSec=" + strconv.Itoa(nvidiaToolkitMaxSeconds),
		"--description=CasaOS NVIDIA toolkit",
		"--setenv=DEBIAN_FRONTEND=noninteractive",
		// apt's install runs needrestart's hook where it is installed (Ubuntu Server): no service restarted
		"--setenv=NEEDRESTART_SUSPEND=1",
		"--setenv=CASAOS_NT_NONCE=" + nonce,
		"--setenv=CASAOS_NT_LOG=" + logPath,
		"--setenv=CASAOS_NT_ARCH=" + arch,
		"--setenv=CASAOS_NT_FINGERPRINT=" + nvidiatoolkit.KeyFingerprint,
		"--setenv=CASAOS_NT_KEYRING=" + nvidiaToolkitKeyring,
		"--setenv=CASAOS_NT_SOURCE=" + nvidiaToolkitSource,
		"--setenv=CASAOS_NT_WAIT=" + strconv.Itoa(nvidiaToolkitWait),
		"--setenv=CASAOS_NT_POLL=" + strconv.Itoa(nvidiaToolkitPoll),
		"/bin/sh",
		"-c",
		systemdShellArg(nvidiaToolkitScript),
	}, nil
}
