// SPDX-License-Identifier: GPL-3.0-or-later

// Command hvshare runs on the Windows host and shares one folder with one
// Hyper-V virtual machine over a Hyper-V socket.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/Microsoft/go-winio"
	"github.com/Microsoft/go-winio/pkg/guid"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/hybridmachine/linux-hyperv-tools/internal/host"
	"github.com/hybridmachine/linux-hyperv-tools/internal/wire"
)

const (
	servicesKey = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Virtualization\GuestCommunicationServices`
	elementName = "linux-hyperv-tools"
)

const usage = `Share a Windows folder with a Linux virtual machine on Hyper-V.

  hvshare register                       allow guests to reach hvshare (once, as administrator)
  hvshare serve --vm NAME [--write] DIR  share DIR with one virtual machine
  hvshare unregister                     undo register (as administrator)

Folders are read-only for the guest unless --write is given.
In the guest, run: sudo hvmount /mnt/shared
`

func main() {
	log.SetFlags(log.Ltime)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet("hvshare "+cmd, flag.ExitOnError)
	port := fs.Uint("port", wire.DefaultPort, "vsock port; must match hvmount --port")
	var err error
	switch cmd {
	case "register":
		fs.Parse(args)
		err = register(uint32(*port))
	case "unregister":
		fs.Parse(args)
		err = unregister(uint32(*port))
	case "serve":
		vm := fs.String("vm", "", "name or ID of the virtual machine (required)")
		write := fs.Bool("write", false, "let the guest change files")
		fs.Parse(args)
		if *vm == "" || fs.NArg() != 1 {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		err = serve(uint32(*port), *vm, fs.Arg(0), !*write)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hvshare:", err)
		os.Exit(1)
	}
}

func serviceKey(port uint32) string {
	return servicesKey + `\` + winio.VsockServiceID(port).String()
}

func explainAccess(err error) error {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return errors.New("access denied: run this command from an administrator terminal")
	}
	return err
}

func register(port uint32) error {
	k, existed, err := registry.CreateKey(registry.LOCAL_MACHINE, serviceKey(port), registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return explainAccess(err)
	}
	defer k.Close()
	if existed {
		if owner, _, _ := k.GetStringValue("ElementName"); owner != elementName {
			return fmt.Errorf("port %d is already registered by %q; choose another with --port", port, owner)
		}
	}
	if err := k.SetStringValue("ElementName", elementName); err != nil {
		return explainAccess(err)
	}
	fmt.Printf("Registered port %d. Virtual machines that are already running may need a restart to see it.\n", port)
	return nil
}

// registered reports whether port belongs to this tool.
func registered(port uint32) (bool, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, serviceKey(port), registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer k.Close()
	owner, _, err := k.GetStringValue("ElementName")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return false, err
	}
	return owner == elementName, nil
}

func unregister(port uint32) error {
	ours, err := registered(port)
	if err != nil {
		return err
	}
	if !ours {
		return fmt.Errorf("port %d is not registered by this tool; nothing changed", port)
	}
	return explainAccess(registry.DeleteKey(registry.LOCAL_MACHINE, serviceKey(port)))
}

func serve(port uint32, vm, dir string, readOnly bool) error {
	ours, err := registered(port)
	if err != nil {
		return err
	}
	if !ours {
		return errors.New("not registered yet: run \"hvshare register\" once from an administrator terminal")
	}
	vmID, err := resolveVM(vm)
	if err != nil {
		return err
	}
	srv, err := host.New(dir, readOnly)
	if err != nil {
		return err
	}
	// Listening on the machine's own ID already limits who can connect. The
	// peer check keeps that true even if the address is ever interpreted more
	// loosely than expected.
	srv.Authorize = func(a net.Addr) error {
		if peer, ok := a.(*winio.HvsockAddr); !ok || peer.VMID != vmID {
			return errors.New("refused: not the virtual machine this folder is shared with")
		}
		return nil
	}
	l, err := winio.ListenHvsock(&winio.HvsockAddr{VMID: vmID, ServiceID: winio.VsockServiceID(port)})
	if err != nil {
		if errors.Is(err, windows.WSAEAFNOSUPPORT) {
			return errors.New("Windows has no Hyper-V socket support; is the Hyper-V feature turned on?")
		}
		if errors.Is(err, windows.WSAEACCES) {
			return fmt.Errorf("%w (try an administrator terminal, or join the Hyper-V Administrators group)", err)
		}
		return err
	}
	mode := "read-only"
	if !readOnly {
		mode = "read-write"
	}
	log.Printf("sharing %s (%s) with %s; press Ctrl+C to stop", srv.Dir(), mode, vm)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	return srv.Serve(ctx, l)
}

// resolveVM turns a virtual machine name into the ID used for addressing.
func resolveVM(vm string) (guid.GUID, error) {
	if id, err := guid.FromString(vm); err == nil {
		return id, nil
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return guid.GUID{}, err
	}
	// The name travels in the environment so it is never parsed as script.
	cmd := exec.Command(filepath.Join(sys, `WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command",
		`$ErrorActionPreference='Stop'; Get-VM | Where-Object { $_.Name -eq $env:HVSHARE_VM } | ForEach-Object { $_.Id.Guid }`)
	cmd.Env = append(os.Environ(), "HVSHARE_VM="+vm)
	out, err := cmd.Output()
	if err != nil {
		detail := err.Error()
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && len(ee.Stderr) > 0 {
			detail = strings.TrimSpace(string(ee.Stderr))
		}
		return guid.GUID{}, fmt.Errorf("could not look up virtual machine %q: %s", vm, detail)
	}
	switch ids := strings.Fields(string(out)); len(ids) {
	case 0:
		return guid.GUID{}, fmt.Errorf("no virtual machine named %q is visible to you; check the name, or run as administrator", vm)
	case 1:
		return guid.FromString(ids[0])
	default:
		return guid.GUID{}, fmt.Errorf("several virtual machines are named %q; pass one of these IDs instead: %s", vm, strings.Join(ids, ", "))
	}
}
