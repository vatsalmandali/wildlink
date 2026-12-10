//go:build windows

package main

// Remote install from the admin's PC to another Windows PC, the way IT tools do it:
// sign in to the PC's admin share with its password, copy the installer over, and
// have the PC's own Service Control Manager start it silently as SYSTEM.
//
// Windows only allows this with an administrator account on that PC, and on PCs
// that aren't in a company domain it also needs "remote admin" (file sharing,
// Private network) allowed there. When it isn't, the error says so plainly and
// the install link is the way in.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const pushAvailable = true

var (
	mpr                     = syscall.NewLazyDLL("mpr.dll")
	pWNetAddConnection2W    = mpr.NewProc("WNetAddConnection2W")
	pWNetCancelConnection2W = mpr.NewProc("WNetCancelConnection2W")
	advapi32                = syscall.NewLazyDLL("advapi32.dll")
	pOpenSCManagerW         = advapi32.NewProc("OpenSCManagerW")
	pCreateServiceW         = advapi32.NewProc("CreateServiceW")
	pOpenServiceW           = advapi32.NewProc("OpenServiceW")
	pStartServiceW          = advapi32.NewProc("StartServiceW")
	pDeleteService          = advapi32.NewProc("DeleteService")
	pCloseServiceHandle     = advapi32.NewProc("CloseServiceHandle")
)

type netResource struct {
	dwScope, dwType, dwDisplayType, dwUsage          uint32
	lpLocalName, lpRemoteName, lpComment, lpProvider *uint16
}

func u16(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }

func wnetConnect(remote, user, pass string) syscall.Errno {
	nr := netResource{dwType: 1 /* RESOURCETYPE_DISK */, lpRemoteName: u16(remote)}
	r, _, _ := pWNetAddConnection2W.Call(uintptr(unsafe.Pointer(&nr)), uintptr(unsafe.Pointer(u16(pass))), uintptr(unsafe.Pointer(u16(user))), 0)
	return syscall.Errno(r)
}

func wnetCancel(remote string) {
	pWNetCancelConnection2W.Call(uintptr(unsafe.Pointer(u16(remote))), 0, 1)
}

// pushError explains a Windows error code in plain words.
func pushError(code syscall.Errno, ip string) error {
	switch code {
	case 5:
		return errors.New("access denied: that PC doesn't allow remote installs for this account. On PCs that aren't in a company domain, Windows blocks this unless remote admin is switched on there. Open the install link on that PC instead")
	case 53, 51, 67, 1222:
		return fmt.Errorf("couldn't reach %s's admin share: file sharing is off or blocked by its firewall (usual when its network is set to Public). Open the install link on that PC instead", ip)
	case 86, 1326:
		return errors.New("wrong username or password for that PC. Use an administrator account on that PC (for a Microsoft account, its email address)")
	case 1327:
		return errors.New("Windows won't accept this account over the network (accounts without a password can't sign in remotely)")
	case 1331:
		return errors.New("that account is disabled on the PC")
	case 1909:
		return errors.New("that account is locked on the PC after too many wrong passwords. Wait and try again")
	case 1385:
		return errors.New("that account isn't allowed to sign in over the network on that PC")
	case 1219:
		return errors.New("this PC is already connected to that one with a different account. Restart this PC and try again")
	}
	return fmt.Errorf("Windows error %d: %v", uint32(code), code)
}

// pushInstall installs Wild Link on the Windows PC at ip. step reports progress.
func pushInstall(ip, hostname, user, pass, setupPath string, step func(string)) error {
	share := `\\` + ip + `\ADMIN$`
	users := []string{user}
	if !strings.ContainsAny(user, `\@`) {
		users = nil
		if hostname != "" && !strings.Contains(hostname, ".") {
			users = append(users, hostname+`\`+user)
		}
		users = append(users, user, ip+`\`+user)
	}
	step("Signing in to " + ip)
	var code syscall.Errno = 1
	for _, u := range users {
		code = wnetConnect(share, u, pass)
		if code == 1219 { // an old connection to this PC is in the way
			wnetCancel(share)
			wnetCancel(`\\` + ip + `\IPC$`)
			code = wnetConnect(share, u, pass)
		}
		if code == 0 || (code != 86 && code != 1326) {
			break
		}
	}
	if code != 0 {
		return pushError(code, ip)
	}
	defer wnetCancel(share)

	step("Copying the installer")
	dst := share + `\Temp\WildLink-Setup.exe`
	if err := copyFile(setupPath, dst); err != nil {
		return fmt.Errorf("couldn't copy the installer: %v", err)
	}

	step("Starting the installer")
	scm, _, e := pOpenSCManagerW.Call(uintptr(unsafe.Pointer(u16(`\\`+ip))), 0, 0x0001|0x0002)
	if scm == 0 {
		return pushError(e.(syscall.Errno), ip)
	}
	defer pCloseServiceHandle.Call(scm)
	name := u16("WildLinkSetup")
	if old, _, _ := pOpenServiceW.Call(scm, uintptr(unsafe.Pointer(name)), 0x10000 /* DELETE */); old != 0 {
		pDeleteService.Call(old)
		pCloseServiceHandle.Call(old)
		time.Sleep(time.Second)
	}
	bin := `%ComSpec% /c start "" /b "%SystemRoot%\Temp\WildLink-Setup.exe" /S`
	svc, _, e := pCreateServiceW.Call(scm, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(u16("Wild Link Setup"))),
		0xF01FF /* SERVICE_ALL_ACCESS */, 0x10 /* OWN_PROCESS */, 3 /* DEMAND_START */, 0, /* ERROR_IGNORE */
		uintptr(unsafe.Pointer(u16(bin))), 0, 0, 0, 0, 0)
	if svc == 0 {
		return pushError(e.(syscall.Errno), ip)
	}
	// cmd.exe starts the installer and exits without talking to the service manager,
	// so StartService reports a timeout or an early exit. The installer is running anyway.
	pStartServiceW.Call(svc, 0, 0)
	pDeleteService.Call(svc)
	pCloseServiceHandle.Call(svc)

	step("Installing (usually under a minute)")
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(3 * time.Second)
		if st := remoteAgentStatus(ip, 2*time.Second); st != nil {
			os.Remove(dst)
			return nil
		}
	}
	os.Remove(dst)
	return errors.New("the installer was started, but Wild Link hasn't answered yet. If that PC's firewall is strict, check it there")
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
