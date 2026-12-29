package installer

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// The scheduled process waits for the daemon, preserving its exit status for
// Task Scheduler's restart policy. Neither environment nor CLI input is code.
const launcherScript = `Option Explicit
Dim shell, fs, exe, result, ps, env, command
Set shell = CreateObject("WScript.Shell")
Set fs = CreateObject("Scripting.FileSystemObject")
exe = fs.BuildPath(fs.GetParentFolderName(WScript.ScriptFullName), "seenzus-gateway.exe")
If Not fs.FileExists(exe) Then
  If Not fs.FileExists(exe & ".prev") Then WScript.Quit 4
  ' Run uses shell associations for .prev. Use CreateProcess explicitly,
  ' passing the fixed path as data, with no console or file operations.
  Set env = shell.Environment("Process")
  env("SEENZUS_GATEWAY_PREVIOUS_IMAGE") = exe & ".prev"
  ps = fs.BuildPath(fs.GetSpecialFolder(1), "WindowsPowerShell\v1.0\powershell.exe")
  command = "$i=[Diagnostics.ProcessStartInfo]::new($env:SEENZUS_GATEWAY_PREVIOUS_IMAGE,'__launch-daemon');$i.UseShellExecute=$false;$i.CreateNoWindow=$true;$p=[Diagnostics.Process]::Start($i);if(!$p){exit 4};$p.WaitForExit();exit $p.ExitCode"
  result = shell.Run(Chr(34) & ps & Chr(34) & " -NoLogo -NoProfile -NonInteractive -WindowStyle Hidden -Command " & Chr(34) & command & Chr(34), 0, True)
  WScript.Quit result
End If
result = shell.Run(Chr(34) & exe & Chr(34) & " __launch-daemon", 0, True)
WScript.Quit result
`

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (p plan) taskName() string      { return `\SeenzusGateway-` + p.sid }
func (p plan) taskArguments() string { return `//B //NoLogo "` + p.launcher + `"` }
func (p plan) taskXML() string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.3" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
 <RegistrationInfo><Description>seenzus-gateway</Description></RegistrationInfo>
 <Triggers><LogonTrigger><Enabled>true</Enabled><UserId>%[1]s</UserId></LogonTrigger></Triggers>
 <Principals><Principal id="seenzus-gateway"><UserId>%[1]s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
 <Settings>
  <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
  <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
  <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
  <StartWhenAvailable>true</StartWhenAvailable><Hidden>true</Hidden>
  <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  <RestartOnFailure><Interval>PT1M</Interval><Count>999</Count></RestartOnFailure>
 </Settings>
 <Actions Context="seenzus-gateway"><Exec><Command>%[2]s</Command><Arguments>%[3]s</Arguments></Exec></Actions>
</Task>
`, xmlText(p.sid), xmlText(p.wscript), xmlText(p.taskArguments()))
}

// Systemd command lines support both specifiers and environment expansion.
func systemdQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s) + `"`
}
func (p plan) systemdUnit() string {
	target := "default.target"
	systemEnvironment := ""
	if p.Scope == "system" {
		target = "multi-user.target"
		systemEnvironment = "Environment=SEENZUS_GATEWAY_EXTERNAL_ENGINE=0\nEnvironment=PATH=/usr/sbin:/usr/bin:/sbin:/bin\n"
	}
	after, privileges := "network-online.target docker.service", "NoNewPrivileges=yes"
	if p.Scope == "user" && p.backend == "podman" {
		// The rootless runtime needs the host's subordinate ID mapping
		// helpers. no-new-privileges is applied to the container itself.
		after, privileges = "network-online.target", ""
	}
	return fmt.Sprintf(`[Unit]
Description=seenzus-gateway
After=%s
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=%s daemon
Environment=%s
%sRestart=on-failure
RestartSec=5
%s
UMask=0077

[Install]
WantedBy=%s
`, after, systemdQuote(p.binary), systemdQuote("SEENZUS_GATEWAY_HOME="+p.data), systemEnvironment, privileges, target)
}

const launchLabel = "ai.seenzus.gateway"

