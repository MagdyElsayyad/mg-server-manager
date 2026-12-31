package store

import "time"

// DBBackup is where a server backs up its database containers to, when, and which ones.
// Results are kept apart, in dbbackups.json.
type DBBackup struct {
	Kind string     `json:"kind"` // folder | s3
	Dir  string     `json:"dir,omitempty"`
	S3   DBBackupS3 `json:"s3,omitzero"`
	// ID tells this server's backups and locks apart from another's at the same destination.
	ID string `json:"id"`
	// Password encrypts the repository. Without it no backup can be read.
	Password string `json:"password"`
	// Passwords holds, by repository, the password a job last opened it with. It brings the
	// right one back when somebody returns to an earlier destination, and has one entry for
	// each destination that was ever used.
	Passwords map[string]string `json:"passwords,omitempty"`
	// Ready is set once a job opened the repository at this destination: from then on a
	// missing one is an error (a disk that is not mounted), not a reason to start a new one.
	Ready      bool                  `json:"ready,omitempty"`
	At         string                `json:"at"` // HH:MM in the server's time zone
	KeepDaily  int                   `json:"keepDaily"`
	KeepWeekly int                   `json:"keepWeekly"`
	TestWeekly bool                  `json:"testWeekly,omitempty"`
	DBs        map[string]DBBackupDB `json:"dbs,omitempty"` // by container name
}

// DBBackupS3 is an S3-compatible bucket.
type DBBackupS3 struct {
	Endpoint string `json:"endpoint"` // https://host[:port]
	Bucket   string `json:"bucket"`
	Prefix   string `json:"prefix,omitempty"`
	Region   string `json:"region,omitempty"`
	KeyID    string `json:"keyId"`
	Secret   string `json:"secret"`
}

// DBBackupDB is one database container that is backed up daily.
type DBBackupDB struct {
	At string `json:"at,omitempty"` // its own time; empty for the server's
	// From is when its schedule was last set: an earlier time of day was not missed.
	From time.Time `json:"from"`
}
