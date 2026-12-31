package deploy

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Spec is one deploy, as the core sends it to a server. It carries the credentials:
// a server keeps nothing of an app between deploys.
type Spec struct {
	App        string   `json:"app"`              // app ID
	Target     string   `json:"target,omitempty"` // the app's target: one folder on this server
	Name       string   `json:"name"`             // app name, for logs
	Server     string   `json:"server,omitempty"`
	Repo       string   `json:"repo"`
	Branch     string   `json:"branch"`
	Commit     string   `json:"commit,omitempty"` // empty: the branch's tip
	Auth       string   `json:"auth"`
	Key        string   `json:"key,omitempty"`
	Token      string   `json:"token,omitempty"`
	KnownHosts string   `json:"knownHosts,omitempty"`
	Dir        string   `json:"dir"`
	Command    string   `json:"command"`
	EnvFile    string   `json:"envFile,omitempty"`
	Env        []EnvVar `json:"env,omitempty"` // exported to Command
	TimeoutMin int      `json:"timeoutMin"`
	Trigger    string   `json:"trigger"` // manual | webhook | poll | redeploy
	User       string   `json:"user,omitempty"`
	// PausePeaks asks the server to record no usage peaks while this deploy runs.
	PausePeaks bool `json:"pausePeaks,omitempty"`
	// CheckUp makes the deploy fail unless the app's containers come up within this many
	// seconds after the command. 0, or a server too old to know it: no check.
	CheckUp int `json:"checkUp,omitempty"`
	// CheckSkip lists folders inside Dir that hold other checkouts: the check leaves
	// their containers out.
	CheckSkip []string `json:"checkSkip,omitempty"`
}

// EnvVar is an environment variable of the deploy command.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

const (
	MaxEnvVars = 200
	MaxEnvSize = 64 << 10 // names and values together
)

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// Names the runner itself depends on.
var envReserved = map[string]bool{"HOME": true, "PATH": true, "PWD": true, "OLDPWD": true, "SHELL": true, "IFS": true,
	"DOCKER_HOST": true, "SSH_AUTH_SOCK": true}

// CheckEnv validates the environment variables of a deploy command.
func CheckEnv(vars []EnvVar) error {
	if len(vars) > MaxEnvVars {
		return fmt.Errorf("at most %d environment variables", MaxEnvVars)
	}
	seen := map[string]bool{}
	size := 0
	for _, v := range vars {
		if !envNameRe.MatchString(v.Name) {
			return fmt.Errorf("%q is not a valid variable name: use letters, digits and _, not starting with a digit", v.Name)
		}
		up := strings.ToUpper(v.Name)
		if envReserved[up] || strings.HasPrefix(up, "MG_") || strings.HasPrefix(up, "GIT_") {
			return fmt.Errorf("%s is reserved for the deploy runner: choose another name", v.Name)
		}
		if seen[v.Name] {
			return fmt.Errorf("the variable %s is listed twice", v.Name)
		}
		seen[v.Name] = true
		if strings.ContainsRune(v.Value, 0) {
			return fmt.Errorf("the value of %s contains a NUL character", v.Name)
		}
		size += len(v.Name) + len(v.Value)
	}
	if size > MaxEnvSize {
		return errors.New("the environment variables can be at most 64 KB together")
	}
	return nil
}

// Run states.
const (
	StateWaiting   = "waiting"  // behind another copy of the app on the same server
	StateStarting  = "starting" // the core is asking the server to start it
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCanceled  = "canceled"
)

// Run is one deploy on one server, as that server reports it.
type Run struct {
	ID       string    `json:"id"`
	App      string    `json:"app"`
	Target   string    `json:"target,omitempty"`
	Commit   string    `json:"commit,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Trigger  string    `json:"trigger,omitempty"`
	User     string    `json:"user,omitempty"`
	State    string    `json:"state"`
	ExitCode int       `json:"exitCode"`
	Message  string    `json:"message,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	// CheckUp is the wait for the app to come up that the server was given and will
	// check. 0 from a server too old to check: the core can tell it did not.
	CheckUp int `json:"checkUp,omitempty"`
}

// Finished reports whether a state is final.
func Finished(state string) bool {
	return state == StateSucceeded || state == StateFailed || state == StateCanceled
}

const (
	DefaultCommand = "docker compose up -d --build --remove-orphans"
	DefaultTimeout = 20
	MaxTimeout     = 120
)

var (
	idRe     = regexp.MustCompile(`^[a-z0-9]{4,32}$`)
	dirRe    = regexp.MustCompile(`^/[a-zA-Z0-9._/-]+$`)
	commitRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
)

// System folders an app may not be checked out into, or below.
var forbidden = []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc",
	"/run", "/sbin", "/sys", "/usr", "/var/lib/docker", "/var/run", "/snap"}

// Exactly these may not be the folder itself, but may hold one.
var parentsOnly = []string{"/", "/opt", "/srv", "/home", "/root", "/var", "/var/lib", "/tmp", "/mnt", "/data"}

