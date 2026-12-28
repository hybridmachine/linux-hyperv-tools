#!/bin/busybox sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Runs as PID 1 inside the test VM. See run.sh.
/bin/busybox --install -s /bin
export PATH=/bin
mount -t proc proc /proc
mount -t sysfs sys /sys
mount -t devtmpfs dev /dev
mount -t tmpfs tmp /srv
mount -t tmpfs tmp /tmp
echo "KERNEL $(uname -r)"
modprobe vsock_loopback

failed=0
up() { cut -d. -f1 /proc/uptime; }
last=0
took() { now=$(up); spent=$((now - last)); last=$now; }
check() { # description, command...
	what=$1
	shift
	if "$@" >/tmp/out 2>&1; then
		took
		echo "ok   $what (${spent}s)"
	else
		echo "FAIL $what: $(tail -n 3 /tmp/out | tr '\n' ' ')"
		failed=1
	fi
}
refuse() { # description, command... that must fail
	what=$1
	shift
	if "$@" >/tmp/out 2>&1; then
		echo "FAIL $what: succeeded but should not have"
		failed=1
	else
		echo "ok   $what"
	fi
}
is() { [ "$1" = "$2" ] || { echo "got '$1', want '$2'"; false; }; }
has() { case $1 in *"$2"*) ;; *) echo "got '$1', want '$2'"; false ;; esac }
serve() { # port, options...
	port=$1
	shift
	devserver --listen "vsock:$port" "$@" >>/tmp/server.log 2>&1 &
	server=$!
	sleep 1
}
finish() {
	echo "note finished after $(up) s"
	if [ $failed = 0 ]; then echo "RESULT pass"; else
		echo "RESULT fail"
		tail -n 20 /tmp/server.log /tmp/svc.log
		dmesg | tail -n 20
	fi
	poweroff -f
}

mkdir -p /srv/ro/dir /srv/rw /mnt/ro /mnt/rw
echo hello >/srv/ro/file
serve 1 /srv/ro
serve 2 --write /srv/rw
rwserver=$server
# The kernel hands unknown command line settings to init as variables.
G="hvmount --cid 1 --driver ${hvdriver:-auto} --cache ${hvcache:-mmap}"

refuse "clear failure when nothing is listening" $G --port 99 /mnt/ro
check "error message says what to check" has "$(cat /tmp/out)" "hvshare serve"

# Read-only share
check "mount read-only share" $G --port 1 --uid 1000 --gid 1000 /mnt/ro
echo "note $(cat /tmp/out)"
grep -qE ' /mnt/ro (9p|fuse.hvshare) ' /proc/mounts || finish
refuse "refuses to stack a second mount" $G --port 1 /mnt/ro
check "read file" is "$(cat /mnt/ro/file)" hello
check "files belong to the chosen user" is "$(stat -c %u:%g /mnt/ro/file)" 1000:1000
refuse "write refused" sh -c 'echo x >/mnt/ro/file'
mount -o remount,rw /mnt/ro 2>/dev/null
refuse "write still refused after the guest remounts read-write" sh -c 'echo x >/mnt/ro/file'
check "host file untouched" is "$(cat /srv/ro/file)" hello

check "unmount read-only share" umount /mnt/ro
check "guest can choose read-only itself" $G --port 2 --read-only /mnt/ro
refuse "write refused by the guest's own choice" sh -c 'echo x >/mnt/ro/file'

# Read-write share
check "mount read-write share" $G --port 2 /mnt/rw
cd /mnt/rw
check "create and append" sh -c 'echo one >f; echo two >>f'
check "host sees the content" is "$(cat /srv/rw/f | tr '\n' ,)" one,two,
check "overwrite shorter" sh -c 'echo x >f'
check "host sees the truncation" is "$(cat /srv/rw/f)" x
check "nested folders" mkdir -p a/b/c
check "rename" mv f a/b/g
check "rename over an existing file" sh -c 'echo new >h; mv h a/b/g; [ "$(cat a/b/g)" = new ]'
check "find sees folders by type" is "$(find . -type d | sort | tr '\n' ,)" .,./a,./a/b,./a/b/c,
check "touch sets the time" sh -c 'touch -d "2020-01-02 03:04:05" a/b/g; [ "$(stat -c %Y /srv/rw/a/b/g)" = "$(stat -c %Y a/b/g)" ] && [ "$(date -d @$(stat -c %Y a/b/g) +%Y)" = 2020 ]'
check "relative symlink" sh -c 'ln -s a/b/g link; [ "$(cat link)" = new ]'
refuse "symlink out of the share refused" ln -s ../../etc/passwd bad
check "hard link" ln a/b/g hard
for p in lock mmap deleted append; do check "probe: $p" fsprobe $p /mnt/rw; done
check "disk space" sh -c 'df /mnt/rw | grep -q hvshare'
check "delete tree" rm -rf a link hard
check "folder is empty" is "$(ls -A /srv/rw)" ""

