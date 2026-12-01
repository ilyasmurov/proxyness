// AmneziaWG probe (PRXNS-37). A route of kind "awg" is up when the AmneziaWG
// server behind it answers a real handshake from the monitor peer
// (10.100.0.250; the exit drops its forwarding, so the key gives no VPN).
// From the monitor's client config we send Jc junk datagrams, then one
// datagram of S1 random bytes followed by a WireGuard handshake initiation
// whose type field is H1. A handshake response (S2 random bytes + 92 bytes of
// type H2) or a cookie reply (64 bytes of type H3) counts as up; neither is
// decrypted, since only a server holding the peer's key answers at all.
//
// AWG 1.0 only: fixed H1–H4, S1/S2 padding. AWG 2.0 (header ranges, S3/S4,
// I1–I5 signature packets, header protection) is out of scope.

package topology

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	mrand "math/rand/v2"
	"net"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/blake2s"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
)

const (
	awgConstruction = "Noise_IKpsk2_25519_ChaChaPoly_BLAKE2s"
	awgIdentifier   = "WireGuard v1 zx2c4 Jason@zx2c4.com"
	awgLabelMac1    = "mac1----"
	awgInitSize     = 148 // type 4 | sender 4 | ephemeral 32 | static 48 | timestamp 28 | mac1 16 | mac2 16
	awgResponseSize = 92
	awgCookieSize   = 64
)

type awgConf struct {
	privateKey             [32]byte // client (monitor peer) private key, from [Interface] PrivateKey
	serverPub              [32]byte // from [Peer] PublicKey
	jc, jmin, jmax, s1, s2 int
	h1, h2, h3, h4         uint32
}

// parseAWGConf reads a wg-quick style AmneziaWG client config (the one
// scripts/vps/awg-add-peer.sh writes). Endpoint, PSK and the rest are ignored.
func parseAWGConf(text string) (*awgConf, error) {
	c := &awgConf{}
	ints := map[string]*int{"jc": &c.jc, "jmin": &c.jmin, "jmax": &c.jmax, "s1": &c.s1, "s2": &c.s2}
	hdrs := map[string]*uint32{"h1": &c.h1, "h2": &c.h2, "h3": &c.h3, "h4": &c.h4}
	seen := map[string]bool{}
	section := ""
	for _, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		var err error
		switch {
		case section == "interface" && k == "privatekey":
			c.privateKey, err = awgKey(v)
		case section == "peer" && k == "publickey":
			c.serverPub, err = awgKey(v)
		case section == "interface" && ints[k] != nil:
			*ints[k], err = strconv.Atoi(v)
			if err == nil && (*ints[k] < 0 || *ints[k] > 65535) {
				err = errors.New("out of range")
			}
		case section == "interface" && hdrs[k] != nil:
			var n uint64
			n, err = strconv.ParseUint(v, 10, 32)
			*hdrs[k] = uint32(n)
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("awg conf: %s: %w", k, err)
		}
		seen[section+"."+k] = true
	}
	var missing []string
	for _, k := range []string{"interface.privatekey", "peer.publickey", "interface.jc", "interface.jmin",
		"interface.jmax", "interface.s1", "interface.s2", "interface.h1", "interface.h2", "interface.h3", "interface.h4"} {
		if !seen[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("awg conf: missing %s", strings.Join(missing, ", "))
	}
	if c.jmin > c.jmax {
		return nil, fmt.Errorf("awg conf: jmin %d > jmax %d", c.jmin, c.jmax)
	}
	return c, nil
}

func awgKey(s string) (k [32]byte, err error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return k, err
	}
	if len(b) != 32 {
		return k, fmt.Errorf("key is %d bytes, want 32", len(b))
	}
	copy(k[:], b)
	return k, nil
}