// CheckDir validates the folder an app lives in on a server's host.
func CheckDir(d string) error {
	if !dirRe.MatchString(d) || path.Clean(d) != d {
		return fmt.Errorf("%q: give an absolute folder such as /opt/apps/my-app (letters, digits, . _ - and /)", d)
	}
	for _, p := range parentsOnly {
		if d == p {
			return fmt.Errorf("%s is too broad: use a folder of its own, such as %s/my-app", d, strings.TrimSuffix(p, "/"))
		}
	}
	for _, p := range forbidden {
		if d == p || strings.HasPrefix(d, p+"/") {
			return fmt.Errorf("%s is a system folder: apps cannot live there", p)
		}
	}
	return nil
}

// Check validates a spec on the server side.
func (s *Spec) Check() error {
	if !idRe.MatchString(s.App) {
		return errors.New("invalid app id")
	}
	if s.Target != "" && !idRe.MatchString(s.Target) {
		return errors.New("invalid target id")
	}
	rem, err := ParseRemote(s.Repo)
	if err != nil {
		return err
	}
	if err := CheckAccess(rem, s.Auth); err != nil {
		return err
	}
	if !ValidBranch(s.Branch) {
		return fmt.Errorf("invalid branch %q", s.Branch)
	}
	if s.Commit != "" && !commitRe.MatchString(s.Commit) {
		return fmt.Errorf("invalid commit %q", s.Commit)
	}
	switch s.Auth {
	case "key":
		if s.Key == "" {
			return errors.New("the deploy key is missing")
		}
	case "token":
		if s.Token == "" {
			return errors.New("the access token is missing")
		}
	case "none":
	default:
		return fmt.Errorf("unknown access %q", s.Auth)
	}
	if err := CheckDir(s.Dir); err != nil {
		return err
	}
	if strings.TrimSpace(s.Command) == "" || len(s.Command) > 16<<10 {
		return errors.New("the deploy command must be 1 to 16384 characters")
	}
	if len(s.EnvFile) > 64<<10 {
		return errors.New("the .env file can be at most 64 KB")
	}
	if err := CheckEnv(s.Env); err != nil {
		return err
	}
	if s.TimeoutMin < 1 || s.TimeoutMin > MaxTimeout {
		s.TimeoutMin = DefaultTimeout
	}
	if err := CheckUpLimit(s.CheckUp, s.TimeoutMin); err != nil {
		return err
	}
	return checkSkipDirs(s.Dir, s.CheckSkip)
}

// runScript is the runner's entry point. It reads its settings from /mg-deploy/vars
// and the secrets from files, so neither shows in `docker inspect`, and deletes the
// secrets when it ends.
const runScript = `#!/bin/sh
set -eu
. /mg-deploy/vars
trap 'rm -f /mg-deploy/key /mg-deploy/basic /mg-deploy/env /mg-deploy/envvars' EXIT
say() { printf '==> %s\n' "$*"; }

export HOME=/tmp/mg-home GIT_TERMINAL_PROMPT=0
# Code is fetched only over encrypted protocols, submodules and redirects included.
export GIT_ALLOW_PROTOCOL=https:ssh
mkdir -p "$HOME"
git config --global --add safe.directory '*'
git config --global advice.detachedHead false
git config --global init.defaultBranch "$MG_BRANCH"
case "$MG_AUTH" in
key)
  chmod 600 /mg-deploy/key
  export GIT_SSH_COMMAND="ssh -i /mg-deploy/key -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=/mg-deploy/known_hosts"
  ;;
token)
  export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="http.$MG_TOKEN_PREFIX.extraHeader" GIT_CONFIG_VALUE_0="Authorization: Basic $(cat /mg-deploy/basic)"
  ;;
esac

say "Deploying $MG_NAME ($MG_BRANCH) into $MG_DIR"
mkdir -p "$MG_DIR"
cd "$MG_DIR"
# A .git that git cannot open (a broken symlink, a submodule's or worktree's gitfile
# whose repository is not here, or a broken folder) would make every git command below
# fail: set it aside.
if { [ -e .git ] || [ -L .git ]; } && ! git rev-parse --git-dir >/dev/null 2>&1; then
  if [ -L .git ]; then
    say "Removing a broken .git symlink"
    rm -f .git
  elif [ -f .git ]; then
    say "Removing a .git file that points to a repository that is not here: $(head -c 200 .git)"
    rm -f .git
  else
    bad=".git.broken-$(date +%s)"
    say "The .git folder here is not a valid repository: moving it to $bad"
    mv .git "$bad"
  fi
fi
if [ ! -e .git ]; then
  say "First deploy here: setting up the checkout"
  git init -q .
  git remote add origin "$MG_REPO"
else
  git remote set-url origin "$MG_REPO" 2>/dev/null || git remote add origin "$MG_REPO"
fi
say "Fetching $MG_BRANCH"
git fetch --prune --no-tags origin "+refs/heads/$MG_BRANCH:refs/remotes/origin/$MG_BRANCH"
target="origin/$MG_BRANCH"
if [ -n "$MG_COMMIT" ]; then
  target="$MG_COMMIT"
  git cat-file -e "$MG_COMMIT^{commit}" 2>/dev/null || git fetch --no-tags origin "$MG_COMMIT"
fi
git checkout -q -f -B "$MG_BRANCH" "$target"
if [ -f .gitmodules ]; then
  say "Updating submodules"
  git submodule sync -q --recursive
  git submodule update -q --init --recursive
fi
MG_COMMIT=$(git rev-parse HEAD)
export MG_COMMIT
say "Commit $MG_COMMIT"
say "$(git log -1 --format='%h %s (%an, %ar)')"
# Git is done: the deploy command, and whatever it starts, gets none of its credentials.
unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 GIT_SSH_COMMAND GIT_ALLOW_PROTOCOL
if [ -f /mg-deploy/env ]; then
  cp /mg-deploy/env .env
  chmod 600 .env
  say "Wrote .env"
fi
if [ -f /mg-deploy/envvars ]; then
  # Set only now, so they cannot change how git fetched the code.
  . /mg-deploy/envvars
  say "Environment: $MG_ENV_NAMES"
fi
rm -f /mg-deploy/key /mg-deploy/basic /mg-deploy/env /mg-deploy/envvars
if [ -f /mg-deploy/check.sh ]; then sh /mg-deploy/check.sh before; fi
say "Running the deploy command"
if command -v bash >/dev/null 2>&1; then bash -e /mg-deploy/command.sh; else sh -e /mg-deploy/command.sh; fi
if [ -f /mg-deploy/check.sh ]; then sh /mg-deploy/check.sh "$MG_CHECK_UP"; fi
say "Deploy finished"
`

