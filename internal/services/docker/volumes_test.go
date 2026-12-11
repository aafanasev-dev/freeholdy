package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMountKey(t *testing.T) {
	for in, want := range map[string]string{
		"/var/lib/postgresql/data": "var-lib-postgresql-data",
		"/data":                    "data",
		"/":                        "root",
		"/App Data//x_y.z/":        "app-data-x-y-z",
		"/опа/data":                "data",
	} {
		if got := MountKey(in); got != want {
			t.Errorf("MountKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeDocker is a `docker` that answers the calls NamedVolumeLines makes and records
// every invocation in $FH_CALLS.
const fakeDocker = `#!/bin/bash
echo "$*" >> "$FH_CALLS"
case "$1 $2" in
  "image inspect") printf '/var/lib/Data\n/App Data/x\n' ;;
  "container inspect")
    if [ "$3" = -f ]; then
      case "$4" in
        *State.Running*) echo true ;;
        *) printf '/var/lib/Data\tvolume\t0123abcd\t/x\n' ;;
      esac
    fi ;;
  "volume inspect") exit 1 ;;
esac
exit 0
`

func TestNamedVolumeLines(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "calls")
	script := strings.Join(append(NamedVolumeLines("demo", "img:v2", "old", "alpine"),
		`printf '%s\n' "${VOLS[@]}"`, `echo "stopped=$FH_STOPPED"`), "\n")
	cmd := exec.Command("bash", "-c", "set -e\n"+script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "FH_CALLS="+calls)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	text := string(out)
	for _, want := range []string{
		"-v\ndemo_var-lib-data:/var/lib/Data\n",
		"-v\ndemo_app-data-x:/App Data/x\n",
		"migrated /var/lib/Data → demo_var-lib-data",
		"stopped=1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output lacks %q:\n%s", want, text)
		}
	}
	for _, v := range []string{"demo_var-lib-data", "demo_app-data-x"} {
		if MountKey(strings.TrimPrefix(v, "demo_")) != strings.TrimPrefix(v, "demo_") {
			t.Errorf("bash key %s is not a MountKey fixed point", v)
		}
	}
	log, _ := os.ReadFile(calls)
	if !strings.Contains(string(log), "run --rm -v 0123abcd:/from:ro -v demo_var-lib-data:/to alpine") {
		t.Errorf("no migration copy for the anonymous volume:\n%s", log)
	}
	if strings.Contains(string(log), ":/from:ro -v demo_app-data-x") {
		t.Errorf("copied into a volume that had no source:\n%s", log)
	}
	if !strings.Contains(string(log), "volume create --label freeholdy.project=demo --label freeholdy.volume=var-lib-data demo_var-lib-data") {
		t.Errorf("volume not created with labels:\n%s", log)
	}
}
