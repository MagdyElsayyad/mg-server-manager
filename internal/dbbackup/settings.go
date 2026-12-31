package dbbackup

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"servergate/internal/auth"
	"servergate/internal/deploy"
	"servergate/internal/store"
)

const (
	KindFolder = "folder"
	KindS3     = "s3"

	DefaultAt         = "03:00"
	DefaultKeepDaily  = 7
	DefaultKeepWeekly = 4
)

// Settings is what the panel sends and gets: never the repository password or the S3
// secret, only whether they are set.
type Settings struct {
	Kind       string `json:"kind"`
	Dir        string `json:"dir"`
	Endpoint   string `json:"endpoint"`
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
	Region     string `json:"region"`
	KeyID      string `json:"keyId"`
	HasSecret  bool   `json:"hasSecret"`
	At         string `json:"at"`
	KeepDaily  int    `json:"keepDaily"`
	KeepWeekly int    `json:"keepWeekly"`
	TestWeekly bool   `json:"testWeekly"`
}

// Input is Settings with the secrets a person typed. Empty ones keep what is stored.
type Input struct {
	Settings
	Secret   string `json:"secret"`
	Password string `json:"password"`
	// StartNew lets the next backup make a new repository where one is known to have been.
	StartNew bool `json:"startNew"`
}

// View is the settings without their secrets.
func View(b *store.DBBackup) Settings {
	if b == nil {
		return Settings{At: DefaultAt, KeepDaily: DefaultKeepDaily, KeepWeekly: DefaultKeepWeekly}
	}
	return Settings{Kind: b.Kind, Dir: b.Dir, Endpoint: b.S3.Endpoint, Bucket: b.S3.Bucket, Prefix: b.S3.Prefix,
		Region: b.S3.Region, KeyID: b.S3.KeyID, HasSecret: b.S3.Secret != "", At: b.At, KeepDaily: b.KeepDaily,
		KeepWeekly: b.KeepWeekly, TestWeekly: b.TestWeekly}
}

var (
	nameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,199}$`)
	atRe   = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	// Strict, because these also appear in the restore commands the page shows.
	endpointRe = regexp.MustCompile(`^https?://[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	bucketRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixRe   = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
	regionRe   = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	keyRe      = regexp.MustCompile(`^[!-~]{1,256}$`)
)

// ValidName reports whether a container name is one Docker could have given.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// Repo is the destination as restic names it, seen from the server itself.
func Repo(b *store.DBBackup) string {
	if b.Kind == KindS3 {
		return "s3:" + strings.TrimSuffix(b.S3.Endpoint+"/"+b.S3.Bucket+"/"+b.S3.Prefix, "/")
	}
	return b.Dir
}

// Apply checks in and turns it into the settings to store. cur is what is stored now,
// nil at first. newPassword is set when a repository password was generated, to be shown.
func Apply(cur *store.DBBackup, in Input, now time.Time) (next *store.DBBackup, newPassword string, err error) {
	b := &store.DBBackup{Kind: in.Kind, At: in.At, KeepDaily: in.KeepDaily, KeepWeekly: in.KeepWeekly, TestWeekly: in.TestWeekly}
	if cur != nil {
		b.ID, b.Password, b.Passwords, b.DBs = cur.ID, cur.Password, cur.Passwords, cur.DBs
	}
	if b.ID == "" {
		b.ID = newID()
	}
	switch in.Kind {
	case KindFolder:
		b.Dir = strings.TrimSpace(in.Dir)
		if len(b.Dir) > 500 || deploy.CheckDir(b.Dir) != nil {
			return nil, "", errors.New("give the backups a folder of their own, such as /var/backups/databases: an absolute path with letters, digits and . _ - only, not a system folder such as /etc and not a top folder such as /mnt itself")
		}
	case KindS3:
		s, err := checkS3(in)
		if err != nil {
			return nil, "", err
		}
		if s.Secret == "" {
			// The stored secret goes only to the place it was entered for.
			if cur == nil || cur.S3.Secret == "" || cur.S3.Endpoint != s.Endpoint || cur.S3.KeyID != s.KeyID {
				return nil, "", errors.New("enter the secret key that belongs to this endpoint and access key")
			}
			s.Secret = cur.S3.Secret
		}
		b.S3 = s
	default:
		return nil, "", errors.New("choose where the backups go: a folder on this server or S3 storage")
	}
	if !atRe.MatchString(b.At) {
		return nil, "", errors.New("give the time of day as HH:MM, such as 03:00")
	}
	if b.KeepDaily < 1 || b.KeepDaily > 366 || b.KeepWeekly < 0 || b.KeepWeekly > 520 {
		return nil, "", errors.New("keep 1 to 366 daily backups and 0 to 520 weekly ones")
	}
	known := b.Passwords[Repo(b)]
	// A new repository was asked for here and no backup has made it yet.
	pending := cur != nil && Repo(cur) == Repo(b) && !cur.Ready && known != ""
	switch {
	case in.Password != "" && in.Password != known:
		if err := checkPassword(in.Password); err != nil {
			return nil, "", err
		}
		if known != "" && !in.StartNew && !pending {
			return nil, "", errors.New("the gate already has the password that opens the backups at this destination: leave the password empty, or choose another destination")
		}
		b.Password = in.Password
	case in.Password == "" && pending:
		// Keeps the password that was typed for it. If the earlier repository turns out to be
		// there after all, learn goes back to the known one.
	case known != "":
		b.Password = known
	case b.Password == "":
		b.Password = auth.RandomToken(24)
		newPassword = b.Password
	}
	if cur != nil && Repo(cur) == Repo(b) {
		b.Ready = cur.Ready
	} else {
		b.Ready = known != ""
	}
	if in.StartNew {
		b.Ready = false
	}
	if cur != nil && cur.At != b.At {
		// The new time of today may be over already: that is not a missed backup.
		dbs := map[string]store.DBBackupDB{}
		for name, d := range cur.DBs {
			if d.At == "" {
				d.From = now
			}
			dbs[name] = d
		}
		b.DBs = dbs
	}
	return b, newPassword, nil
}

