package engine

import (
	"os/exec"
	"strings"
	"testing"
)

func TestMacDockerFinderPath(t *testing.T) {
	const minimal = "/usr/bin:/bin:/usr/sbin:/sbin"
	const home = "/Users/Local User"
	const standard = "/Applications/Docker.app/Contents/Resources/bin:/usr/local/bin:/opt/homebrew/bin:/Users/Local User/.docker/bin"
	got := MacDockerSearchPath(minimal, home)
	if got != minimal+":"+standard || MacDockerSearchPath(got, home) != got {
		t.Fatal(got)
	}
	for _, dir := range strings.Split(standard, ":") {
		// Test the actual search order without calling Docker or depending
		// on the build host's operating system or installed applications.
		want := dir + "/docker"
		lookup := func(name string) (string, error) {
			if name == want || name == "/custom/bin/docker" {
				return name, nil
			}
			return "", exec.ErrNotFound
		}
		if exe, err := findMacDocker(got, lookup); err != nil || exe != want {
			t.Fatal(exe, err)
		}
		if exe, err := findMacDocker(MacDockerSearchPath("/custom/bin:"+minimal, home), lookup); err != nil || exe != "/custom/bin/docker" {
			t.Fatal(exe, err)
		}
	}
	for _, invalid := range []string{"", ".", "relative", "/", "/tmp:.", "/home/../tmp"} {
		got := MacDockerSearchPath(":/bin:.:relative:./local::", invalid)
		if got != "/bin:/Applications/Docker.app/Contents/Resources/bin:/usr/local/bin:/opt/homebrew/bin" {
			t.Fatal(got)
		}
	}
}
