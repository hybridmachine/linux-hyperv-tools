#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Runs inside the system started by distro.sh: once from cloud-init to install
# everything, then as a service on each of two boots.
state=/var/lib/hvtest
target='/mnt/my share 100% $HOME'

if [ "${1:-}" = setup ]; then
	seed=$(dirname "$0")
	# The way the README says to install it.
	install "$seed/hvmount" /usr/local/bin/hvmount
	install "$seed/devserver" "$seed/hvtest" /usr/local/bin/
	mkdir -p $state /srv/share /var/log/journal "$target" /mnt/second /mnt/plain
	echo 0 >$state/delay
	echo hello >/srv/share/file
	echo vsock_loopback >/etc/modules-load.d/hvtest.conf
	modprobe vsock_loopback
	# Stands in for hvshare on Windows.
	cat >/etc/systemd/system/hvhost.service <<'EOF'
[Service]
ExecStart=/bin/sh -c 'sleep $(cat /var/lib/hvtest/delay); exec /usr/local/bin/devserver --listen vsock:7 --write /srv/share'
[Install]
WantedBy=multi-user.target
EOF
	cat >/etc/systemd/system/hvtest.service <<'EOF'
[Service]
ExecStart=/usr/local/bin/hvtest
[Install]
WantedBy=multi-user.target
EOF
	# Keep the log of the first boot.
	systemd-tmpfiles --create --prefix /var/log/journal
	systemctl restart systemd-journald
	journalctl --flush
	systemctl daemon-reload
	systemctl enable hvhost hvtest
	systemctl start --no-block hvhost hvtest
	exit
fi

failed=0
out=/run/hvtest.out
# Opened anew each time, because the login prompt disconnects whatever has the
# console open when it starts. Boot messages may have left a line unfinished.
say() { printf '\n%s\n' "$*" >/dev/ttyS0; }
show() { sed 's/^/  | /' >/dev/ttyS0; }
check() { # description, command...
	what=$1
	shift
	if "$@" >$out 2>&1; then say "ok   $what"; else
		say "FAIL $what"
		tail -n 8 $out | show
		failed=1
	fi
}
refuse() {
	what=$1
	shift
	if "$@" >$out 2>&1; then
		say "FAIL $what: succeeded but should not have"
		failed=1
	else say "ok   $what"; fi
}
within() { # seconds, command...
	end=$(($(cut -d. -f1 /proc/uptime) + $1))
	shift
	until "$@"; do
		[ "$(cut -d. -f1 /proc/uptime)" -lt $end ] || return 1
		sleep 0.5
	done
}
has() { case $1 in *"$2"*) ;; *) echo "got: $1"; false ;; esac }
reads() { [ "$(cat "$1/file")" = hello ]; }
mounted() { mountpoint -q "$1"; }
unmounted() { ! mountpoint -q "$1"; }
status() { [ "$(systemctl show -p "$1" "$unit" | cut -d= -f2-)" = "$2" ]; }
nobody() { setpriv --reuid 65534 --regid 65534 --clear-groups "$@"; }
boot() { /usr/local/bin/hvmount --boot --cid 1 --port 7 --uid 1000 --gid 1000 "$@"; }
unit="hvmount-$(systemd-escape --path "$target").service"

# Anything SELinux blocked, on this boot, for the programs under test.
denials() {
	{ journalctl -b --no-pager -o cat; cat /var/log/audit/audit.log 2>/dev/null; } |
		grep -aE 'avc: +denied' | grep -aE 'comm="(hvmount|devserver|modprobe)"|hvshare|fusefs|9p' | sort -u | head -n 5
}
none() { [ -z "$1" ] || { echo "$1"; false; }; }
finish() {
	if [ $failed = 0 ]; then say "RESULT pass"; else
		say "RESULT fail"
		{ systemctl status --no-pager "$unit"; journalctl -b --no-pager -u "$unit" -u hvhost | tail -n 25; } 2>&1 | show
	fi
	sync
	systemctl poweroff
	exit
}