dd if=/dev/urandom of=/tmp/big bs=1M count=8 2>/dev/null
check "copy 8 MB in" cp /tmp/big big
check "8 MB intact on the host" cmp /tmp/big /srv/rw/big
check "8 MB intact when read back" cmp /tmp/big big
check "100 small files" sh -c 'mkdir m; i=0; while [ $i -lt 100 ]; do echo $i >m/$i; i=$((i+1)); done; [ "$(ls m | wc -l)" = 100 ]'
check "small file contents" is "$(cat m/* | sort -n | tail -n 1)" 99
check "parallel writers" sh -c 'for i in 1 2 3 4; do cp /tmp/big p$i & done; wait; for i in 1 2 3 4; do cmp /tmp/big /srv/rw/p$i || exit 1; done'

echo "note data tests done after $(up) s"

# Changes made on the host must show up in the guest.
echo old >/srv/rw/live
cat live >/dev/null
echo "new and longer" >/srv/rw/live
check "guest sees a host edit" is "$(cat live)" "new and longer"
echo "NEW and longer" >/srv/rw/live
check "guest sees a same-size host edit" is "$(cat live)" "NEW and longer"
rm /srv/rw/live
refuse "guest sees a host delete" cat live

# The host helper going away must give errors, not stuck processes or files that
# look shorter than they are.
cd /
exec 5</mnt/rw/big
dd bs=4k count=1 of=/dev/null <&5 2>/dev/null
kill -9 $rwserver
sleep 1
refuse "reading on after the helper dies is an error" cat <&5
exec 5<&-
timeout 10 ls /mnt/rw >/tmp/out 2>&1
code=$?
check "access fails promptly after the helper dies" [ $code -ne 0 -a $code -ne 143 -a $code -ne 124 ]
refuse "mounting over a dead mount is refused" $G --port 2 /mnt/rw
check "and says to unmount first" has "$(cat /tmp/out)" "first run: umount /mnt/rw"
check "unmount after the helper dies" umount /mnt/rw
serve 2 --write /srv/rw
check "mount again after the helper restarts" $G --port 2 /mnt/rw
check "unmount" umount /mnt/rw
umount /mnt/ro

# --service keeps the folder mounted, whatever happens to the host.
within() { # seconds, command...
	end=$(($(up) + $1))
	shift
	until "$@" 2>/dev/null; do
		[ "$(up)" -lt $end ] || { tail -n 5 /tmp/svc.log; return 1; }
		sleep 0.2
	done
}
startsvc() {
	$G --service --port 3 /mnt/svc 2>/tmp/svc.log &
	svc=$!
}
svcfile() { [ "$(cat /mnt/svc/f)" = "$1" ]; }
svcmounts() { grep -c ' /mnt/svc ' /proc/mounts; }
mkdir -p /srv/svc /mnt/svc
echo one >/srv/svc/f
startsvc
check "service waits for a host that is not there" within 15 grep -q "Waiting for the host" /tmp/svc.log
serve 3 --write /srv/svc
svcserver=$server
check "service mounts when the host appears" within 20 svcfile one
exec 5</mnt/svc/f
kill -9 $svcserver
check "service notices a lost host" within 5 grep -q "Lost the connection" /tmp/svc.log
refuse "folder gives errors instead of looking empty" ls /mnt/svc
refuse "nothing can be written locally by mistake" sh -c 'echo x >/mnt/svc/stray'
echo two >/srv/svc/f
serve 3 --write /srv/svc
check "service reconnects with a file still open" within 20 svcfile two
check "only one mount remains" is "$(svcmounts)" 1
refuse "a file opened before the interruption gives errors" cat <&5
exec 5<&-
check "service can write after reconnecting" sh -c 'echo w >/mnt/svc/w; [ "$(cat /srv/svc/w)" = w ]'
kill -9 $svc
wait $svc 2>/dev/null
startsvc
check "service recovers after being killed" within 10 grep -q "^Mounted" /tmp/svc.log
check "and leaves one working mount" sh -c '[ "$(grep -c " /mnt/svc " /proc/mounts)" = 1 ] && cat /mnt/svc/f'
kill $svc
wait $svc
check "service stops cleanly" is $? 0
check "and unmounts" is "$(svcmounts)" 0
startsvc
within 10 grep -q "^Mounted" /tmp/svc.log
umount /mnt/svc
check "unmounting by hand ends the service" within 5 sh -c "! kill -0 $svc"
wait $svc
check "without an error" is $? 0

sleep 1
check "nothing left running after unmounting" is "$(pidof hvmount)" ""
check "no stuck processes" is "$(ps -o stat,comm | grep '^D' | grep -v kworker)" ""
finish
