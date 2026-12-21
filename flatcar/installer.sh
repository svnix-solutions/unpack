#!/bin/bash
# Unpack's Flatcar installer. It runs in memory on Flatcar's PXE image, on the primary console, and installs Flatcar
# to a disk with the machine's Ignition config, which the machine joins the cluster with on its first boot.
#
# The kernel command line gives:
#   unpack.boot=https://HOST  where the cluster serves the boot files (the hook hostname);
#   unpack.code=XXXX-XXXX     the install code. Without it, the installer asks for one.
set -uo pipefail

STICK=UNPACK-INSTALL # the USB installer image's partition name: its disk is never offered
WORK=/run/unpack-installer
mkdir -p "$WORK"

arg() { tr ' ' '\n' </proc/cmdline | sed -n "s/^$1=//p" | tail -1; }
say() { printf '%s\n' "$*"; }
log() { logger -t unpack-installer -- "$*"; }

BOOT=$(arg unpack.boot)
CODE=$(arg unpack.code)
case $(uname -m) in
  x86_64) ARCH=amd64 BOARD=amd64-usr ;;
  aarch64) ARCH=arm64 BOARD=arm64-usr ;;
  *) ARCH=$(uname -m) BOARD= ;;
esac

# report STATE MESSAGE: tell the cluster how the install goes. Failures to report don't stop the install.
report() {
  [ -n "${CODE:-}" ] || return 0
  curl -fsS -m 20 -o /dev/null -X POST --data-urlencode "state=$1" --data-urlencode "message=${2:0:300}" \
    "$BOOT/boot/report?code=$CODE" 2>/dev/null || log "Couldn't report $1 to the cluster."
}

# stop MESSAGE: report the failure and wait, so the message stays on the screen.
stop() {
  say "" "Install stopped: $1"
  log "Install stopped: $1"
  report failed "$1"
  say "" "Fix it, then reboot to try again. Press Enter for a shell."
  read -r _
  exec /bin/bash -l
}

ask() { # ask PROMPT: read a line from the person at the machine. Fails when the console closes.
  local reply
  read -r -p "$1" reply || return 1
  printf '%s' "$reply"
}
closed() { stop "the console closed"; }

normalize() { tr '[:lower:]' '[:upper:]' | tr -cd 'A-Z0-9' | sed -E 's/^(.{4})(.{4})$/\1-\2/'; }

say "" "Unpack: install Flatcar and join a cluster" ""
[ -n "$BOOT" ] || stop "the kernel command line has no unpack.boot= address"
[ -n "$BOARD" ] || stop "$ARCH isn't a supported architecture"

say "Waiting for the network..."
for _ in $(seq 60); do
  curl -fsS -m 5 -o /dev/null "$BOOT/boot/installer.ign" 2>/dev/null && break
  sleep 2
done

# Fetch the machine's config. The answer's headers say what to show and do.
while :; do
  if [ -z "$CODE" ]; then
    CODE=$(ask "Install code (from the cluster's Add machines page): " | normalize) || closed
    [ -n "$CODE" ] || continue
  fi
  status=$(curl -sS -m 30 -o "$WORK/node.ign" -D "$WORK/headers" -w '%{http_code}' \
    "$BOOT/boot/config?code=$CODE&arch=$ARCH" 2>"$WORK/curl.err")
  case $status in
    200) break ;;
    404) say "That code isn't known, or was revoked." ;;
    410) say "That code has expired or is used up: make a new one." ;;
    429) say "Too many wrong codes from this network: wait an hour." ;;
    000) say "Can't reach $BOOT: $(cat "$WORK/curl.err")" ;;
    *) say "The cluster answered $status: $(cat "$WORK/node.ign" 2>/dev/null | head -c 300)" ;;
  esac
  if [ -n "$(arg unpack.code)" ] && [ "$CODE" = "$(arg unpack.code)" ] && [ "$status" != 000 ]; then
    stop "the code on the kernel command line was refused ($status)"
  fi
  CODE=
  sleep 2
