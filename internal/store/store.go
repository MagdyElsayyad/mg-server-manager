// Package store keeps the gate's configuration in one JSON file. The data is small
// (users, domains, settings), so a file with atomic writes beats running a database.
package store

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type User struct {
	Name     string    `json:"name"`
	PassHash string    `json:"passHash"`
	Created  time.Time `json:"created"`

	TOTP *TOTP `json:"totp,omitempty"` // two-factor sign-in, nil while it is off
}

type CertStatus struct {
	State    string    `json:"state"` // none | pending | valid | error
	NotAfter time.Time `json:"notAfter"`
	Issued   time.Time `json:"issued"`
	Tried    time.Time `json:"tried"`
	Error    string    `json:"error,omitempty"`
	Names    []string  `json:"names,omitempty"`
}

// Domain connects one or more host names to an internal target.
type Domain struct {
	ID         string     `json:"id"`
	Names      []string   `json:"names"`      // first name is the primary
	TargetKind string     `json:"targetKind"` // container | host | address
	TargetHost string     `json:"targetHost"` // container name, or host/IP for address
	TargetPort int        `json:"targetPort"`
	TargetTLS  bool       `json:"targetTLS"` // upstream speaks https
	HTTPS      bool       `json:"https"`     // issue a certificate and serve 443
	ForceHTTPS bool       `json:"forceHTTPS"`
	WebSockets bool       `json:"websockets"`
	MaxBodyMB  int        `json:"maxBodyMB"`
	RateLimit  int        `json:"rateLimit"` // requests per second per visitor, 0 for no limit
	AllowIPs   []string   `json:"allowIPs"`
	Extra      string     `json:"extra"` // raw directives inside location /
	DNS        bool       `json:"dns,omitempty"`
	Enabled    bool       `json:"enabled"`
	Cert       CertStatus `json:"cert"`
	Created    time.Time  `json:"created"`
	Updated    time.Time  `json:"updated"`
}

func (d Domain) Primary() string {
	if len(d.Names) == 0 {
		return ""
	}
	return d.Names[0]
}

type AlertSettings struct {
	CPUPct        float64 `json:"cpuPct"`
	MemPct        float64 `json:"memPct"`
	MemGrowth     bool    `json:"memGrowth,omitempty"`
	DiskPct       float64 `json:"diskPct"`
	ForMinutes    int     `json:"forMinutes"`
	ContainerDown bool    `json:"containerDown"`
	CertDays      int     `json:"certDays"`
	CooldownMin   int     `json:"cooldownMin"`
	WebhookURL    string  `json:"webhookURL"`
	SMTPHost      string  `json:"smtpHost"`
	SMTPPort      int     `json:"smtpPort"`
	SMTPUser      string  `json:"smtpUser"`
	SMTPPass      string  `json:"smtpPass"`
	SMTPFrom      string  `json:"smtpFrom"`
	SMTPTo        string  `json:"smtpTo"`
	TelegramToken string  `json:"telegramToken,omitempty"`
	TelegramChat  string  `json:"telegramChat,omitempty"` // a chat's number, or a public @name
	NtfyURL       string  `json:"ntfyURL,omitempty"`      // https://server/topic
	NtfyToken     string  `json:"ntfyToken,omitempty"`    // only for a topic that needs one
}

// BotSettings switches the Telegram bot on for one private chat.
type BotSettings struct {
	// PINHash is the bcrypt hash of the PIN the bot asks for before it deletes anything.
	PINHash string `json:"pinHash"`
	// Chat is the chat the PIN was set for. The bot stops when the alerts go elsewhere,
	// so changing that chat does not hand the bot over.
	Chat string `json:"chat"`
}

func DefaultAlerts() AlertSettings {
	return AlertSettings{CPUPct: 90, MemPct: 90, DiskPct: 85, ForMinutes: 5, ContainerDown: true,
		CertDays: 14, CooldownMin: 60, SMTPPort: 587}
}

