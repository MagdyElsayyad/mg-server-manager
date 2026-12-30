package link

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"net"
)

// An agent behind NAT opens the TCP connection itself, to the core's link port. A short
// hello comes first, so strangers cannot fill the core's list of waiting agents:
//
//	core  -> agent  "MGL1" + a random nonce
//	agent -> core   "MGL1" + its link ID + HMAC(token secret, nonce and ID)
//	core  -> agent  HelloOK, or HelloRefused and the connection ends
//
// Then the connection waits. The core sends LinkPing now and then and the agent answers
// with the same byte. When the core wants to use the connection it sends LinkStart, the
// agent answers with the same byte, and from there on it is exactly the connection the
// core would have opened itself: the core is the TLS client, the agent the TLS server,
// and each checks the other's pinned certificate.
//
// The hello protects nothing but those places in the list. Someone in the middle can
// pass it on, and then holds a TLS connection that neither side lets them read or change.
const (
	helloMagic = "MGL1"
	nonceSize  = 32

	HelloOK      = 'K'
	HelloRefused = 'X'
	LinkPing     = 'P'
	LinkStart    = 'S'
)

var (
	// ErrRefused means that the core knows no server with this token that may connect to it.
	ErrRefused = errors.New("the core refused this agent: check in the core that the server is set to connect by itself, and that GATE_AGENT_TOKEN is its current token")
	// ErrNotLinkPort means that something other than a core's link port answered.
	ErrNotLinkPort = errors.New("what answers there is not a core's link port")
	errBadHello    = errors.New("bad hello")
)

// ID names a server in the hello. It is made from the token's secret but does not give
// it away, so any token works and the agent needs no second setting.
type ID [16]byte

func labelled(secret []byte, label string, parts ...[]byte) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(label))
	m.Write([]byte{0})
	for _, p := range parts {
		m.Write(p) // every part has a fixed length
	}
	return m.Sum(nil)
}

// IDOf returns the link ID that goes with a token's secret.
func IDOf(secret []byte) ID { return ID(labelled(secret, "mg-server-gate link id v1")[:16]) }

// helloMAC has its own label, so a stranger who poses as the core and picks the nonce
// gets nothing that could pass as a PairMAC.
func helloMAC(secret, nonce []byte, id ID) []byte {
	return labelled(secret, "mg-server-gate link hello v1", nonce, id[:])
}

// Greet is the core's side of the hello. secretOf returns the secret of the server with
// that ID, or nil. The caller sets the deadline on c.
func Greet(c net.Conn, secretOf func(ID) []byte) (ID, error) {
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return ID{}, err
	}
	if _, err := c.Write(append([]byte(helloMagic), nonce...)); err != nil {
		return ID{}, err
	}
	var in [len(helloMagic) + len(ID{}) + sha256.Size]byte
	if _, err := io.ReadFull(c, in[:]); err != nil {
		return ID{}, err
	}
	if string(in[:len(helloMagic)]) != helloMagic {
		return ID{}, errBadHello
	}
	id := ID(in[len(helloMagic):])
	secret := secretOf(id)
	if secret == nil || !hmac.Equal(in[len(helloMagic)+len(id):], helloMAC(secret, nonce, id)) {
		_, _ = c.Write([]byte{HelloRefused})
		return ID{}, ErrRefused
	}
	_, err := c.Write([]byte{HelloOK})
	return id, err
}

// Introduce is the agent's side of the hello. The caller sets the deadline on c.
func Introduce(c net.Conn, secret []byte) error {
	var in [len(helloMagic) + nonceSize]byte
	if _, err := io.ReadFull(c, in[:]); err != nil {
		return err
	}
	if string(in[:len(helloMagic)]) != helloMagic {
		return ErrNotLinkPort
	}
	id := IDOf(secret)
	out := append([]byte(helloMagic), id[:]...)
	if _, err := c.Write(append(out, helloMAC(secret, in[len(helloMagic):], id)...)); err != nil {
		return err
	}
	var verdict [1]byte
	if _, err := io.ReadFull(c, verdict[:]); err != nil {
		return err
	}
	switch verdict[0] {
	case HelloOK:
		return nil
	case HelloRefused:
		return ErrRefused
	}
	return ErrNotLinkPort
}
