package store

// DNSSettings is the access to the DNS host of this server's domains, used to prove
// ownership for certificates with a TXT record. The token is never shown again.
type DNSSettings struct {
	Provider string `json:"provider"` // cloudflare
	Token    string `json:"token"`
}
