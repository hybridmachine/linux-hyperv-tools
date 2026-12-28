#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Boots a distribution's complete cloud image in QEMU, sets up a folder with
# hvmount --boot, restarts the system and checks that everything still works.
#
#   test/vm/distro.sh IMAGE
#
# IMAGE is a qcow2 cloud image that runs cloud-init, such as AlmaLinux's
# "GenericCloud" or Ubuntu's "cloudimg". It is not modified. The system runs as
# shipped, so SELinux is enforcing where that is the default.
#
# Needs go, qemu-system-x86_64, qemu-img and genisoimage. Without KVM this takes
# several minutes. Set VM_LOG to keep the complete console output in that file.
set -eu
[ $# -eq 1 ] || { sed -n '4,15s/^# \{0,1\}//p' "$0"; exit 2; }
image=$(realpath "$1")
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
log=${VM_LOG:-$work/log}
seed=$work/seed
mkdir "$seed"
(cd "$here/../.." && CGO_ENABLED=0 go build -o "$seed/" ./cmd/hvmount ./test/devserver)
cp "$here/distro-guest.sh" "$seed/hvtest"
echo "instance-id: hvtest" >"$seed/meta-data"
cat >"$seed/user-data" <<'EOF'
#cloud-config
runcmd:
  - [sh, -c, "mkdir -p /run/seed && mount -o ro /dev/disk/by-label/cidata /run/seed && sh /run/seed/hvtest setup"]
EOF
genisoimage -quiet -output "$work/seed.iso" -volid cidata -joliet -rock "$seed"
qemu-img create -q -f qcow2 -F qcow2 -b "$image" "$work/disk.qcow2"

accel=tcg
if [ -w /dev/kvm ]; then accel=kvm; fi
timeout "${VM_TIMEOUT:-900}" qemu-system-x86_64 -accel $accel -cpu max -m 2048 -smp 2 -display none -monitor none \
	-serial stdio -nic user,restrict=on -drive "file=$work/disk.qcow2,if=virtio" \
	-drive "file=$work/seed.iso,media=cdrom,readonly=on" </dev/null | tr -d '\r' | tee "$log" |
	grep --line-buffered -aE '^(ok|FAIL|note|RESULT|  \|)|Kernel panic' || true
grep -aq '^RESULT pass' "$log" || {
	echo "--- last console output"
	tail -n 40 "$log"
	exit 1
}
