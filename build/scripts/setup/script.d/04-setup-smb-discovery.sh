#!/bin/bash

# SMB discovery is an optional enhancement. This script must never prevent
# the core CasaOS services from being installed when a distribution does not
# provide Avahi or wsdd.
set -u

readonly SMB_CONFIG_PATH="/etc/samba/smb.conf"
readonly DISCOVERY_CONFIG_PATH="/etc/casaos/smb-discovery.conf"
readonly DISCOVERY_CONFIG_SAMPLE="/etc/casaos/smb-discovery.conf.sample"
readonly CASAOS_SMB_MARKER="# Copyright (c) 2021-2022 CasaOS Inc. All rights reserved."
readonly DISCOVERY_SERVICE="casaos-wsdd.service"
readonly WSDD_DROPIN_DIR="${CASAOS_WSDD_DROPIN_DIR:-/etc/systemd/system/casaos-wsdd.service.d}"

warning() {
    echo "CasaOS SMB discovery: $1" >&2
}

# the Samba unit: smbd on Debian and Ubuntu, smb on Rocky Linux and AlmaLinux
samba_unit() {
    if systemctl list-unit-files smbd.service >/dev/null 2>&1; then
        echo smbd
    elif systemctl list-unit-files smb.service >/dev/null 2>&1; then
        echo smb
    else
        echo smbd
    fi
}

# casaos-wsdd.service names smbd.service; where Samba's unit is smb, a drop-in
# points it at smb.service instead. Elsewhere the drop-in must not exist.
write_samba_unit_dropin() {
    local dropin="${WSDD_DROPIN_DIR}/10-samba-unit.conf"

    if [[ "$(samba_unit)" != smb ]]; then
        rm -f "${dropin}"
        return 0
    fi

    mkdir -p "${WSDD_DROPIN_DIR}" && cat >"${dropin}" <<'EOF'
[Unit]
Requires=
Requires=smb.service
PartOf=
PartOf=smb.service
After=smb.service
EOF
}

ensure_discovery_config() {
    if [[ ! -e "${DISCOVERY_CONFIG_PATH}" && -f "${DISCOVERY_CONFIG_SAMPLE}" ]]; then
        cp -p "${DISCOVERY_CONFIG_SAMPLE}" "${DISCOVERY_CONFIG_PATH}" || \
            warning "could not create ${DISCOVERY_CONFIG_PATH}"
    fi
}

ensure_samba_mdns() {
    local first_line backup_path

    [[ -f "${SMB_CONFIG_PATH}" ]] || return 0
    first_line=$(sed -n '1p' "${SMB_CONFIG_PATH}")
    [[ "${first_line}" == *"${CASAOS_SMB_MARKER}"* ]] || return 0

    if grep -Eiq '^[[:space:]]*multicast[[:space:]]+dns[[:space:]]+register[[:space:]]*=' "${SMB_CONFIG_PATH}"; then
        return 0
    fi

    backup_path=$(mktemp) || {
        warning "could not create a temporary Samba configuration backup"
        return 0
    }
    if ! cp -p "${SMB_CONFIG_PATH}" "${backup_path}"; then
        rm -f "${backup_path}"
        warning "could not back up ${SMB_CONFIG_PATH} before enabling mDNS"
        return 0
    fi

    if ! sed -i '/^[[:space:]]*\[global\][[:space:]]*$/a\   multicast dns register = yes' "${SMB_CONFIG_PATH}" || \
        ! grep -Eiq '^[[:space:]]*multicast[[:space:]]+dns[[:space:]]+register[[:space:]]*=' "${SMB_CONFIG_PATH}"; then
        cp -p "${backup_path}" "${SMB_CONFIG_PATH}" || true
        rm -f "${backup_path}"
        warning "could not enable Samba mDNS registration in ${SMB_CONFIG_PATH}"
        return 0
    fi

    if command -v testparm >/dev/null 2>&1 && ! testparm -s "${SMB_CONFIG_PATH}" >/dev/null 2>&1; then
        cp -p "${backup_path}" "${SMB_CONFIG_PATH}" || warning "could not restore ${SMB_CONFIG_PATH}"
        rm -f "${backup_path}"
        warning "Samba configuration validation failed after enabling mDNS"
        return 0
    fi

    rm -f "${backup_path}"

    local unit
    unit=$(samba_unit)
    if systemctl is-active --quiet "${unit}" 2>/dev/null; then
        systemctl restart "${unit}" >/dev/null 2>&1 || warning "could not restart ${unit} after enabling mDNS"
    fi
}

enable_avahi() {
    if ! command -v avahi-daemon >/dev/null 2>&1; then
        warning "avahi-daemon is unavailable; mDNS SMB discovery is disabled"
        return 0
    fi

    systemctl enable --now avahi-daemon >/dev/null 2>&1 || \
        warning "could not enable/start avahi-daemon"
}

enable_wsdd() {
    if ! command -v wsdd >/dev/null 2>&1 && ! command -v wsdd2 >/dev/null 2>&1; then
        systemctl disable --now "${DISCOVERY_SERVICE}" >/dev/null 2>&1 || true
        warning "wsdd and wsdd2 are unavailable; Windows SMB discovery is disabled"
        return 0
    fi

    write_samba_unit_dropin || warning "could not write the Samba unit drop-in for ${DISCOVERY_SERVICE}"
    systemctl daemon-reload >/dev/null 2>&1 || warning "could not reload systemd"
    systemctl enable "${DISCOVERY_SERVICE}" >/dev/null 2>&1 || {
        warning "could not enable ${DISCOVERY_SERVICE}"
        return 0
    }

    # The wsdd and wsdd2 packages start their own unit on install, on the port ours
    # answers on: ours stays the only one, and is restarted onto the freed port.
    local unit
    for unit in wsdd.service wsdd2.service; do
        systemctl disable --now "${unit}" >/dev/null 2>&1 || true
    done

    unit=$(samba_unit)
    if systemctl is-active --quiet "${unit}" 2>/dev/null; then
        systemctl restart "${DISCOVERY_SERVICE}" >/dev/null 2>&1 || \
            warning "could not start ${DISCOVERY_SERVICE}"
    else
        warning "${unit} is not active; ${DISCOVERY_SERVICE} will start with ${unit}"
    fi
}

configure_firewall() {
    local rule zone rules="5353/udp 3702/udp 5357/tcp"

    # wsdd serves its metadata on 5357/tcp, wsdd2 on 3702/tcp
    command -v wsdd >/dev/null 2>&1 || rules="${rules} 3702/tcp"

    if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -qi '^Status: active'; then
        for rule in ${rules}; do
            if ! ufw status 2>/dev/null | grep -Fq "${rule}"; then
                ufw allow "${rule}" >/dev/null 2>&1 || warning "could not add UFW rule for ${rule}"
            fi
        done
    fi

    if command -v firewall-cmd >/dev/null 2>&1 && [[ "$(firewall-cmd --state 2>/dev/null || true)" == "running" ]]; then
        zone=$(firewall-cmd --get-default-zone 2>/dev/null || true)
        if [[ -z "${zone}" ]]; then
            warning "could not determine the firewalld default zone"
            return 0
        fi

        for rule in ${rules}; do
            firewall-cmd --quiet --permanent --zone="${zone}" --add-port="${rule}" || \
                warning "could not add firewalld rule for ${rule}"
        done
        firewall-cmd --quiet --reload || warning "could not reload firewalld"
    fi
}

ensure_discovery_config
ensure_samba_mdns
enable_avahi
enable_wsdd
configure_firewall