// probeAWG sends junk + one handshake initiation to addr (host:port, UDP) and
// waits for a handshake response or cookie reply until ctx's deadline.
// Returns the time from the initiation to the reply in ms.
func probeAWG(ctx context.Context, c *awgConf, addr string) (int64, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", addr) // connected: only replies from addr are read
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()

	msg, err := awgInitiation(c)
	if err != nil {
		return 0, err
	}
	for range c.jc {
		junk := make([]byte, c.jmin+mrand.IntN(c.jmax-c.jmin+1))
		rand.Read(junk)
		if _, err := conn.Write(junk); err != nil {
			return 0, err
		}
	}
	pkt := make([]byte, c.s1+awgInitSize)
	rand.Read(pkt[:c.s1])
	copy(pkt[c.s1:], msg)
	start := time.Now()
	if _, err := conn.Write(pkt); err != nil {
		return 0, err
	}

	buf := make([]byte, 1<<16)
	for {
		n, err := conn.Read(buf)
		if err != nil {
			if ctx.Err() != nil {
				return 0, fmt.Errorf("no handshake reply: %w", ctx.Err())
			}
			return 0, err // e.g. ICMP port unreachable → connection refused
		}
		p := buf[:n]
		if n == c.s2+awgResponseSize && binary.LittleEndian.Uint32(p[c.s2:]) == c.h2 ||
			n == awgCookieSize && binary.LittleEndian.Uint32(p) == c.h3 {
			return time.Since(start).Milliseconds(), nil
		}
	}
}

// awgInitiation builds the 148-byte Noise_IKpsk2 handshake initiation as
// wireguard-go does (CreateMessageInitiation + AddMacs), with H1 as the type.
// The PSK only enters the handshake with the response, so it is not needed.
func awgInitiation(c *awgConf) ([]byte, error) {
	var ePriv [32]byte
	rand.Read(ePriv[:])
	ePriv[0] &= 248
	ePriv[31] = ePriv[31]&127 | 64
	ePub, err := curve25519.X25519(ePriv[:], curve25519.Basepoint)
	if err != nil {
		return nil, err
	}
	sPub, err := curve25519.X25519(c.privateKey[:], curve25519.Basepoint)
	if err != nil {
		return nil, err
	}

	msg := make([]byte, awgInitSize)
	binary.LittleEndian.PutUint32(msg[0:4], c.h1)
	rand.Read(msg[4:8]) // sender index
	copy(msg[8:40], ePub)

	ck := blake2s.Sum256([]byte(awgConstruction))
	h := awgHash(ck[:], []byte(awgIdentifier))
	h = awgHash(h[:], c.serverPub[:])
	ck, _ = awgKDF2(ck[:], ePub)
	h = awgHash(h[:], ePub)

	ss, err := curve25519.X25519(ePriv[:], c.serverPub[:])
	if err != nil {
		return nil, err
	}
	ck, key := awgKDF2(ck[:], ss)
	copy(msg[40:88], awgSeal(key, sPub, h[:]))
	h = awgHash(h[:], msg[40:88])

	ss, err = curve25519.X25519(c.privateKey[:], c.serverPub[:])
	if err != nil {
		return nil, err
	}
	_, key = awgKDF2(ck[:], ss)
	copy(msg[88:116], awgSeal(key, awgTAI64N(time.Now()), h[:]))

	// mac1 over the bytes as sent (H1 in the type field); mac2 stays zero.
	mk := awgHash([]byte(awgLabelMac1), c.serverPub[:])
	mac, _ := blake2s.New128(mk[:])
	mac.Write(msg[:116])
	mac.Sum(msg[116:116])
	return msg, nil
}

func awgHash(a, b []byte) [32]byte {
	h, _ := blake2s.New256(nil)
	h.Write(a)
	h.Write(b)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func awgHMAC(key []byte, data ...[]byte) []byte {
	m := hmac.New(func() hash.Hash { h, _ := blake2s.New256(nil); return h }, key)
	for _, d := range data {
		m.Write(d)
	}
	return m.Sum(nil)
}

// awgKDF2 is WireGuard's KDF2; its first output alone is KDF1.
func awgKDF2(ck, input []byte) (t1, t2 [32]byte) {
	prk := awgHMAC(ck, input)
	a := awgHMAC(prk, []byte{1})
	b := awgHMAC(prk, a, []byte{2})
	copy(t1[:], a)
	copy(t2[:], b)
	return t1, t2
}

func awgSeal(key [32]byte, plain, ad []byte) []byte {
	aead, _ := chacha20poly1305.New(key[:])
	return aead.Seal(nil, make([]byte, chacha20poly1305.NonceSize), plain, ad)
}

// awgTAI64N is wireguard-go's tai64n.Now without the nanosecond whitening.
func awgTAI64N(t time.Time) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint64(b, 0x400000000000000a+uint64(t.Unix()))
	binary.BigEndian.PutUint32(b[8:], uint32(t.Nanosecond()))
	return b
}
