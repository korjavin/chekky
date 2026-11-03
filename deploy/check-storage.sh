#!/bin/sh
# Read-only host preflight; run on the selected Docker host, never in the image.
set -eu
fail() { printf '%s\n' "Storage preflight failed: $1" >&2; exit 1; }
: "${CHEKKY_HOST_DATA_DIR:?set the approved existing data directory}"
: "${CHEKKY_APPROVED_MOUNT_TARGET:?set Dex-verified external mount target}"
: "${CHEKKY_MIN_FREE_BYTES:?set operator-approved capacity reserve in bytes}"
case "$CHEKKY_HOST_DATA_DIR" in /*) ;; *) fail 'data directory must be absolute' ;; esac
case "$CHEKKY_APPROVED_MOUNT_TARGET" in /*) ;; *) fail 'mount target must be absolute' ;; esac
case "$CHEKKY_MIN_FREE_BYTES" in ''|*[!0-9]*) fail 'capacity reserve must be positive integer bytes' ;; esac
[ "$CHEKKY_MIN_FREE_BYTES" -gt 0 ] || fail 'capacity reserve must be positive'
[ -d "$CHEKKY_HOST_DATA_DIR" ] || fail 'data directory is absent; no directory was created'
data=$(realpath -e -- "$CHEKKY_HOST_DATA_DIR")
approved=$(realpath -e -- "$CHEKKY_APPROVED_MOUNT_TARGET")
[ "$data" = "$CHEKKY_HOST_DATA_DIR" ] || fail 'use canonical data path without symlinks'
[ "$approved" = "$CHEKKY_APPROVED_MOUNT_TARGET" ] || fail 'use canonical mount path without symlinks'
[ "$approved" != / ] || fail 'root filesystem is not approved storage'
mount=$(findmnt -n -o TARGET --target "$data")
[ "$mount" = "$approved" ] || fail 'approved external filesystem is not mounted at the data path'
device=$(findmnt -n -o MAJ:MIN --target "$data")
root_device=$(findmnt -n -o MAJ:MIN --target /)
[ "$device" != "$root_device" ] || fail 'data is backed by the root filesystem'
options=$(findmnt -n -o OPTIONS --target "$data")
case ",$options," in *,rw,*) ;; *) fail 'filesystem is not read-write' ;; esac
[ "$(stat -c %u:%g -- "$data")" = 65532:65532 ] || fail 'data must be owned by UID:GID 65532:65532'
mode=$(stat -c %a -- "$data")
[ "$mode" = 700 ] || fail 'data directory must have mode 0700; verify ACLs separately'
available=$(df -B1 --output=avail -- "$data" | tail -n 1 | tr -d ' ')
[ "$available" -ge "$CHEKKY_MIN_FREE_BYTES" ] || fail 'free capacity is below approved reserve'
printf '%s\n' 'Storage preflight passed; confirm device identity, ACLs and reboot mount ordering before rollout.'