done
header() { sed -n "s/^$1: //Ip" "$WORK/headers" | tr -d '\r' | tail -1; }
CLUSTER=$(header X-Unpack-Cluster)
NAME=$(header X-Unpack-Name)
CHANNEL=$(header X-Unpack-Channel)
DISK=$(header X-Unpack-Disk)
WIPE=$(header X-Unpack-Wipe)
[ -n "$CHANNEL" ] || CHANNEL=stable

say "" "This machine will join the cluster: ${CLUSTER:-(unnamed)}${NAME:+, as $NAME}" "Flatcar channel: $CHANNEL"

# Disks to offer: whole disks, never the installer's own USB stick.
disks() {
  lsblk -dpno NAME,TYPE,RO | awk '$2=="disk" && $3=="0" {print $1}' | while read -r d; do
    lsblk -no PARTLABEL "$d" 2>/dev/null | grep -qx "$STICK" || echo "$d"
  done
}
describe() { lsblk -dno SIZE,MODEL "$1" | sed 's/  */ /g; s/^ //'; }
in_use() { # in_use DISK: partitions or a filesystem signature
  [ "$(lsblk -no NAME "$1" | wc -l)" -gt 1 ] || [ -n "$(wipefs --noheadings "$1" 2>/dev/null)" ]
}

if [ -n "$DISK" ]; then
  # Unattended: the code names the disk.
  [ -b "$DISK" ] || stop "the code's disk $DISK doesn't exist on this machine"
  disks | grep -qx "$DISK" || stop "the code's disk $DISK is the installer's own, or read-only"
  if in_use "$DISK" && [ "$WIPE" != true ]; then
    stop "$DISK isn't empty, and the code doesn't allow wiping it"
  fi
  say "Installing to $DISK ($(describe "$DISK")), as the code says."
else
  ans=$(ask "Is that the right cluster? [y/N] ") || closed
  case $ans in y | Y | yes | Yes) ;; *) stop "the cluster wasn't confirmed" ;; esac
  mapfile -t list < <(disks)
  [ ${#list[@]} -gt 0 ] || stop "this machine has no disk to install to"
  while :; do
    say "" "Disks:"
    for i in "${!list[@]}"; do
      d=${list[$i]}
      mark=empty
      in_use "$d" && mark="HAS DATA: $(lsblk -no NAME "$d" | tail -n +2 | wc -l | tr -d ' ') partitions"
      say "  $((i + 1))) $d  $(describe "$d")  [$mark]"
    done
    n=$(ask "Install to which disk? [1-${#list[@]}] ") || closed
    if [[ $n =~ ^[0-9]+$ ]] && [ "$n" -ge 1 ] && [ "$n" -le ${#list[@]} ]; then
      DISK=${list[$((n - 1))]}
      break
    fi
  done
  if in_use "$DISK"; then
    say "" "$DISK has data. Installing erases ALL of it."
    ans=$(ask "Type wipe to erase it: ") || closed
    [ "$ans" = wipe ] || stop "$DISK wasn't wiped"
  else
    ans=$(ask "Install to $DISK? [y/N] ") || closed
    case $ans in y | Y | yes | Yes) ;; *) stop "the disk wasn't confirmed" ;; esac
  fi
fi

report installing "installing Flatcar $CHANNEL to $DISK"
log "Installing Flatcar $CHANNEL to $DISK."
if ! flatcar-install -d "$DISK" -C "$CHANNEL" -B "$BOARD" -i "$WORK/node.ign" 2>&1 | tee "$WORK/install.log"; then
  stop "flatcar-install failed: $(tail -3 "$WORK/install.log" | tr '\n' ' ')"
fi
report installed "installed Flatcar $CHANNEL to $DISK"
say "" "Installed. The machine restarts in 10 seconds and joins the cluster on its first boot."
say "Remove the USB stick, if it booted from one."
log "Installed, rebooting."
sleep 10
systemctl reboot
