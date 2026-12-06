package nodeagent

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Hardware describes this machine: CPU, memory, the capacity of the filesystem holding
// dataDir, and docker's version. Read from /proc and statfs; nothing to install.
func Hardware(dataDir, version string) host.Hardware {
	hw := host.Hardware{CPUs: runtime.NumCPU(), Arch: runtime.GOARCH, AgentVersion: version}
	if f, err := os.Open("/proc/cpuinfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			k, v, ok := strings.Cut(sc.Text(), ":")
			if ok && strings.TrimSpace(k) == "model name" {
				hw.CPUModel = strings.TrimSpace(v)
				break
			}
		}
		f.Close()
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 2 {
				continue
			}
			kb, _ := strconv.ParseInt(fields[1], 10, 64)
			switch fields[0] {
			case "MemTotal:":
				hw.RAMTotal = kb * 1024
			case "MemAvailable:":
				hw.RAMAvail = kb * 1024
			}
		}
		f.Close()
	}
	dir := dataDir
	for dir != "" && dir != "/" {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		dir = parent(dir)
	}
	if dir == "" {
		dir = "/"
	}
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) == nil {
		hw.DiskTotal = int64(st.Blocks) * int64(st.Bsize)
		hw.DiskAvail = int64(st.Bavail) * int64(st.Bsize)
	}
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
				hw.OS = strings.Trim(v, `"`)
			}
		}
	}
	var uts unix.Utsname
	if unix.Uname(&uts) == nil {
		hw.Kernel = unix.ByteSliceToString(uts.Release[:])
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			hw.Load1 = f[0]
		}
	}
	r := runner.Default.Run(runner.Cmd{Argv: []string{"docker", "version", "--format", "{{.Server.Version}}"}, Timeout: 5 * time.Second})
	if r.OK() {
		hw.DockerVersion = strings.TrimSpace(r.Stdout)
	}
	return hw
}

func parent(p string) string {
	i := strings.LastIndex(strings.TrimRight(p, "/"), "/")
	if i <= 0 {
		return "/"
	}
	return p[:i]
}
