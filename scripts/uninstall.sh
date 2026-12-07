#!/usr/bin/env bash

set -euo pipefail

AUTO_CONFIRM=${AUTO_CONFIRM:-false}
# Define variables based on the same defaults used in the installation script.
INSTALL_BIN_DIR=${INSTALL_BIN_DIR:-/usr/local/bin}
INSTALL_SYSTEMD_DIR=${INSTALL_SYSTEMD_DIR:-/etc/systemd/system}
UNPACK_USER="unpack"
UNPACK_DATA_DIR=${UNPACK_DATA_DIR:-/var/lib/unpack}
UNPACK_RUN_DIR=${UNPACK_RUN_DIR:-/run/unpack}

log() {
    echo -e "\033[1;32m$1\033[0m"
}

error() {
    echo -e "\033[1;31mERROR: $1\033[0m" >&2
    exit 1
}

confirm() {
    if [ "${AUTO_CONFIRM}" = "true" ]; then
        return 0
    fi

    read -r -p "$1 [y/N] " response
    case "$response" in
        [yY][eE][sS]|[yY])
            return 0
            ;;
        *)
            return 1
            ;;
    esac
}

# Check if user is root.
if [ "$EUID" -ne 0 ]; then
    error "Please run the uninstall script with sudo or as root."
fi

# Confirm before proceeding.
log "⚠️This script will uninstall Unpack and remove ALL Unpack managed containers on this machine."
log "The following actions will be performed:"
echo "- Remove Unpack systemd services"
echo "- Remove Unpack binaries and data"
echo "- Remove Unpack user and group"
echo "- Remove all Docker containers managed by Unpack"
echo "- Remove Unpack Docker network"
echo "- Remove Unpack WireGuard interface"

if ! confirm "Do you want to proceed with uninstallation?"; then
    log "Uninstallation cancelled."
    exit 0
fi

log "⏳ Stopping systemd services..."
systemctl stop unpack.service || log "unpack.service not running or doesn't exist."
systemctl stop unpack.socket || log "unpack.socket not running or doesn't exist."
# TODO: remove unpack-corrosion.service handling in 0.22 once pre-0.20 systemd installs are gone.
systemctl stop unpack-corrosion.service || log "unpack-corrosion.service not running or doesn't exist."
systemctl disable unpack.service || log "unpack.service already disabled or doesn't exist."
systemctl disable unpack.socket || log "unpack.socket already disabled or doesn't exist."
systemctl disable unpack-corrosion.service || log "unpack-corrosion.service already disabled or doesn't exist."
log "✓ Systemd services stopped."

log "⏳ Removing systemd service files..."
rm -fv "${INSTALL_SYSTEMD_DIR}/unpack.service"
rm -fv "${INSTALL_SYSTEMD_DIR}/unpack.socket"
# TODO: remove unpack-corrosion.service handling in 0.22 once pre-0.20 systemd installs are gone.
rm -fv "${INSTALL_SYSTEMD_DIR}/unpack-corrosion.service"
systemctl daemon-reload
log "✓ Systemd service files removed."

log "⏳ Removing binaries..."
rm -fv "${INSTALL_BIN_DIR}/unpackd"
# TODO: remove unpack-corrosion binary handling in 0.22 once pre-0.20 systemd installs are gone.
rm -fv "${INSTALL_BIN_DIR}/unpack-corrosion"
log "✓ Binaries removed."

log "⏳ Removing unpackd-managed corrosion Docker container..."
if command -v docker &> /dev/null; then
    if docker inspect unpack-corrosion &> /dev/null; then
        docker rm -fv unpack-corrosion || log "Failed to remove unpack-corrosion container."
        log "✓ unpack-corrosion container removed."
    else
        log "unpack-corrosion container not found."
    fi
else
    log "Docker CLI not found, skipping unpack-corrosion container cleanup."
fi

log "⏳ Removing data and run directories..."
rm -rfv "${UNPACK_DATA_DIR}"
rm -rfv "${UNPACK_RUN_DIR}"
log "✓ Data and run directories removed."

log "⏳ Removing Linux user and group..."
if id "${UNPACK_USER}" &> /dev/null; then
    userdel "${UNPACK_USER}" || error "Failed to remove user ${UNPACK_USER}, it may still be used by other processes."
    log "✓ Linux user '${UNPACK_USER}' removed."
else
    log "Linux user '${UNPACK_USER}' does not exist."
fi

# Check if the group still exists (other users may be using it).
if getent group "${UNPACK_USER}" &> /dev/null; then
    groupdel "${UNPACK_USER}" || error "Failed to remove group ${UNPACK_USER}, it may still be used by other processes or users."
    log "✓ Linux group '${UNPACK_USER}' removed."
else
    log "Linux group '${UNPACK_USER}' does not exist or was already removed."
fi

log "⏳ Looking for Docker containers and network created by Unpack..."
if command -v docker &> /dev/null; then
    unpack_containers=$(docker ps -a --filter "label=unpack.managed" -q)
    if [ -n "${unpack_containers}" ]; then
        log "Found $(echo "${unpack_containers}" | wc -w) Unpack managed containers."
        log "⏳ Stopping Unpack managed containers..."
        echo "${unpack_containers}" | xargs docker stop || error "Failed to stop Unpack managed containers."
        log "⏳ Removing Unpack managed containers..."
        echo "${unpack_containers}" | xargs docker rm || error "Failed to remove Unpack managed containers."
        log "✓ Unpack managed containers stopped and removed."
    else
        log "No Unpack managed containers found."
    fi

    unpack_network=$(docker network ls --filter "name=unpack" -q)
    if [ -n "${unpack_network}" ]; then
        log "⏳ Removing Docker network unpack..."
        docker network rm unpack || error "Failed to remove Docker network unpack."
        log "✓ Docker network unpack removed."
    else
        log "Docker network unpack not found."
    fi
else
    log "Docker CLI not found, skipping Docker container and network cleanup."
fi

log "⏳ Removing WireGuard interface unpack..."
if ip link show unpack &> /dev/null; then
    ip link delete unpack
    log "✓ WireGuard interface unpack removed."
else
    log "WireGuard interface unpack not found."
fi

log "⏳ Removing uninstall script..."
rm -fv "${INSTALL_BIN_DIR}/unpack-uninstall"
log "✓ Uninstall script removed."

echo
log "✅ Unpack has been uninstalled successfully!"
log "Note: Docker installation was preserved. If you want to completely remove Docker as well, \
follow https://docs.docker.com/engine/install/ubuntu/#uninstall-docker-engine"
