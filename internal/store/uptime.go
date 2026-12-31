package store

import "time"

// UptimeSettings is what the core checks from outside (package uptime). The results
// are not here: they change every minute and have their own file.
type UptimeSettings struct {
	Checks []UptimeCheck `json:"checks"`
}

// UptimeCheck is one address the core opens every minute.
type UptimeCheck struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"`             // domain (managed by the gate) | site (view-only in nginx) | url (typed by hand)
	Server  string    `json:"server,omitempty"` // domain and site: "local" or an agent's ID
	URL     string    `json:"url"`              // for a domain or site, its scheme follows the server's settings
	Expect  int       `json:"expect,omitempty"` // the only HTTP status that counts as up; 0 is any below 500
	Mute    bool      `json:"mute,omitempty"`   // show it, but send no alert
	Off     bool      `json:"off,omitempty"`    // paused by hand
	Created time.Time `json:"created,omitzero"`
}