// CommitPrefix starts the log line where the runner names the commit it checked out.
const CommitPrefix = "==> Commit "

// Files builds the tar the runner finds at /mg-deploy.
func (s *Spec) Files() ([]byte, error) {
	r, _ := ParseRemote(s.Repo)
	vars := map[string]string{
		"MG_APP": s.App, "MG_TARGET": s.Target, "MG_NAME": s.Name, "MG_SERVER": s.Server, "MG_REPO": s.Repo, "MG_BRANCH": s.Branch,
		"MG_COMMIT": s.Commit, "MG_AUTH": s.Auth, "MG_DIR": s.Dir, "MG_TRIGGER": s.Trigger,
	}
	if s.Auth == "token" {
		vars["MG_TOKEN_PREFIX"] = r.httpPrefix()
	}
	if s.CheckUp > 0 {
		vars["MG_CHECK_UP"] = strconv.Itoa(s.CheckUp)
	}
	var v strings.Builder
	for _, k := range []string{"MG_APP", "MG_TARGET", "MG_NAME", "MG_SERVER", "MG_REPO", "MG_BRANCH", "MG_COMMIT", "MG_AUTH",
		"MG_DIR", "MG_TRIGGER", "MG_TOKEN_PREFIX", "MG_CHECK_UP"} {
		fmt.Fprintf(&v, "%s=%s\nexport %s\n", k, shellQuote(vars[k]), k)
	}
	type file struct {
		name string
		mode int64
		body string
	}
	files := []file{
		{"run.sh", 0o755, runScript},
		{"vars", 0o600, v.String()},
		{"command.sh", 0o644, strings.ReplaceAll(s.Command, "\r\n", "\n") + "\n"},
		{"known_hosts", 0o644, KnownHostsFile(s.KnownHosts)},
	}
	if s.CheckUp > 0 {
		files = append(files, file{"check.sh", 0o644, checkScript})
		if len(s.CheckSkip) > 0 {
			files = append(files, file{"check-skip", 0o644, strings.Join(s.CheckSkip, "\n") + "\n"})
		}
	}
	switch s.Auth {
	case "key":
		files = append(files, file{"key", 0o600, strings.TrimSpace(s.Key) + "\n"})
	case "token":
		files = append(files, file{"basic", 0o600, BasicAuth(r.Host, s.Token)})
	}
	if s.EnvFile != "" {
		files = append(files, file{"env", 0o600, strings.ReplaceAll(s.EnvFile, "\r\n", "\n")})
	}
	if len(s.Env) > 0 {
		var e strings.Builder
		names := make([]string, 0, len(s.Env))
		for _, ev := range s.Env {
			fmt.Fprintf(&e, "%s=%s\nexport %s\n", ev.Name, shellQuote(ev.Value), ev.Name)
			names = append(names, ev.Name)
		}
		fmt.Fprintf(&e, "MG_ENV_NAMES=%s\n", shellQuote(strings.Join(names, ", ")))
		files = append(files, file{"envvars", 0o600, e.String()})
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	if err := tw.WriteHeader(&tar.Header{Name: "mg-deploy/", Typeflag: tar.TypeDir, Mode: 0o700, ModTime: now}); err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "mg-deploy/" + f.name, Typeflag: tar.TypeReg, Mode: f.mode,
			Size: int64(len(f.body)), ModTime: now}); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
