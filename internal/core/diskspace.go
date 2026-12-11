package core

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/nodeagent"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// Free-space checks: every operation that writes a large amount of data (a backup, an
// import, a fetched archive, a volume restore, a loaded image) first checks that the
// filesystem it writes to has room, and refuses with a 507 that says how much is needed
// and how much is free, instead of failing half way with a full disk.

// DiskMargin is the headroom added to every estimate.
const DiskMargin = 0.10

// LowDiskRatio is the free fraction under which a machine is reported as low on disk.
const LowDiskRatio = 0.10

// FreeBytes is the space available to an unprivileged writer on the filesystem holding
// path on h (the nearest existing parent counts).
func FreeBytes(h host.Host, path string) (int64, error) {
	r := h.Run(runner.Cmd{Argv: []string{"sh", "-c",
		`p="$1"; while [ ! -e "$p" ] && [ "$p" != / ]; do p=$(dirname "$p"); done; df -P -B1 "$p" | awk 'NR==2{print $4}'`,
		"sh", path}, Timeout: 30 * time.Second})
	if r.Err != nil {
		return 0, r.Err
	}
	if r.Code != 0 {
		return 0, fmt.Errorf("df %s: %s", path, strings.TrimSpace(r.Stderr))
	}
	n, err := strconv.ParseInt(strings.TrimSpace(r.Stdout), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("df %s: cannot read %q", path, strings.TrimSpace(r.Stdout))
	}
	return n, nil
}

// WithMargin is need plus DiskMargin.
func WithMargin(need int64) int64 { return need + int64(float64(need)*DiskMargin) }

func where(h host.Host, path string) string {
	if h.Name() == "" {
		return path
	}
	return "node '" + h.Name() + "':" + path
}

// EnsureFree is nil when path's filesystem on h has room for need bytes (plus the margin),
// else a 507 naming both numbers. A failed probe is not a refusal: it is logged by the
// caller's next step anyway, and a check must never be the thing that breaks a backup.
func EnsureFree(h host.Host, path string, need int64) error {
	if need <= 0 {
		return nil
	}
	free, err := FreeBytes(h, path)
	if err != nil {
		return nil
	}
	want := WithMargin(need)
	if free < want {
		return apierr.New(http.StatusInsufficientStorage, fmt.Sprintf(
			"Not enough disk space on %s: need %s, %s free", where(h, path), HumanBytes(want), HumanBytes(free)))
	}
	return nil
}

// HumanBytes renders a byte count as KB/MB/GB (1024-based).
func HumanBytes(n int64) string {
	f := float64(n)
	for _, u := range []string{"B", "KB", "MB", "GB", "TB"} {
		if f < 1024 || u == "TB" {
			if u == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return fmt.Sprintf("%.1f %s", f, u)
		}
		f /= 1024
	}
	return fmt.Sprintf("%d B", n)
}

// Docker's own data directory per host (images and volumes live there, not in DATA_DIR).
var (
	dockerRootMu sync.Mutex
	dockerRoots  = map[string]string{}
)

// DockerRoot is h's docker data directory ("/var/lib/docker" when it cannot be read).
func DockerRoot(h host.Host) string {
	dockerRootMu.Lock()
	root, ok := dockerRoots[h.Name()]
	dockerRootMu.Unlock()
	if ok {
		return root
	}
	root = "/var/lib/docker"
	if ok, out := dockerShort(h, inspectTimeout, "docker", "info", "-f", "{{.DockerRootDir}}"); ok && strings.HasPrefix(out, "/") {
		root = out
		dockerRootMu.Lock()
		dockerRoots[h.Name()] = root
		dockerRootMu.Unlock()
	}
	return root
}

// ImageBytes is the size docker reports for an image (0 when unknown).
func ImageBytes(h host.Host, ref string) int64 {
	ok, out := dockerShort(h, inspectTimeout, "docker", "image", "inspect", "-f", "{{.Size}}", ref)
	if !ok {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return n
}

// LowDisk reports whether a machine's hardware probe shows less than LowDiskRatio free.
func LowDisk(hw host.Hardware) bool {
	return hw.DiskTotal > 0 && float64(hw.DiskAvail) < float64(hw.DiskTotal)*LowDiskRatio
}

// lowDiskWarned remembers which machines were last reported low, so the scheduler warns
// once when a machine crosses the line rather than every minute.
var lowDiskWarned = map[string]bool{}

// checkLowDisk logs machines whose data disk fell under LowDiskRatio free (main from a
// local probe, nodes from their last heartbeat).
func checkLowDisk() {
	report := func(name string, hw host.Hardware) {
		low := LowDisk(hw)
		if low && !lowDiskWarned[name] {
			log.Printf("Low disk space on %s: %s free of %s", name, HumanBytes(hw.DiskAvail), HumanBytes(hw.DiskTotal))
		}
		lowDiskWarned[name] = low
	}
	report("the main machine", nodeagent.Hardware(config.S.DataDir, MainVersion()))
	nodes, _ := models.ListNodes(DB)
	for _, n := range nodes {
		report("node '"+n.Name+"'", n.Hardware)
	}
}
