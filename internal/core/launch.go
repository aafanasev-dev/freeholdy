package core

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aafanasev-dev/freeholdy/internal/apierr"
	"github.com/aafanasev-dev/freeholdy/internal/config"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
	"github.com/aafanasev-dev/freeholdy/internal/services/compose"
	"github.com/aafanasev-dev/freeholdy/internal/services/docker"
	"github.com/aafanasev-dev/freeholdy/internal/services/env"
)

// LaunchDeploy starts the blue/green build+run of a provisioned project and returns the
// job key — the single deploy-mode dispatch shared by uploads, git and plugin installs.
func LaunchDeploy(p *models.Project, imageArchive string) (string, error) {
	if p.DeployMode == "compose" {
		return ComposeBluegreenDeploy(p.ID)
	}
	return BluegreenDeploy(p.ID, "", "", imageArchive)
}

// LaunchRestart recreates the project's container(s) from the images they already run, so
// the current env is picked up. Returns (job key, message).
func LaunchRestart(p *models.Project) (string, string, error) {
	envFiles, err := env.Materialize(DB, p)
	if err != nil {
		return "", "", err
	}
	envFile := env.ProjectEnvFile(DB, p)
	projectDir := absProjectDir(p.Name)
	if p.DeployMode == "compose" {
		if missing := ComposeMissingImages(p.Name, projectDir, envFile); len(missing) > 0 {
			return "", "", apierr.Newf(http.StatusBadRequest,
				"Project '%s' has no built image for: %s — it has never been deployed successfully. Deploy it instead of restarting.",
				p.Name, strings.Join(missing, ", "))
		}
		rows, err := models.ListServices(DB, p.ID)
		if err != nil {
			return "", "", err
		}
		var svcs []compose.Service
		for _, s := range rows {
			svcs = append(svcs, compose.Service{Name: s.Name, Exposed: s.Exposed, LocalPort: s.LocalPort, ContainerPort: s.ContainerPort})
		}
		if _, err := compose.WriteOverride(p.Name, HostFor(p).BindIP(), svcs, envFiles); err != nil {
			return "", "", err
		}
		key, err := ComposeRestart(p.Name, projectDir, envFile)
		return key, fmt.Sprintf("Recreating the '%s' stack — poll /compose/status", p.Name), err
	}
	if deref(p.ContainerName) == "" || deref(p.ImageName) == "" {
		return "", "", apierr.Newf(http.StatusBadRequest, "Project '%s' has no container yet — deploy it first", p.Name)
	}
	key := DeployJobKey(p.Name)
	if _, err := docker.StartContainer(SyncedHost(p.Name), *p.ContainerName, *p.ImageName, p.LocalPort, p.ContainerPort, key, envFile); err != nil {
		return "", "", err
	}
	return key, fmt.Sprintf("Recreating container '%s' — poll /status", *p.ContainerName), nil
}

// ── git ─────────────────────────────────────────────────────────────────────────

const gitHubHost = "github.com"

var authFailureMarkers = []string{
	"permission denied", "publickey", "could not read from remote repository",
	"host key verification failed", "authentication failed",
}

// GitClone shallow-clones url into dest (optionally a branch). argv, never a shell.
func GitClone(url, dest, branch string) (bool, string) {
	cmd := []string{"git", "clone", "--depth", "1"}
	if branch != "" {
		cmd = append(cmd, "--branch", branch)
	}
	cmd = append(cmd, url, dest)
	r := runner.Run(cmd...)
	if r.OK() {
		return true, fmt.Sprintf("Cloned %s into %s", url, dest)
	}
	msg := strings.TrimSpace(r.Stderr)
	if msg == "" {
		msg = strings.TrimSpace(r.Stdout)
	}
	if msg == "" {
		msg = "git clone failed"
	}
	return false, msg
}

// IsAuthFailure: a clone error that looks like an SSH auth/host problem.
func IsAuthFailure(msg string) bool {
	low := strings.ToLower(msg)
	for _, m := range authFailureMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// GitHubInstructions are the steps for adding the server's key to GitHub.
func GitHubInstructions() string {
	return "Add this public key to GitHub so the server can clone your private repos over SSH:\n" +
		"  1. Open https://github.com/settings/ssh/new (Settings → SSH and GPG keys → New SSH key).\n" +
		"  2. Give it a title (e.g. \"freeholdy server\") and paste the key below into \"Key\".\n" +
		"  3. Click \"Add SSH key\".\n" +
		"Alternatively, for a single repo only, add it as a Deploy key under that repo's\n" +
		"Settings → Deploy keys. Then retry creating the git project with a git@github.com:… URL."
}

func sshDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/root"
	}
	return filepath.Join(home, ".ssh")
}

func expandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

