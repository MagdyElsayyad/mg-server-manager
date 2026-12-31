// Package compose shows the compose files of the projects on this server, and changes
// one: the new file is checked, put in place and applied by a short-lived container that
// has the project's folder and the Docker socket (the gate itself cannot write to the host).
package compose

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"servergate/internal/docker"
)

// Labels docker compose puts on every container it makes.
const (
	labelProject = "com.docker.compose.project"
	labelDir     = "com.docker.compose.project.working_dir"
	labelFiles   = "com.docker.compose.project.config_files"
	labelEnv     = "com.docker.compose.project.environment_file" // only with --env-file
	labelOneOff  = "com.docker.compose.oneoff"
)

const maxFiles = 10

var projectRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)

// ValidProject reports whether name can be a compose project's name.
func ValidProject(name string) bool { return projectRe.MatchString(name) }

// Source is where a project's files are on the host, and how it was started.
type Source struct {
	Dir   string   `json:"dir"`
	Files []string `json:"files"`
	Env   []string `json:"env,omitempty"` // files given with --env-file
	// Mixed is set when the project's containers do not agree: these are the newest one's.
	Mixed bool `json:"-"`
}

// ErrNoProject means no container on this server belongs to the project.
var ErrNoProject = errors.New("no container on this server belongs to this compose project")

// Find returns the containers of a project and where their files are.
func Find(list []docker.Container) (Source, error) {
	var newest *docker.Container
	mixed := false
	same := func(a, b *docker.Container) bool {
		for _, l := range []string{labelDir, labelFiles, labelEnv} {
			if a.Labels[l] != b.Labels[l] {
				return false
			}
		}
		return true
	}
	for i := range list {
		c := &list[i]
		if strings.EqualFold(c.Labels[labelOneOff], "true") {
			continue // left by `docker compose run`
		}
		if newest != nil && !same(newest, c) {
			mixed = true
		}
		if newest == nil || c.Created > newest.Created {
			newest = c
		}
	}
	if newest == nil {
		return Source{}, ErrNoProject
	}
	s, err := parseLabels(newest.Labels)
	s.Mixed = mixed
	return s, err
}

// parseLabels reads the paths out of a container's labels. An image can carry any label,
// so they are checked like input from outside.
func parseLabels(l map[string]string) (Source, error) {
	s := Source{Dir: l[labelDir]}
	if s.Dir == "" || l[labelFiles] == "" {
		return s, errors.New("Docker does not know where this project's compose file is: it was not started from a file")
	}
	s.Files = strings.Split(l[labelFiles], ",")
	if l[labelEnv] != "" {
		s.Env = strings.Split(l[labelEnv], ",")
	}
	return s, s.check()
}

func (s Source) check() error {
	if len(s.Files) == 0 || len(s.Files) > maxFiles || len(s.Env) > maxFiles {
		return fmt.Errorf("the gate shows projects made of 1 to %d compose files", maxFiles)
	}
	for _, p := range slices.Concat([]string{s.Dir}, s.Files, s.Env) {
		if !validPath(p) {
			return fmt.Errorf("Docker gives %q as a path of this project, which is not a full path on the server", p)
		}
	}
	for _, f := range s.Files {
		if !isYAML(f) {
			return fmt.Errorf("%s is not a .yml or .yaml file, so the gate does not open it", f)
		}
	}
	return nil
}

func validPath(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p && len(p) <= 4096 && utf8.ValidString(p) &&
		!strings.ContainsFunc(p, unicode.IsControl)
}

func isYAML(p string) bool {
	e := strings.ToLower(path.Ext(p))
	return e == ".yml" || e == ".yaml"
}

func under(p, dir string) bool { return dir == "/" || strings.HasPrefix(p, dir+"/") }

// Folders the job container has its own of: mounting the host's over them would break it.
var systemDirs = []string{"/bin", "/boot", "/dev", "/lib", "/lib64", "/proc", "/run", "/sbin", "/sys", "/usr", "/var/run"}

func mountable(dir string) bool {
	if dir == "/" || dir == "/etc" || dir == "/var" || dir == jobDir || under(dir, jobDir) {
		return false
	}
	for _, d := range systemDirs {
		if dir == d || under(dir, d) {
			return false
		}
	}
	return true
}

// Locked says why the gate will not change or apply this project's file, or "" when it will.
func Locked(s Source, in *Info) string {
	switch {
	case s.Mixed:
		return "This project's containers were started from different compose files or folders, so the gate cannot tell which one is right. On the server, run docker compose up -d --force-recreate in the right folder, then open this again. That restarts every container of the project."
	case len(s.Files) != 1:
		return "This project is made of more than one compose file. The gate only edits projects with a single file: change these on the server."
	case in.Git != "":
		return "This folder is a git checkout (" + in.Git + "). Edit the file in its repository and deploy it from there, or the next deploy would undo the change."
	case in.Files[0].Error != "":
		return "The gate cannot read this project's compose file, so it cannot change it."
	case in.Files[0].Link:
		return "The compose file is a symbolic link. Edit the file it points to on the server."
	case !under(s.Files[0], s.Dir) || in.Outside:
		return "The compose file is outside the project's folder. Edit it on the server."
	case !mountable(s.Dir):
		return "The gate does not change files in " + s.Dir + ". Edit it on the server."
	case in.Override != "":
		return in.Override + " is next to this file, but the project was started without it. The gate only edits projects with a single file: change these on the server, or move the override file away if it is not used."
	}
	for _, e := range s.Env {
		if !under(e, s.Dir) {
			return "The project uses the variables file " + e + ", which is outside its folder. Edit and apply it on the server."
		}
	}
	if in.EnvAway != "" {
		return "The project's variables file " + in.EnvAway + " is a link that leads out of the project's folder. The gate only has that folder when it applies the file, so the values would be missing. Edit and apply it on the server."
	}
	return ""
}