type State struct {
	Version     int           `json:"version"`
	Users       []User        `json:"users"`
	Domains     []Domain      `json:"domains"`
	Alerts      AlertSettings `json:"alerts"`
	AllowedIPs  []string      `json:"allowedIPs"`
	ACMEKey     string        `json:"acmeKey,omitempty"`
	ACMEAccount string        `json:"acmeAccount,omitempty"` // directory URL the key is registered with

	// Access to the DNS host, for certificates proven through DNS (Domain.DNS).
	DNS *DNSSettings `json:"dns,omitempty"`

	// Core only: the Telegram bot that answers and cleans up. Not part of the settings
	// backup: a restored gate starts with it off.
	Bot *BotSettings `json:"bot,omitempty"`

	// Core only: the gate's domain is proxied through Cloudflare (set in Settings).
	TrustCloudflare bool `json:"trustCloudflare,omitempty"`

	// Core only: the addresses it checks every minute (package uptime).
	Uptime *UptimeSettings `json:"uptime,omitempty"`

	// Core only: the servers it controls, and the client certificate it shows them.
	Servers []Agent  `json:"servers,omitempty"`
	CoreTLS *KeyPair `json:"coreTLS,omitempty"`

	// Agent only: the agent's own server certificate.
	AgentTLS *KeyPair `json:"agentTLS,omitempty"`

	// Core only: apps deployed from git to one or more servers.
	Apps []App `json:"apps,omitempty"`

	// Database backups of this server's own containers.
	DBBackup *DBBackup `json:"dbBackup,omitempty"`
}

// App is a git repository deployed to servers: the core clones or pulls it on each
// target server and runs the deploy command there.
type App struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Repo    string `json:"repo"`              // git@host:owner/repo.git or https://host/owner/repo.git
	Branch  string `json:"branch"`            // the branch that is deployed, and that pushes to trigger
	Auth    string `json:"auth"`              // key (deploy key) | token (HTTPS token) | none (public)
	KeyPriv string `json:"keyPriv,omitempty"` // OpenSSH private deploy key
	KeyPub  string `json:"keyPub,omitempty"`  // its public half, to add to the repository
	Token   string `json:"token,omitempty"`
	// KnownHosts pins the git server's SSH host keys (known_hosts lines), learned on
	// first contact unless the host is a well-known one.
	KnownHosts string   `json:"knownHosts,omitempty"`
	Env        []AppEnv `json:"env,omitempty"` // shared by every target, under each target's own

	// Before targets had their own folder and command, the app had one of each. Read
	// from old state files only: Normalize moves them into the targets and clears them.
	LegacyDir     string `json:"dir,omitempty"`
	LegacyCommand string `json:"command,omitempty"`
	LegacyEnvFile string `json:"envFile,omitempty"`
	LegacyTimeout int    `json:"timeoutMin,omitempty"`

	WebhookSecret string    `json:"webhookSecret"`
	AutoPaused    bool      `json:"autoPaused,omitempty"` // auto-deploy off for the whole app: no push or polled commit deploys it
	Poll          bool      `json:"poll"`
	PollMinutes   int       `json:"pollMinutes"`
	Head          string    `json:"head,omitempty"` // last commit seen on Branch
	HeadSeen      time.Time `json:"headSeen,omitzero"`
	PollError     string    `json:"pollError,omitempty"`
	Polled        time.Time `json:"polled,omitzero"`

	// Parallel deploys the app's targets on one server at the same time. Off, the
	// default, they deploy one after the other. Servers never wait for each other.
	Parallel bool `json:"parallel,omitempty"`

	Targets []AppTarget `json:"targets"`
	Created time.Time   `json:"created"`
	Updated time.Time   `json:"updated"`
}

// AppEnv is an environment variable of an app's deploy command. The panel never shows
// a secret one's value again once it is saved.
type AppEnv struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Secret bool   `json:"secret,omitempty"`
}

