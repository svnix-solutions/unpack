#!/bin/bash
# This script migrates the Docker network 'unpack' on a machine that was created with unpack <0.9.0 to be compatible
# with Docker 28.2.0+. This fixes cross-machine communication for unpack service containers.
# It disconnects all containers from the network, removes the network, and then recreates it with the new configuration.
# You should run this script as root or with sudo privileges.
set -euo pipefail

# Do not recreate the network if it already has the required configuration.
TRUSTED_INTERFACES=$(docker network inspect unpack -f '{{index .Options "com.docker.network.bridge.trusted_host_interfaces"}}' 2>/dev/null)
if [ "$TRUSTED_INTERFACES" = "unpack" ]; then
    echo "Network unpack already has the required option com.docker.network.bridge.trusted_host_interfaces=unpack."
    echo "No migration needed."
    exit 0
fi

echo "Getting containers connected to Docker network unpack..."
CONTAINERS=$(docker network inspect unpack -f '{{range .Containers}}{{.Name}} {{end}}' 2>/dev/null)
if [ -z "$CONTAINERS" ]; then
    echo "No containers found connected to unpack network."
else
    echo "Found containers: $CONTAINERS"
fi

SUBNET=$(docker network inspect unpack -f '{{range .IPAM.Config}}{{.Subnet}}{{end}}' 2>/dev/null)
if [ -z "$SUBNET" ]; then
    echo "Error: Could not get subnet for Docker network unpack."
    exit 1
fi
echo "Current unpack network subnet: $SUBNET"

if [ -n "$CONTAINERS" ]; then
    echo "Disconnecting containers from unpack network..."
    for CONTAINER in $CONTAINERS; do
        echo "  Disconnecting $CONTAINER..."
        docker network disconnect unpack "$CONTAINER"
    done
fi

echo "Deleting unpack network..."
docker network rm unpack

echo "Recreating unpack network with new configuration..."
if docker network create \
    --subnet "$SUBNET" \
    --label unpack.managed \
    -o com.docker.network.bridge.trusted_host_interfaces=unpack \
    unpack;
then
    echo "Network unpack successfully recreated."
else
    echo "Error: Failed to recreate unpack network."
    exit 1
fi

if [ -n "$CONTAINERS" ]; then
    echo "Reconnecting containers to unpack network..."
    for CONTAINER in $CONTAINERS; do
        echo "  Reconnecting $CONTAINER..."
        docker network connect unpack $CONTAINER
    done
fi

echo "Restarting unpack machine daemon..."
systemctl restart unpack.service

echo "Done!"