func (p plan) verifyAgent(output string) error {
	var path, program string
	var args []string
	inArgs := false
	for line := range strings.SplitSeq(output, "\n") {
		s := strings.TrimSpace(line)
		if inArgs {
			if s == "}" {
				inArgs = false
			} else {
				args = append(args, s)
			}
			continue
		}
		switch {
		case strings.HasPrefix(s, "path = "):
			path = strings.TrimPrefix(s, "path = ")
		case strings.HasPrefix(s, "program = "):
			program = strings.TrimPrefix(s, "program = ")
		case s == "arguments = {":
			inArgs = true
		}
	}
	if inArgs || path != p.unit || program != p.binary || len(args) != 2 || args[0] != p.binary || args[1] != "daemon" {
		return errors.New("the loaded LaunchAgent differs from this installation")
	}
	return nil
}

func (p plan) verifyUnit(properties string) (bool, error) {
	values := make(map[string]string)
	for line := range strings.SplitSeq(properties, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			values[key] = value
		}
	}
	if values["LoadState"] == "not-found" && values["FragmentPath"] == "" {
		return false, nil
	}
	if values["LoadState"] != "loaded" || values["FragmentPath"] != p.unit || values["DropInPaths"] != "" {
		return false, errors.New("the active systemd unit differs from this installation")
	}
	return true, nil
}

func (p plan) plist() string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
 <key>Label</key><string>%s</string>
 <key>ProgramArguments</key><array><string>%s</string><string>daemon</string></array>
 <key>RunAtLoad</key><true/>
 <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
 <key>ThrottleInterval</key><integer>5</integer>
 <key>EnvironmentVariables</key><dict>
  <key>PATH</key><string>/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin:/Applications/Docker.app/Contents/Resources/bin</string>
  <key>SEENZUS_GATEWAY_HOME</key><string>%s</string>
 </dict>
 <key>Umask</key><integer>63</integer>
 <key>StandardOutPath</key><string>%s</string>
 <key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, launchLabel, xmlText(p.binary), xmlText(p.data), xmlText(filepath.Join(p.data, "gateway.log")), xmlText(filepath.Join(p.data, "gateway-error.log")))
}

func (p plan) unitBytes() []byte {
	switch p.Mode {
	case "task":
		if p.Sandbox != "" {
			return []byte(strings.Replace(p.taskXML(), "UTF-16", "UTF-8", 1))
		}
		var body bytes.Buffer
		_ = binary.Write(&body, binary.LittleEndian, utf16.Encode([]rune("\ufeff"+p.taskXML())))
		return body.Bytes()
	case "systemd":
		return []byte(p.systemdUnit())
	case "launchd":
		return []byte(p.plist())
	}
	return nil
}

type pathValue struct {
	text    string
	kind    uint32
	missing bool
}

func pathEdit(raw, dir string, remove bool) (string, bool) {
	parts := strings.Split(raw, ";")
	if remove {
		for i := len(parts) - 1; i >= 0; i-- {
			if parts[i] == dir {
				return strings.Join(append(parts[:i], parts[i+1:]...), ";"), true
			}
		}
		return raw, false
	}
	for _, part := range parts {
		if strings.EqualFold(filepath.Clean(strings.Trim(strings.TrimSpace(part), `"`)), dir) {
			return raw, false
		}
	}
	if raw != "" {
		raw += ";"
	}
	return raw + dir, true
}

func (p plan) pathAccess() (func() (pathValue, error), func(pathValue) error) {
	read, write := systemPath, setSystemPath
	if p.Sandbox != "" {
		path := filepath.Join(p.Sandbox, "path.txt")
		read = func() (pathValue, error) {
			b, e := os.ReadFile(path)
			if errors.Is(e, os.ErrNotExist) {
				return pathValue{missing: true}, nil
			}
			return pathValue{text: string(b)}, e
		}
		write = func(v pathValue) error {
			if v.missing {
				return os.Remove(path)
			}
			return atomicFile(path, []byte(v.text), 0600)
		}
	}
	return read, write
}
func (p plan) editPath(r *receipt, remove bool) error {
	read, write := p.pathAccess()
	previous, err := read()
	if err != nil {
		return err
	}
	next := previous
	text, changed := pathEdit(previous.text, filepath.Dir(p.binary), remove)
	if !changed {
		return nil
	}
	if !remove {
		r.AddedPath = true
		r.PathWasMissing = previous.missing
		changes := p.tx.state.Changes
		changes.Path = &fingerprints{Before: digest([]byte(previous.text)), After: digest([]byte(text))}
		changes.MissingPath = previous.missing
		if err = p.tx.save(); err != nil {
			return err
		}
	}
	next.text = text
	next.missing = remove && r.PathWasMissing && text == ""
	return write(next)
}
