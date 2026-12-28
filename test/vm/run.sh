#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Boots a real distribution kernel in QEMU and tests hvmount against the
# shared-folder server, using vsock loopback in place of the Hyper-V socket.
#
#   test/vm/run.sh VMLINUZ MODULES_DIR
#
# MODULES_DIR is the directory named after the kernel version, for example
# /lib/modules/6.8.0-163-generic. Both can come from an unpacked kernel package,
# so any distribution's kernel can be tested without installing it.
#
# Set DRIVER to 9p or fuse to choose how hvmount mounts, and CACHE to test
# another --cache mode.
#
# Needs go, qemu-system-x86_64, a static busybox, cpio, depmod, and zstd or xz if
# the modules are compressed.
set -eu
[ $# -eq 2 ] || { sed -n '4,18s/^# \{0,1\}//p' "$0"; exit 2; }
kernel=$1 modules=${2%/}
version=${modules##*/}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
root=$work/root
mkdir -p "$root/bin" "$root/lib/modules/$version" "$root/proc" "$root/sys" "$root/dev" "$root/mnt" "$root/srv" "$root/tmp"

cp "$(command -v busybox)" "$root/bin/busybox"
(cd "$here/../.." && CGO_ENABLED=0 go build -o "$root/bin/" ./cmd/hvmount ./test/devserver ./test/fsprobe)
cp "$here/init.sh" "$root/init"
chmod +x "$root/init"

# Copy what the test needs plus dependencies. Missing ones may be built in.
for f in modules.order modules.builtin modules.builtin.modinfo; do
	if [ -f "$modules/$f" ]; then cp "$modules/$f" "$root/lib/modules/$version/"; fi
done
find "$modules/" -name '9p*.ko*' -o -name 'vsock.ko*' -o -name 'vsock_loopback.ko*' \
	-o -name 'vmw_vsock_virtio_transport_common.ko*' -o -name 'netfs.ko*' -o -name 'fscache.ko*' -o -name 'fuse.ko*' |
while read -r m; do
	name=$(basename "$m")
	case $name in
	*.zst) zstd -qdc "$m" >"$root/lib/modules/$version/${name%.zst}" ;;
	*.xz) xz -dc "$m" >"$root/lib/modules/$version/${name%.xz}" ;;
	*.gz) gzip -dc "$m" >"$root/lib/modules/$version/${name%.gz}" ;;
	*) cp "$m" "$root/lib/modules/$version/" ;;
	esac
done
depmod -b "$root" "$version" 2>/dev/null
(cd "$root" && find . | cpio -o -H newc --quiet | gzip -1) >"$work/initrd"

accel=tcg
if [ -w /dev/kvm ]; then accel=kvm; fi
timeout "${VM_TIMEOUT:-120}" qemu-system-x86_64 -accel $accel -cpu max -m 1024 -smp 2 -nographic -no-reboot \
	-nic none -kernel "$kernel" -initrd "$work/initrd" \
	-append "console=ttyS0 quiet loglevel=4 panic=-1 mitigations=off hvcache=${CACHE:-mmap} hvdriver=${DRIVER:-auto}" </dev/null | tr -d '\r' | tee "$work/log" |
	grep -aE '^(ok|FAIL|note|RESULT|KERNEL)|BUG|Oops|blocked for more|Kernel panic' || true
grep -aq '^RESULT pass' "$work/log" || {
	echo "--- last console output"
	tail -n 40 "$work/log"
	exit 1
}
