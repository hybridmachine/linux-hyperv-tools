# linux-hyperv-tools

Tools that make Linux virtual machines on Hyper-V easier to live with.

- **Shared folders** (prototype): use a Windows folder as a mount point in the guest.
- **Clipboard**: planned.

Host and guest talk over a Hyper-V socket, so there is no network share, IP
address, firewall rule or Windows password involved.

> **Status:** the pieces are tested separately (see [Testing](#testing)), but
> this has not yet been run on a real Hyper-V host.

## Share a folder

Build both programs with Go 1.26 or later, from a Linux shell:

```sh
GOOS=windows go build -o bin/hvshare.exe ./cmd/hvshare
GOOS=linux CGO_ENABLED=0 go build -o bin/hvmount ./cmd/hvmount
```

**On Windows**, once, from an administrator terminal:

```powershell
hvshare register
```

Then start sharing. Leave this running, and press Ctrl+C to stop:

```powershell
hvshare serve --vm "Ubuntu" C:\Users\me\src
```

The guest can only read. Add `--write` before the folder to let it make changes.

**In the Linux guest:**

```sh
sudo mkdir -p /mnt/src
sudo hvmount /mnt/src
```

Files belong to the user who ran `sudo`. Unmount with `sudo umount /mnt/src`.

If `hvshare` stops, the mount returns errors until you unmount it and run
`hvmount` again.

## Which distributions work

`hvmount` is a single static binary with no package dependencies. It mounts with
the kernel's own 9P driver where there is one, and through FUSE where there is
not. It chooses by itself; `--driver 9p` or `--driver fuse` overrides that.

| Distribution | Mounts with | Tested with kernel |
|---|---|---|
| Ubuntu 22.04, 24.04, 26.04 | 9P | 5.15, 6.8, 6.17, 7.3 |
| Debian 12, 13 | 9P | 6.1, 6.12 |
| Fedora 45 | 9P | 7.2 |
| RHEL, AlmaLinux, Rocky Linux 8, 9, 10 | FUSE | AlmaLinux's 4.18, 5.14, 6.12 |
| Arch | 9P | Not tested; its kernel configuration has what is needed |
| openSUSE | Unknown | Not tested |

These tests run each distribution's kernel, not its complete system. In
particular, nothing has been tested with SELinux enforcing, which is the default
on Fedora and the Red Hat family.

With FUSE, `hvmount` keeps a process running in the background until the folder is
unmounted.

## Security

- Only the virtual machine named in `--vm` can connect, and it only sees the
  shared folder. Links and junctions that lead out of the folder are not followed.
- Read-only is enforced on Windows, so root in the guest cannot get around it.
- **The share is open to the whole guest.** Any program in the guest that can
  open a socket can reach it, whatever the permissions on the mount point.

## Limits

- One folder per port. Share another by registering and using a second `--port`.
- Linux file watchers do not notice changes made on Windows.
- Every file appears executable, and `chmod` only controls the Windows
  read-only attribute.
- Creating symlinks needs Developer Mode on Windows, and links may not point
  outside the share.
- Names that Windows cannot store, such as `a:b` or `dot.`, are refused.
- A file cannot be resized after it has been deleted while still open.
- File locks work between programs in the guest, but Windows programs do not see them.

## Testing

```sh
go test ./...
```

Run this on Windows too: some checks only mean something there.

The FUSE tests need root and are skipped otherwise.

`test/vm/run.sh` boots a real distribution kernel in QEMU and tests `hvmount`
against the server, with a local socket standing in for Hyper-V. The kernel can
come from an unpacked package, so other distributions can be tested without
installing them:

```sh
test/vm/run.sh vmlinuz-6.8.0-163-generic lib/modules/6.8.0-163-generic
```

Set `DRIVER=fuse` to test FUSE on a kernel that also has 9P.

## License

Copyright (C) 2026 the linux-hyperv-tools authors.

This is free software under the [GNU General Public License](LICENSE), version 3
or, at your option, any later version. It comes with no warranty.

The programs include libraries under the Apache 2.0, BSD and MIT licenses. Their
notices must accompany any binaries you distribute.
