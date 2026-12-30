package certs

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"time"

	"servergate/internal/store"
)

const (
	// maxRenewWindow is what a third of a 90-day certificate comes to. It also applies
	// when the lifetime is not known, and to certificates that last longer.
	maxRenewWindow = 30 * 24 * time.Hour
	// renewEvery is both how often RenewLoop looks and how long it leaves a certificate
	// alone after a try. A 6-day certificate still gets several tries in its last 2 days.
	renewEvery = 6 * time.Hour
)

// renewWindow returns how long before its end a certificate is renewed: a third of its
// own lifetime, so shorter certificates are not renewed again right after they arrive.
func renewWindow(notBefore, notAfter time.Time) time.Duration {
	if notBefore.IsZero() || !notBefore.Before(notAfter) {
		return maxRenewWindow
	}
	// The last second counts too: "90 days" is written as 90 days minus one second.
	return min(notAfter.Add(time.Second).Sub(notBefore)/3, maxRenewWindow)
}

// renewDue tells whether RenewLoop should ask for a new certificate now. notBefore is
// the start of the current one, zero if unknown.
func renewDue(c store.CertStatus, notBefore, now time.Time) bool {
	// Abs: a try "in the future" means the clock was set back, and must not block renewal
	// until that time comes round again.
	if c.State == "pending" || now.Sub(c.Tried).Abs() < renewEvery {
		return false
	}
	return c.NotAfter.IsZero() || c.NotAfter.Sub(now) < renewWindow(notBefore, c.NotAfter)
}

// renewStart reads the start of the domain's certificate from its file. CertStatus.Issued
// is this server's clock when the certificate was stored, so a wrong clock that day would
// give a wrong lifetime. It returns zero if the file is missing, unreadable or not the
// certificate the state describes (a restored backup).
func (m *Manager) renewStart(d store.Domain) time.Time {
	fullchain, _ := m.paths(d.Primary())
	b, err := os.ReadFile(fullchain)
	if err != nil {
		return time.Time{}
	}
	blk, _ := pem.Decode(b) // the domain's own certificate comes first
	if blk == nil {
		return time.Time{}
	}
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil || !leaf.NotAfter.Equal(d.Cert.NotAfter) {
		return time.Time{}
	}
	return leaf.NotBefore
}
