package compose

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
)

// MaxFile is the largest compose file the gate opens or writes.
const MaxFile = 512 << 10

// File is one compose file as it is on the host now.
type File struct {
	Path  string `json:"path"`
	Text  string `json:"text"`
	Hash  string `json:"hash,omitempty"`
	Link  bool   `json:"link,omitempty"` // the path itself is a symlink
	Error string `json:"error,omitempty"`
}

// Info is what the project's folder holds.
type Info struct {
	Files    []File `json:"files"`
	Real     string `json:"real,omitempty"`     // the folder, with its links followed
	EnvFile  bool   `json:"envFile"`            // it has a .env, whose content is never read
	Git      string `json:"git,omitempty"`      // the git checkout the folder is in
	Override string `json:"override,omitempty"` // an override file the project does not use
	Outside  bool   `json:"outside,omitempty"`  // links lead the file out of the folder
	EnvAway  string `json:"envAway,omitempty"`  // a variables file that links lead out of the folder
	// Undo is set when the file was saved from here, did not start since, and the last one
	// that worked is next to it (see run.sh).
	Undo bool `json:"undo,omitempty"`
}

// Names compose picks up by itself, the second list next to one of the first.
var (
	defaultNames  = []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"}
	overrideNames = []string{"compose.override.yml", "compose.override.yaml", "docker-compose.override.yml", "docker-compose.override.yaml"}
)

// errNoRoot means the host's files are not mounted where Read was told.
var errNoRoot = errors.New("the server's files are not mounted")

