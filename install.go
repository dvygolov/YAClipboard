//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"

	"github.com/dvygolov/yaclipboard/internal/win"
)

// Autostart has two flavours, the same scheme YALauncher uses:
//
//   - the HKCU Run entry starts the exe with "--start-task", which only asks
//     Task Scheduler to run the real task;
//   - the task carries "highest privileges", so the tray app comes up elevated
//     without a UAC prompt at logon and still appears in the Windows "Startup
//     apps" list, where it can be switched off.
//
// Without elevation the low level keyboard hook would not see hotkeys typed
// into elevated windows.

func (a *App) syncAutostart() {
	exe := win.ExePath()
	elevated := win.IsElevated()
	if !a.cfg.Autostart {
		win.DeleteRunValue(appName)
		if elevated {
			deleteLogonTask()
		}
		logf("autostart: disabled")
		return
	}
	if exe == "" {
		logf("autostart: cannot determine the exe path")
		return
	}
	if !elevated {
		// Without administrator rights the scheduled task cannot be created.
		// Start the exe directly instead: it self-elevates with a UAC prompt.
		if !win.SetRunValue(appName, exe, "") {
			logf("autostart: writing the HKCU Run entry failed")
		}
		logf("autostart: Run entry set (direct start, will ask for UAC at logon)")
		return
	}
	if !win.SetRunValue(appName, exe, "--start-task") {
		logf("autostart: writing the HKCU Run entry failed")
	}
	if taskExists() && strings.EqualFold(a.cfg.InstalledExe, exe) {
		return
	}
	if err := createLogonTask(exe); err != nil {
		logf("autostart: creating the scheduled task failed: %v", err)
		// Fall back to the direct Run entry so autostart still works (with a
		// UAC prompt at logon).
		win.SetRunValue(appName, exe, "")
		a.balloon("Autostart", "Could not create the scheduled task; Windows will ask for UAC at sign-in.", win.NIIF_WARNING)
		return
	}
	logf("autostart: scheduled task created for %s", exe)
	a.cfg.InstalledExe = exe
	a.saveConfig()
}

const createNoWindow = 0x08000000

func runHidden(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func schtasksPath() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", "schtasks.exe")
}

func taskExists() bool {
	_, err := runHidden(schtasksPath(), "/Query", "/TN", taskName)
	return err == nil
}

func startLogonTask() error {
	out, err := runHidden(schtasksPath(), "/Run", "/TN", taskName)
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(out)
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("schtasks /Run: %s", msg)
}

func createLogonTask(exe string) error {
	path := filepath.Join(os.TempDir(), "yaclipboard-task.xml")
	if err := os.WriteFile(path, taskXML(exe), 0o644); err != nil {
		return err
	}
	defer os.Remove(path)
	out, err := runHidden(schtasksPath(), "/Create", "/F", "/TN", taskName, "/XML", path)
	if err != nil {
		msg := strings.TrimSpace(out)
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("schtasks /Create: %s", msg)
	}
	return nil
}

func deleteLogonTask() {
	if _, err := runHidden(schtasksPath(), "/Delete", "/F", "/TN", taskName); err != nil {
		logf("autostart: deleting the scheduled task failed: %v", err)
	}
}

func taskXML(exe string) []byte {
	user := os.Getenv("USERDOMAIN") + `\` + os.Getenv("USERNAME")
	body := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Author>YAClipboard</Author>
    <Description>Starts YAClipboard with administrator rights without a UAC prompt.</Description>
    <URI>\` + taskName + `</URI>
  </RegistrationInfo>
  <Principals>
    <Principal id="Author">
      <UserId>` + xmlEscape(user) + `</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>false</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
  </Settings>
  <Triggers />
  <Actions Context="Author">
    <Exec>
      <Command>` + xmlEscape(exe) + `</Command>
    </Exec>
  </Actions>
</Task>
`
	units := utf16.Encode([]rune(body))
	out := make([]byte, 0, 2+len(units)*2)
	out = append(out, 0xFF, 0xFE)
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

// cleanupOldBinary removes the previous exe left behind by an in-place update
// (the running process is renamed to YAClipboard.old.exe, then the new build is
// copied into place; the old file can only be deleted after the process exits).
func cleanupOldBinary() {
	cur := win.ExePath()
	if cur == "" {
		return
	}
	candidates := []string{
		cur + ".old",
		strings.TrimSuffix(cur, ".exe") + ".old.exe",
	}
	for _, p := range candidates {
		if p == cur {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			if os.Remove(p) == nil {
				logf("update: removed %s", p)
			}
		}
	}
}