// AppTarget is one place an app runs: a folder on a server. A server may hold the
// same app more than once, in different folders.
type AppTarget struct {
	ID         string     `json:"id"`
	Server     string     `json:"server"`             // "local" or an agent's ID
	Dir        string     `json:"dir"`                // checkout on the server's host, the same path in the runner
	Command    string     `json:"command"`            // run in Dir after every checkout
	EnvFile    string     `json:"envFile,omitempty"`  // written as .env in Dir before every deploy
	Env        []AppEnv   `json:"env,omitempty"`      // added to App.Env, replacing a variable of the same name
	TimeoutMin int        `json:"timeoutMin"`         // the deploy is stopped after this long
	Auto       bool       `json:"auto"`               // deploy on every push to the branch
	Deployed   string     `json:"deployed,omitempty"` // commit of the last successful deploy
	At         time.Time  `json:"at,omitzero"`
	Last       *AppRunRef `json:"last,omitempty"`

	// PeaksWhileDeploying keeps recording the server's peaks during a deploy. Off, the
	// default, a deploy's own load does not count as a peak.
	PeaksWhileDeploying bool `json:"peaksWhileDeploying,omitempty"`

	// CheckUp is how many seconds a deploy waits for the app's containers to come up
	// before it counts as failed. 0, the default, trusts the command's exit code.
	CheckUp int `json:"checkUp,omitempty"`
}

