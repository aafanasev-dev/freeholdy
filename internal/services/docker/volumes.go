package docker

import (
	"fmt"
	"strings"
)

// Named volumes for dockerfile projects.
//
// Every path an image declares with VOLUME is mounted from a named volume
// `{project}_{key}`, key = MountKey(path), instead of the anonymous volume `docker run`
// would otherwise mint. The name is stable across deploys, rollbacks and restarts, so a
// new container simply mounts the same volume (no --volumes-from chain), and a backup can
// be restored into any project by swapping the prefix.
//
// Volumes are created explicitly, labelled with VolumeProjectLabel/VolumeKeyLabel, so a
// project's volumes can be found even while it has no container.

const (
	// VolumeProjectLabel names the project a freeholdy-created volume belongs to.
	VolumeProjectLabel = "freeholdy.project"
	// VolumeKeyLabel is the volume's key within its project.
	VolumeKeyLabel = "freeholdy.volume"
)

// MountKey turns a container path into a volume key: lower case, every run of characters
// outside [a-z0-9] becomes one '-', no leading/trailing '-'; "root" for "/". It must stay
// in step with the bash in NamedVolumeLines.
func MountKey(path string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(path) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	key := strings.Trim(b.String(), "-")
	if key == "" {
		return "root"
	}
	return key
}

// NamedVolume is the docker volume name of a project's volume key.
func NamedVolume(project, key string) string { return project + "_" + key }

// NamedVolumeLines are bash lines that fill the array VOLS with `-v {project}_{key}:{path}`
// for every VOLUME of image, creating missing volumes. When a volume is new and the
// container source (the previous container of the project, may be "") has something
// mounted at that path — the anonymous volume of a pre-named-volumes deploy, or a bind —
// its contents are copied in first, with source stopped so nothing is copied while it
// is being written; FH_STOPPED=1 then tells the caller to start source again on failure.
// Use "${VOLS[@]}" in the run line.
func NamedVolumeLines(project, image, source, helperImage string) []string {
	lines := []string{
		"VOLS=()",
		"FH_STOPPED=0",
		`FH_MOUNTS=""`,
	}
	if source != "" {
		lines = append(lines,
			fmt.Sprintf(`if docker container inspect %s >/dev/null 2>&1; then `+
				`FH_MOUNTS=$(docker container inspect -f '{{range .Mounts}}{{.Destination}}{{"\t"}}{{.Type}}{{"\t"}}{{.Name}}{{"\t"}}{{.Source}}{{"\n"}}{{end}}' %s); fi`,
				q(source), q(source)))
	}
	lines = append(lines,
		fmt.Sprintf(`FH_PATHS=$(docker image inspect -f '{{range $k, $v := .Config.Volumes}}{{$k}}{{"\n"}}{{end}}' %s)`, q(image)),
		`while IFS= read -r FH_P; do`,
		`  [ -z "$FH_P" ] && continue`,
		`  FH_K=$(printf '%s' "$FH_P" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9]+/-/g; s/^-+//; s/-+$//')`,
		`  [ -z "$FH_K" ] && FH_K=root`,
		fmt.Sprintf(`  FH_V=%s"_$FH_K"`, q(project)),
		`  if ! docker volume inspect "$FH_V" >/dev/null 2>&1; then`,
		fmt.Sprintf(`    docker volume create --label %s=%s --label %s="$FH_K" "$FH_V" >/dev/null`,
			VolumeProjectLabel, q(project), VolumeKeyLabel),
		`    FH_FROM=""`,
		`    while IFS=$'\t' read -r FH_D FH_T FH_N FH_S; do`,
		`      if [ "$FH_D" = "$FH_P" ]; then`,
		`        if [ "$FH_T" = volume ]; then FH_FROM="$FH_N"; elif [ "$FH_T" = bind ]; then FH_FROM="$FH_S"; fi`,
		`      fi`,
		`    done <<< "$FH_MOUNTS"`,
		`    if [ -n "$FH_FROM" ] && [ "$FH_FROM" != "$FH_V" ]; then`,
	)
	if source != "" {
		lines = append(lines,
			fmt.Sprintf(`      if [ "$FH_STOPPED" = 0 ] && [ "$(docker container inspect -f '{{.State.Running}}' %s 2>/dev/null)" = true ]; then`, q(source)),
			fmt.Sprintf(`        echo "── stopping %s to move its data into named volumes ──"`, source),
			fmt.Sprintf(`        docker stop --time 10 %s >/dev/null`, q(source)),
			`        FH_STOPPED=1`,
			`      fi`,
		)
	}
	for _, l := range FreeCheckLines(`"$FH_FROM"`, helperImage) {
		lines = append(lines, "      "+l)
	}
	lines = append(lines,
		fmt.Sprintf(`      docker run --rm -v "$FH_FROM":/from:ro -v "$FH_V":/to %s sh -c 'cp -a /from/. /to/'`, q(helperImage)),
		`      echo "── migrated $FH_P → $FH_V ──"`,
		`    fi`,
		`  fi`,
		`  echo "── volume $FH_V → $FH_P ──"`,
		`  VOLS+=(-v "$FH_V:$FH_P")`,
		`done <<< "$FH_PATHS"`,
	)
	return lines
}

// RestartSourceLines start source again when NamedVolumeLines stopped it and the script
// is failing (trap ERR under set -e).
func RestartSourceLines(source string) []string {
	if source == "" {
		return nil
	}
	return []string{
		fmt.Sprintf(`trap 'if [ "$FH_STOPPED" = 1 ]; then echo "── restarting %s ──"; docker start %s >/dev/null 2>&1 || true; fi' ERR`,
			source, q(source)),
	}
}

// FreeCheckLines are bash lines that fail (`false`, after a message) when docker's data
// directory has less room than the contents of src plus 10 %: the guard in front of a
// migration copy. src is a bash word, already quoted ("$FH_FROM", or a q()'d name).
func FreeCheckLines(src, helperImage string) []string {
	return []string{
		fmt.Sprintf(`FH_NEED=$(docker run --rm -v %s:/from:ro %s du -sb /from 2>/dev/null | awk '{print $1}')`, src, q(helperImage)),
		`FH_ROOT=$(docker info -f '{{.DockerRootDir}}' 2>/dev/null || echo /var/lib/docker)`,
		`FH_FREE=$(df -P -B1 "$FH_ROOT" 2>/dev/null | awk 'NR==2{print $4}')`,
		`if [ -n "$FH_NEED" ] && [ -n "$FH_FREE" ] && [ $(( FH_NEED + FH_NEED / 10 )) -gt "$FH_FREE" ]; then`,
		`  echo "── not enough disk space to copy: need $(( FH_NEED + FH_NEED / 10 )) bytes, $FH_FREE free in $FH_ROOT ──"; false`,
		`fi`,
	}
}