func checkS3(in Input) (store.DBBackupS3, error) {
	s := store.DBBackupS3{Endpoint: strings.TrimRight(strings.TrimSpace(in.Endpoint), "/"), Bucket: strings.TrimSpace(in.Bucket),
		Prefix: strings.Trim(strings.TrimSpace(in.Prefix), "/"), Region: strings.TrimSpace(in.Region),
		KeyID: strings.TrimSpace(in.KeyID), Secret: strings.TrimSpace(in.Secret)}
	if u, err := url.Parse(s.Endpoint); err != nil || !endpointRe.MatchString(s.Endpoint) || u.Hostname() == "" {
		return s, errors.New("give the S3 endpoint as https://host, without the bucket, such as https://s3.eu-central-1.amazonaws.com")
	}
	if !bucketRe.MatchString(s.Bucket) || strings.Contains(s.Bucket, "..") {
		return s, errors.New("give the bucket's name: 3 to 63 lower-case letters, digits, dots and dashes")
	}
	if s.Prefix != "" && (len(s.Prefix) > 200 || !prefixRe.MatchString(s.Prefix)) {
		return s, errors.New("the folder in the bucket may hold letters, digits, . _ - and / only")
	}
	if s.Region != "" && !regionRe.MatchString(s.Region) {
		return s, errors.New("the region may hold lower-case letters, digits and dashes only")
	}
	if !keyRe.MatchString(s.KeyID) {
		return s, errors.New("enter the access key ID")
	}
	if s.Secret != "" && !keyRe.MatchString(s.Secret) {
		return s, errors.New("the secret key holds characters that no S3 secret key has")
	}
	return s, nil
}

func checkPassword(p string) error {
	if len(p) < 8 || len(p) > 256 || strings.TrimSpace(p) != p || strings.ContainsFunc(p, unicode.IsControl) {
		return errors.New("the backup password must be 8 to 256 characters, with no line breaks and no space at either end")
	}
	return nil
}

// SetDatabase turns the daily backup of one container on or off, with its own time or ("")
// the server's.
func SetDatabase(b *store.DBBackup, name string, on bool, at string, now time.Time) error {
	if !ValidName(name) {
		return errors.New("invalid container name")
	}
	if !on {
		if b != nil {
			delete(b.DBs, name)
		}
		return nil
	}
	if b == nil || b.Kind == "" {
		return errors.New("choose where the backups go first, under Settings")
	}
	if at != "" && !atRe.MatchString(at) {
		return errors.New("give the time of day as HH:MM, such as 03:00")
	}
	cur, had := b.DBs[name]
	if had && cur.At == at {
		return nil
	}
	if !had && len(b.DBs) >= maxDatabases {
		return fmt.Errorf("at most %d databases can be backed up on one server", maxDatabases)
	}
	if b.DBs == nil {
		b.DBs = map[string]store.DBBackupDB{}
	}
	b.DBs[name] = store.DBBackupDB{At: at, From: now}
	return nil
}
