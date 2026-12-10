// Package docker wraps the docker CLI: the Go port of app/services/docker_service.py.
// Fast queries run synchronously through internal/runner; long operations (build, start,
// stop, compose up/down) run as background jobs in internal/jobs. Command lines and the
// generated bash are kept identical to the Python server's.
package docker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/shell"
)

// LogsTimeout bounds a synchronous log tail.
const LogsTimeout = 30 * time.Second

var q = shell.Quote

// run runs argv on h synchronously.
func run(h host.Host, argv ...string) runner.Result { return h.Run(runner.Cmd{Argv: argv}) }

func isMissing(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "no such container") || strings.Contains(s, "no such object")
}

// ContainerStatus is running | exited | … | not_found | error.
func ContainerStatus(h host.Host, name string) string {
	st, _ := ContainerState(h, name)
	return st
}

// CmdLabel marks a container that ships the plugin command interface, /cmd.sh.
const CmdLabel = "freeholdy.cmd"

// ContainerState is ContainerStatus plus whether the container carries CmdLabel (any
// value but "", "0" and "false"), read in the same docker inspect call.
func ContainerState(h host.Host, name string) (status string, cmd bool) {
	r := run(h, "docker", "inspect", "--format", `{{.State.Status}}|{{index .Config.Labels "`+CmdLabel+`"}}`, name)
	if r.Code != 0 || r.Err != nil {
		if isMissing(r.Stderr) {
			return "not_found", false
		}
		return "error", false
	}
	st, label, _ := strings.Cut(strings.TrimSpace(r.Stdout), "|")
	label = strings.ToLower(strings.TrimSpace(label))
	cmd = label != "" && label != "0" && label != "false" && label != "<no value>"
	if st = strings.TrimSpace(st); st != "" {
		return st, cmd
	}
	return "not_found", false
}

// ContainerLogs is `docker logs --tail N`: (ok, output). A missing container reports
// (false, "not_found"), which routers turn into a 404.
func ContainerLogs(h host.Host, name string, tail int) (bool, string) {
	r := h.Run(runner.Cmd{Timeout: LogsTimeout, Argv: []string{"docker", "logs", "--tail", strconv.Itoa(tail), name}})
	if r.TimedOut() {
		return false, fmt.Sprintf("docker logs timed out after %ds", int(LogsTimeout.Seconds()))
	}
	if r.Code != 0 || r.Err != nil {
		if isMissing(r.Stderr) {
			return false, "not_found"
		}
		return false, strings.TrimSpace(r.Stderr)
	}
	return true, r.Stdout + r.Stderr
}

// ImageExists reports whether a local image exists.
func ImageExists(h host.Host, image string) bool {
	return run(h, "docker", "image", "inspect", image).OK()
}

// ValidateDockerfile tries `docker build --check`, falling back to a basic parse on a
// docker too old to know the flag.
func ValidateDockerfile(path string) (bool, string) {
	if _, err := os.Stat(path); err != nil {
		return false, "File not found"
	}
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	r := runner.Run("docker", "build", "--check", "-f", path, dir)
	if r.OK() {
		return true, "Dockerfile syntax is valid (docker --check passed)"
	}
	if strings.Contains(r.Stderr, "unknown flag") || strings.Contains(r.Stderr, "unknown option") {
		return basicDockerfileParse(path)
	}
	return false, strings.TrimSpace(r.Stderr)
}

var validInstructions = map[string]bool{
	"FROM": true, "RUN": true, "CMD": true, "LABEL": true, "EXPOSE": true, "ENV": true, "ADD": true,
	"COPY": true, "ENTRYPOINT": true, "VOLUME": true, "USER": true, "WORKDIR": true, "ARG": true,
	"ONBUILD": true, "STOPSIGNAL": true, "HEALTHCHECK": true, "SHELL": true,
}