// Hash names a file's content.
func Hash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Read opens the project's files below hostRoot, where the host's / is mounted. When it is
// not allowed to look somewhere the whole answer is that error (fs.ErrPermission): half an
// answer could hide a git checkout.
func Read(hostRoot string, s Source) (*Info, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(hostRoot)
	if hostRoot == "" || err != nil {
		return nil, errNoRoot
	}
	defer root.Close()
	in := &Info{}
	starts, total := []string{}, 0
	dir, err := resolve(root, s.Dir)
	if err == nil {
		starts, in.Real = append(starts, dir), path.Clean("/"+dir)
		if in.EnvFile, err = exists(root, path.Join(dir, ".env")); err != nil {
			return nil, err
		}
		vars := s.Env
		if len(vars) == 0 {
			vars = []string{path.Join(s.Dir, ".env")}
		}
		for _, p := range vars {
			away, err := leadsAway(root, dir, p)
			if err != nil {
				return nil, err
			}
			if away {
				in.EnvAway = p
				break
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, p := range s.Files {
		f, at, err := readFile(root, p)
		if err != nil {
			return nil, err
		}
		if total += len(f.Text); total > 2*MaxFile {
			f.Text, f.Error = "", "Not shown: this project's files are too large together."
		}
		in.Files = append(in.Files, f)
		if at != "" {
			starts = append(starts, path.Dir(at))
			in.Outside = in.Outside || !under(path.Clean("/"+at), path.Clean("/"+dir))
			if in.Undo, err = canUndo(root, at, f.Hash); err != nil {
				return nil, err
			}
		}
	}
	for _, d := range starts {
		if in.Git == "" {
			if in.Git, err = gitCheckout(root, d); err != nil {
				return nil, err
			}
		}
	}
	if len(s.Files) == 1 && path.Dir(s.Files[0]) == s.Dir && slices.Contains(defaultNames, path.Base(s.Files[0])) && dir != "" {
		for _, n := range overrideNames {
			ok, err := exists(root, path.Join(dir, n))
			if err != nil {
				return nil, err
			}
			if ok {
				in.Override = n
				break
			}
		}
	}
	return in, nil
}

// readFile reads one compose file and says where it really is. Only being refused is an
// error of the whole read; anything else is shown in the file's place.
func readFile(root *os.Root, p string) (f File, at string, err error) {
	f.Path = p
	bad := func(err error) (File, string, error) {
		switch {
		case errors.Is(err, fs.ErrPermission):
			return f, "", err
		case errors.Is(err, fs.ErrNotExist):
			f.Error = "This file is no longer on the server."
		default:
			f.Error = "This file cannot be read: " + reason(err)
		}
		return f, at, nil
	}
	dir, err := resolve(root, path.Dir(p))
	if err != nil {
		return bad(err)
	}
	fi, err := root.Lstat(path.Join(dir, path.Base(p)))
	if err != nil {
		return bad(err)
	}
	f.Link = fi.Mode()&fs.ModeSymlink != 0
	if at, err = resolve(root, p); err != nil {
		return bad(err)
	}
	if !isYAML(at) {
		return bad(errors.New("it is a link to something that is not a .yml or .yaml file"))
	}
	// Without waiting, should it be a pipe.
	fd, err := root.OpenFile(at, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return bad(err)
	}
	defer fd.Close()
	if fi, err = fd.Stat(); err != nil {
		return bad(err)
	}
	if !fi.Mode().IsRegular() {
		return bad(errors.New("it is not a regular file"))
	}
	b, err := io.ReadAll(io.LimitReader(fd, MaxFile+1))
	switch {
	case err != nil:
		return bad(err)
	case len(b) > MaxFile:
		return bad(fmt.Errorf("it is larger than %d KB", MaxFile>>10))
	case !utf8.Valid(b) || slices.Contains(b, 0):
		return bad(errors.New("it is not plain text"))
	}
	f.Text, f.Hash = string(b), Hash(b)
	return f, at, nil
}

// reason is an error without the path it names, which is the one inside this container.
func reason(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

func exists(root *os.Root, p string) (bool, error) {
	_, err := root.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// leadsAway reports whether p is there but links lead it out of dir, or nowhere. The job
// container has only the project's folder, and compose takes a .env it cannot open for none.
func leadsAway(root *os.Root, dir, p string) (bool, error) {
	parent, err := resolve(root, path.Dir(p))
	if err == nil {
		_, err = root.Lstat(path.Join(parent, path.Base(p)))
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	at, err := resolve(root, p)
	if errors.Is(err, fs.ErrPermission) {
		return false, err
	}
	return err != nil || !under(path.Clean("/"+at), path.Clean("/"+dir)), nil
}

// canUndo reads the marks run.sh leaves next to a compose file.
func canUndo(root *os.Root, file, hash string) (bool, error) {
	dir, name := path.Split(file)
	pending := dir + "." + name + ".gate-pending"
	for _, p := range []string{dir + name + ".gate-backup", pending} {
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !fi.Mode().IsRegular() || p == pending && fi.Size() > 100 {
			return false, nil
		}
	}
	b, err := root.ReadFile(pending)
	if errors.Is(err, fs.ErrNotExist) { // a job just ended
		return false, nil
	}
	return err == nil && hash != "" && strings.TrimSpace(string(b)) == hash, err
}

// gitCheckout looks for .git in dir and every folder above it.
func gitCheckout(root *os.Root, dir string) (string, error) {
	for {
		ok, err := exists(root, path.Join(dir, ".git"))
		if err != nil {
			return "", err
		}
		if ok {
			return path.Clean("/" + dir), nil
		}
		if dir == "." {
			return "", nil
		}
		dir = path.Dir(dir)
	}
}

// resolve follows the symlinks of a host path the way the host would: an absolute link
// starts again at the host's root, not at this container's. The answer is relative to root
// and has no links left; opening it through root keeps it inside even if that changes.
func resolve(root *os.Root, p string) (string, error) {
	rest := strings.Split(p, "/")
	cur := "."
	for links := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			cur = path.Dir(cur)
			continue
		}
		next := path.Join(cur, part)
		fi, err := root.Lstat(next)
		if err != nil {
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if links++; links > 40 {
			return "", errors.New("too many symbolic links")
		}
		to, err := root.Readlink(next)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(to, "/") {
			cur = "."
		}
		rest = append(strings.Split(to, "/"), rest...)
	}
	return cur, nil
}