. /etc/os-release
if [ ! -e $state/restarted ]; then
	say "note $PRETTY_NAME, kernel $(uname -r), $(systemctl --version | head -n 1), SELinux $(getenforce 2>/dev/null || echo not present)"
	check "the host stand-in runs" within 30 systemctl is-active hvhost
	sleep 2

	install /usr/local/bin/hvmount /tmp/hvmount
	refuse "a copy that others could replace is refused" /tmp/hvmount --boot "$target"
	check "and says how to install it" has "$(cat $out)" "sudo install"
	refuse "--no-boot on a folder that is not set up" /usr/local/bin/hvmount --no-boot "$target"

	check "--boot mounts at once" boot "$target"
	say "note $(cat $out)"
	check "and says so" has "$(cat $out)" "now and at every boot"
	check "read" reads "$target"
	check "write" sh -c 'echo x >"$1/new" && [ "$(cat /srv/share/new)" = x ]' - "$target"
	check "another user can read" nobody cat "$target/file"
	refuse "another user cannot write" nobody sh -c 'echo x >"$1/other"' - "$target"
	check "service is active" status ActiveState active
	check "systemd finds nothing wrong with the service" sh -c 'o=$(systemd-analyze verify "$1" 2>&1 | grep -F hvmount); echo "$o"; [ -z "$o" ]' - "/etc/systemd/system/$unit"

	check "--boot again changes the options" boot --read-only "$target"
	refuse "now read-only" touch "$target/ro"
	check "and back" boot "$target"
	check "now writable" touch "$target/rw"

	check "unmounting by hand works" umount "$target"
	check "and stops the service" within 10 status ActiveState inactive
	check "without an error" status Result success
	check "starting the service mounts again" systemctl start "$unit"
	check "read again" reads "$target"

	check "set up a second folder" boot /mnt/second
	check "remove it" /usr/local/bin/hvmount --no-boot /mnt/second
	check "it is unmounted" unmounted /mnt/second
	check "its service is gone" sh -c '! ls /etc/systemd/system/*/hvmount-mnt-second* /etc/systemd/system/hvmount-mnt-second*'

	check "mounting without --boot" /usr/local/bin/hvmount --cid 1 --port 7 /mnt/plain
	say "note $(cat $out)"
	check "read there" reads /mnt/plain
	check "unmount there" umount /mnt/plain
	check "SELinux blocked nothing" none "$(denials)"

	# Next time, the host turns up long after the system has started.
	echo 45 >$state/delay
	touch $state/restarted
	[ $failed = 0 ] || finish
	say "note restarting"
	systemctl reboot
	exit
fi

say "note second boot, after $(cut -d. -f1 /proc/uptime) s"
check "the previous shutdown stopped the service cleanly" sh -c \
	'journalctl -b -1 --no-pager -o cat -u "$1" >/run/prev; tail -n 5 /run/prev; grep -q Stopped /run/prev && ! grep -qiE "timed out|failed|killing" /run/prev' - "$unit"
check "service started by itself" within 60 status ActiveState active
check "it waits for the host" within 10 status StatusText "Waiting for the host"
check "startup finishes without the host" within 60 systemctl is-active multi-user.target
check "the host is indeed still missing" unmounted "$target"
check "mounted once the host appears" within 90 mounted "$target"
check "read" reads "$target"
check "started before users can log in" sh -c '
	t() { systemctl show -p ActiveEnterTimestampMonotonic "$1" | cut -d= -f2; }
	echo "$(t "$1") $(t systemd-user-sessions)"; [ "$(t "$1")" -lt "$(t systemd-user-sessions)" ]' - "$unit"

echo 5 >$state/delay
systemctl restart hvhost
check "a lost host gives errors" within 5 sh -c '! ls "$1"' - "$target"
check "mounted again once the host is back" within 60 reads "$target"
systemctl kill -s KILL "$unit"
check "recovers after being killed" within 60 sh -c 'sleep 3; systemctl is-active "$1" && [ "$(cat "$2/file")" = hello ]' - "$unit" "$target"
check "SELinux blocked nothing" none "$(denials)"
check "--no-boot" /usr/local/bin/hvmount --no-boot "$target"
check "unmounted" unmounted "$target"
finish