func githubIdentityFile() string {
	f, err := os.Open(filepath.Join(sshDir(), "config"))
	if err != nil {
		return ""
	}
	defer f.Close()
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, _ := strings.Cut(line, " ")
		key = strings.ToLower(key)
		if key == "host" {
			in = false
			for _, pat := range strings.Fields(value) {
				if pat == gitHubHost {
					in = true
				}
			}
			continue
		}
		if in && key == "identityfile" {
			return expandUser(strings.Trim(strings.TrimSpace(value), `"`))
		}
	}
	return ""
}

func readPublicKey(identity string) string {
	if data, err := os.ReadFile(identity + ".pub"); err == nil {
		return strings.TrimSpace(string(data))
	}
	if isFile(identity) {
		if r := runner.Run("ssh-keygen", "-y", "-f", identity); r.OK() {
			return strings.TrimSpace(r.Stdout)
		}
	}
	return ""
}

// GetOrCreateGitHubKey returns the server's GitHub public key, generating an ed25519
// keypair and a `Host github.com` config block when there is none. created reports a new key.
func GetOrCreateGitHubKey() (string, bool, error) {
	dir := sshDir()
	os.MkdirAll(dir, 0o700)
	if id := githubIdentityFile(); id != "" {
		if pub := readPublicKey(id); pub != "" {
			return pub, false, nil
		}
	}
	keyPath := filepath.Join(dir, "freeholdy_github")
	r := runner.Run("ssh-keygen", "-t", "ed25519", "-N", "", "-C", "freeholdy@"+config.S.BaseDomain(), "-f", keyPath)
	if !r.OK() {
		msg := strings.TrimSpace(r.Stderr)
		if msg == "" {
			msg = "ssh-keygen failed"
		}
		return "", false, errors.New(msg)
	}
	if githubIdentityFile() == "" {
		cfg := filepath.Join(dir, "config")
		existed := fileExists(cfg)
		f, err := os.OpenFile(cfg, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return "", false, err
		}
		fmt.Fprintf(f, "\nHost github.com\n    HostName github.com\n    User git\n    IdentityFile %s\n    IdentitiesOnly yes\n    StrictHostKeyChecking accept-new\n", keyPath)
		f.Close()
		if !existed {
			os.Chmod(cfg, 0o600)
		}
	}
	pub := readPublicKey(keyPath)
	if pub == "" {
		return "", false, errors.New("generated key but could not read its public half")
	}
	return pub, true, nil
}

var userinfoRE = regexp.MustCompile(`^(https?://)[^/@]*@`)

// PublicGitURL strips http(s) userinfo (a PAT) from an origin before it is shown.
func PublicGitURL(url *string) *string {
	if url == nil {
		return nil
	}
	s := userinfoRE.ReplaceAllString(*url, "$1")
	return &s
}

// DeployFromGit wipes the project dir, clones url into it, provisions and launches the
// build. Records the origin. Returns (job key, detected mode). On failure the project row
// is put back as it was (undo, when set, is called too — e.g. to drop a row the caller
// just created) and the cloned tree is removed.
func DeployFromGit(p *models.Project, url string, branch *string, undo func()) (string, string, error) {
	snapshot := *p
	dir := absProjectDir(p.Name)
	os.RemoveAll(dir)
	fail := func(err error) (string, string, error) {
		os.RemoveAll(dir)
		*p = snapshot
		p.Save(DB)
		if undo != nil {
			undo()
		}
		return "", "", err
	}
	ok, msg := GitClone(url, dir, deref(branch))
	if !ok {
		detail := "git clone failed: " + msg
		if IsAuthFailure(msg) {
			detail += " — this looks like an SSH auth problem. Run `fhcli get-git-key` (or click " +
				"'git key' in the web UI) to get the server's public key, add it to GitHub, then retry."
		}
		return fail(apierr.New(http.StatusBadRequest, detail))
	}
	mode, err := Autoprovision(p, dir)
	if err != nil {
		return fail(err)
	}
	if mode == "" {
		return fail(apierr.New(http.StatusBadRequest, "no Dockerfile or docker-compose.yml found in the repository root"))
	}
	if err := p.Reload(DB); err != nil {
		return fail(err)
	}
	p.GitURL = strPtr(url)
	if branch != nil {
		p.GitBranch = strPtr(*branch)
	} else {
		p.GitBranch = nil
	}
	p.Source = strPtr("git")
	if err := p.Save(DB); err != nil {
		return fail(err)
	}
	key, err := LaunchDeploy(p, "")
	if err != nil {
		return "", "", err
	}
	return key, mode, nil
}

// GitHubKeyPath is the private key behind the `Host github.com` block (or the default).
func GitHubKeyPath() string {
	if id := githubIdentityFile(); id != "" {
		return id
	}
	return filepath.Join(sshDir(), "freeholdy_github")
}
