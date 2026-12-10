//go:build !windows

package main

import "errors"

// Remote install uses Windows' own remote-admin tools, so it is only offered when
// the admin computer is a Windows PC.
const pushAvailable = false

func pushInstall(ip, hostname, user, pass, setupPath string, step func(string)) error {
	return errors.New("remote install is only available from a Windows PC")
}
