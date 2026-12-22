//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func restrictTokenPath(path string, directory bool) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	inheritance := ""
	if directory {
		inheritance = "OICI"
	}
	// Protected DACL: only this service account, SYSTEM and administrators can
	// read tokens. Chmod alone does not restrict Windows file access.
	sddl := "D:P(A;" + inheritance + ";FA;;;SY)(A;" + inheritance + ";FA;;;BA)(A;" + inheritance + ";FA;;;" + user.User.Sid.String() + ")"
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	acl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

func rebootHost() error {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	// #nosec G204 -- Windows system directory selects shutdown.exe with constant arguments.
	return exec.Command(filepath.Join(systemDir, "shutdown.exe"), "/r", "/t", "0").Run()
}

func cleanupOldBackup() {
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(exe + ".bak")
	}
}

var getTickCount64Proc = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetTickCount64")

func platformHostInfo() (osVersion, kernel, bootID string) {
	v := windows.RtlGetVersion()
	if v != nil {
		osVersion = fmt.Sprintf("Windows %d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
		kernel = fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	}
	r1, _, _ := getTickCount64Proc.Call()
	uptimeSec := int64(uint64(r1) / 1000)
	// Round boot epoch to the nearest minute so jitter across heartbeats stays stable.
	bootMinute := (time.Now().Unix() - uptimeSec + 30) / 60 * 60
	bootID = fmt.Sprintf("win-boot-%d", bootMinute)
	return osVersion, kernel, bootID
}

func restartWindowsAgent() ([]byte, error) {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	executable := filepath.Join(systemDir, "WindowsPowerShell", "v1.0", "powershell.exe")
	// The script is constant. Neither PATH-derived executables nor dynamic data
	// are interpolated into a shell command. The detached helper survives stop.
	// #nosec G204 -- Windows system directory API selects PowerShell; all arguments and the service name are constant.
	helper := exec.Command(executable, "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'; Start-Sleep -Seconds 2; Restart-Service -Name rpatch-agent")
	helper.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NO_WINDOW, HideWindow: true}
	if err := helper.Start(); err != nil {
		return nil, err
	}
	if err := helper.Process.Release(); err != nil {
		return nil, err
	}
	return []byte("Restart scheduled via detached Windows service helper"), nil
}