func basicDockerfileParse(path string) (bool, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, "Error reading Dockerfile: " + err.Error()
	}
	var lines []string
	buf := ""
	for _, line := range strings.SplitAfter(string(data), "\n") {
		stripped := strings.TrimSuffix(line, "\n")
		if strings.HasSuffix(stripped, `\`) {
			buf += stripped[:len(stripped)-1] + " "
			continue
		}
		buf += stripped
		logical := strings.TrimSpace(buf)
		buf = ""
		if logical != "" && !strings.HasPrefix(logical, "#") {
			lines = append(lines, logical)
		}
	}
	if len(lines) == 0 {
		return false, "Dockerfile is empty"
	}
	first := strings.ToUpper(strings.Fields(lines[0])[0])
	if first != "FROM" && first != "ARG" {
		return false, "Dockerfile must start with FROM (or ARG). Got: " + first
	}
	hasFrom := false
	for _, l := range lines {
		if strings.ToUpper(strings.Fields(l)[0]) == "FROM" {
			hasFrom = true
		}
	}
	if !hasFrom {
		return false, "Dockerfile must contain a FROM instruction"
	}
	for i, l := range lines {
		w := strings.ToUpper(strings.Fields(l)[0])
		if !validInstructions[w] {
			return false, fmt.Sprintf("Unknown instruction at logical line %d: %s", i+1, w)
		}
	}
	return true, "Dockerfile syntax is valid"
}

// VolumesFromLines are bash lines setting $VOLS to `--volumes-from <source>` when that
// container exists, so a new container inherits the old one's volumes (anonymous ones
// included). Use $VOLS unquoted in the run line.
func VolumesFromLines(source string) []string {
	if source == "" {
		return []string{`VOLS=""`}
	}
	return []string{
		fmt.Sprintf(`if docker container inspect %s >/dev/null 2>&1; then `+
			`VOLS="--volumes-from %s"; echo "── carrying volumes over from %s ──"; `+
			`else VOLS=""; fi`, q(source), source, source),
	}
}

func envFlag(envFile string) string {
	if envFile != "" && fileExists(envFile) {
		return "--env-file " + q(envFile) + " "
	}
	return ""
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// StartContainer recreates a container from its image in the background (a restart that
// picks up the current env file). The old container is renamed aside so the new one can
// take its volumes; it is removed once the new one runs, or put back if `docker run`
// fails. localPort/containerPort nil = headless (nothing published).
func StartContainer(h host.Host, container, image string, localPort, containerPort *int, jobKey, envFile string) (*jobs.Job, error) {
	old := container + "__old"
	ports := ""
	if localPort != nil && containerPort != nil {
		ports = fmt.Sprintf("-p %s:%d:%d ", h.BindIP(), *localPort, *containerPort)
	}
	lines := []string{
		fmt.Sprintf("docker rm -f %s >/dev/null 2>&1 || true", q(old)),
		"HAD_OLD=0",
		fmt.Sprintf("if docker container inspect %s >/dev/null 2>&1; then", q(container)),
		fmt.Sprintf("  docker stop --time 10 %s >/dev/null", q(container)),
		fmt.Sprintf("  docker rename %s %s", q(container), q(old)),
		"  HAD_OLD=1",
		"fi",
	}
	lines = append(lines, VolumesFromLines(old)...)
	lines = append(lines,
		fmt.Sprintf("if docker run --detach --name %s --restart unless-stopped $VOLS %s%s%s; then",
			q(container), envFlag(envFile), ports, q(image)),
		fmt.Sprintf("  docker rm -f %s >/dev/null 2>&1 || true", q(old)),
		"else",
		"  rc=$?",
		`  echo "── docker run failed — putting the previous container back ──"`,
		fmt.Sprintf("  docker rm -f %s >/dev/null 2>&1 || true", q(container)),
		fmt.Sprintf(`  if [ "$HAD_OLD" = 1 ]; then docker rename %s %s && docker start %s; fi`, q(old), q(container), q(container)),
		"  exit $rc",
		"fi",
	)
	return jobs.Spawn(h, jobKey, "start", []string{"bash", "-c", strings.Join(lines, "\n")})
}

// StopContainer stops a container in the background.
func StopContainer(h host.Host, container, jobKey string) (*jobs.Job, error) {
	return jobs.Spawn(h, jobKey, "stop", []string{"docker", "stop", "--time", "10", container})
}

// ComposeEnvFlags are the --env-file flags for a `docker compose` call, or nil when the
// project has no env. Passing --env-file disables compose's automatic pickup of
// {project_dir}/.env (where plugin install.sh scripts put generated secrets), so that file
// goes first and freeholdy's materialized file second (later wins).
func ComposeEnvFlags(projectDir, envFile string) []string {
	if envFile == "" || !fileExists(envFile) {
		return nil
	}
	var flags []string
	dotenv := filepath.Join(projectDir, ".env")
	if fileExists(dotenv) {
		flags = append(flags, "--env-file", dotenv)
	}
	return append(flags, "--env-file", envFile)
}

// ComposeCmd is `docker compose -p {project}` pinned to a project's two compose files.
func ComposeCmd(project, projectDir, envFile string, args ...string) []string {
	cmd := []string{"docker", "compose", "-p", project}
	cmd = append(cmd, ComposeEnvFlags(projectDir, envFile)...)
	cmd = append(cmd,
		"-f", filepath.Join(projectDir, "docker-compose.yml"),
		"-f", filepath.Join(projectDir, "docker-compose.override.yml"))
	return append(cmd, args...)
}

// ComposeDown runs `docker compose down` in the background.
func ComposeDown(h host.Host, project, projectDir, jobKey, envFile string) (*jobs.Job, error) {
	return jobs.Spawn(h, jobKey, "compose_down", ComposeCmd(project, projectDir, envFile, "down"))
}

// ComposeLogs is the last N lines of every service, interleaved and prefixed.
func ComposeLogs(h host.Host, project, projectDir string, tail int, envFile string) (bool, string) {
	argv := ComposeCmd(project, projectDir, envFile, "logs", "--tail", strconv.Itoa(tail), "--no-color")
	r := h.Run(runner.Cmd{Argv: argv, Timeout: LogsTimeout})
	if r.TimedOut() {
		return false, fmt.Sprintf("docker compose logs timed out after %ds", int(LogsTimeout.Seconds()))
	}
	if r.Code != 0 || r.Err != nil {
		return false, strings.TrimSpace(r.Stderr)
	}
	return true, r.Stdout + r.Stderr
}

// StopContainerSync stops a container and waits (blue/green demotion).
func StopContainerSync(h host.Host, container string) (bool, string) {
	r := run(h, "docker", "stop", "--time", "10", container)
	if r.OK() {
		return true, fmt.Sprintf("Container '%s' stopped", container)
	}
	stderr := strings.TrimSpace(r.Stderr)
	if strings.Contains(strings.ToLower(stderr), "no such container") {
		return true, fmt.Sprintf("Container '%s' did not exist — skipped", container)
	}
	return false, fmt.Sprintf("Failed to stop container '%s': %s", container, stderr)
}

// RemoveContainer is `docker rm -f`.
func RemoveContainer(h host.Host, container string) (bool, string) {
	r := run(h, "docker", "rm", "-f", container)
	if r.OK() {
		return true, fmt.Sprintf("Container '%s' stopped and removed", container)
	}
	stderr := strings.TrimSpace(r.Stderr)
	if strings.Contains(strings.ToLower(stderr), "no such container") {
		return true, fmt.Sprintf("Container '%s' did not exist — skipped", container)
	}
	return false, fmt.Sprintf("Failed to remove container '%s': %s", container, stderr)
}

// RemoveImage is `docker rmi -f`.
func RemoveImage(h host.Host, image string) (bool, string) {
	r := run(h, "docker", "rmi", "-f", image)
	if r.OK() {
		return true, fmt.Sprintf("Image '%s' removed", image)
	}
	stderr := strings.TrimSpace(r.Stderr)
	if strings.Contains(strings.ToLower(stderr), "no such image") {
		return true, fmt.Sprintf("Image '%s' did not exist — skipped", image)
	}
	return false, fmt.Sprintf("Failed to remove image '%s': %s", image, stderr)
}