// AppRunRef is what the core remembers of the latest deploy on one server.
type AppRunRef struct {
	ID       string    `json:"id"`
	Commit   string    `json:"commit,omitempty"`
	State    string    `json:"state"` // waiting | starting | running | succeeded | failed | canceled
	Message  string    `json:"message,omitempty"`
	Trigger  string    `json:"trigger,omitempty"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	// Unchecked: the deploy asked for the check that the app came up, and the server
	// was too old to run it.
	Unchecked bool `json:"unchecked,omitempty"`
}

func (s *State) App(id string) *App {
	for i := range s.Apps {
		if s.Apps[i].ID == id {
			return &s.Apps[i]
		}
	}
	return nil
}

// Target returns the app's target with this ID.
func (a *App) Target(id string) *AppTarget {
	for i := range a.Targets {
		if a.Targets[i].ID == id {
			return &a.Targets[i]
		}
	}
	return nil
}

// NewTargetID returns an ID no target of any app has.
func (s *State) NewTargetID() string {
	for {
		id := randomID()
		if !s.targetIDTaken(id) {
			return id
		}
	}
}

func (s *State) targetIDTaken(id string) bool {
	for i := range s.Apps {
		if s.Apps[i].Target(id) != nil {
			return true
		}
	}
	return false
}

func randomID() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

// Defaults for a target written before targets had their own command and time limit.
const (
	defaultCommand = "docker compose up -d --build --remove-orphans"
	defaultTimeout = 20
)

// Normalize brings apps saved by older versions up to date: every target gets an ID
// and the folder, command, .env and time limit the app used to hold for all of them.
// It reports whether anything changed.
func (s *State) Normalize() bool {
	changed := false
	seen := map[string]bool{}
	for i := range s.Apps {
		a := &s.Apps[i]
		legacy := a.LegacyDir != "" || a.LegacyCommand != "" || a.LegacyEnvFile != "" || a.LegacyTimeout != 0
		for j := range a.Targets {
			t := &a.Targets[j]
			if t.ID == "" || seen[t.ID] {
				t.ID = ""
				for t.ID == "" || seen[t.ID] {
					t.ID = randomID()
				}
				changed = true
			}
			seen[t.ID] = true
			if t.Dir == "" && a.LegacyDir != "" {
				t.Dir, changed = a.LegacyDir, true
			}
			if t.Command == "" {
				t.Command, changed = a.LegacyCommand, true
				if t.Command == "" {
					t.Command = defaultCommand
				}
			}
			if t.EnvFile == "" && a.LegacyEnvFile != "" {
				t.EnvFile, changed = a.LegacyEnvFile, true
			}
			if t.TimeoutMin == 0 {
				t.TimeoutMin, changed = a.LegacyTimeout, true
				if t.TimeoutMin == 0 {
					t.TimeoutMin = defaultTimeout
				}
			}
		}
		if legacy {
			a.LegacyDir, a.LegacyCommand, a.LegacyEnvFile, a.LegacyTimeout = "", "", "", 0
			changed = true
		}
	}
	return changed
}

// KeyPair is a PEM certificate and its PEM private key.
type KeyPair struct {
	Cert string `json:"cert"`
	Key  string `json:"key"`
}

// Agent is a server the core controls through mg-server-gate-agent.
type Agent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Address string `json:"address"` // IP or host name the core dials
	Port    int    `json:"port"`
	// Secret is the pairing secret inside the token. It is kept so the token can be
	// shown again, and to re-pair when the agent's certificate changes.
	Secret  string    `json:"secret"`
	AgentFP string    `json:"agentFP,omitempty"` // pinned SHA-256 of the agent's certificate, hex
	Paired  time.Time `json:"paired,omitzero"`
	Created time.Time `json:"created"`
	DialIn  bool      `json:"dialIn,omitempty"` // the agent connects to the core; Address and Port are not used
}

func (s *State) Server(id string) *Agent {
	for i := range s.Servers {
		if s.Servers[i].ID == id {
			return &s.Servers[i]
		}
	}
	return nil
}

func (s *State) User(name string) *User {
	for i := range s.Users {
		if s.Users[i].Name == name {
			return &s.Users[i]
		}
	}
	return nil
}

func (s *State) Domain(id string) *Domain {
	for i := range s.Domains {
		if s.Domains[i].ID == id {
			return &s.Domains[i]
		}
	}
	return nil
}

type Store struct {
	mu   sync.RWMutex
	path string
	st   State

	tfaSaved []byte // twofactor.json as last written, nil while there is none
}

func Open(path string) (*Store, error) {
	s := &Store{path: path, st: State{Version: 1, Alerts: DefaultAlerts()}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		return s, s.save(&s.st)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.st); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	moved, err := s.loadTwoFactor()
	if err != nil {
		return nil, err
	}
	if s.st.Normalize() || moved {
		if err := s.save(&s.st); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Snapshot returns a deep copy that the caller may keep and modify.
func (s *Store) Snapshot() State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(&s.st)
}

// Update runs fn on a copy of the state and saves it only if fn succeeds.
func (s *Store) Update(fn func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := clone(&s.st)
	if err := fn(&next); err != nil {
		return err
	}
	// The bot's PIN was set for one chat. Once the alerts leave it, from the form or a
	// restored backup, that ends: coming back needs the password again.
	if next.Bot != nil && (next.Bot.Chat != next.Alerts.TelegramChat || next.Alerts.TelegramToken == "") {
		next.Bot = nil
	}
	if err := s.save(&next); err != nil {
		return err
	}
	s.st = next
	return nil
}

func (s *Store) save(st *State) error {
	prev := s.tfaSaved
	if err := s.saveTwoFactor(st); err != nil {
		return err
	}
	b, err := json.MarshalIndent(withoutTwoFactor(st), "", "  ")
	if err == nil {
		err = WriteFileAtomic(s.path, b, 0o600)
	}
	if err != nil {
		s.restoreTwoFactor(prev) // Update keeps the old state: the files must too
	}
	return err
}

func clone(st *State) State {
	b, _ := json.Marshal(st)
	var out State
	_ = json.Unmarshal(b, &out)
	return out
}

// WriteFileAtomic writes to a temp file in the same folder and renames it over path,
// so readers never see a half-written file.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
