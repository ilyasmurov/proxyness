package topology

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/blake2s"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
)

func awgTestKey(t *testing.T) (priv, pub [32]byte) {
	t.Helper()
	rand.Read(priv[:])
	p, err := curve25519.X25519(priv[:], curve25519.Basepoint)
	if err != nil {
		t.Fatal(err)
	}
	copy(pub[:], p)
	return priv, pub
}

// awgTestConfText is a client config in the shape awg-add-peer.sh writes.
func awgTestConfText(clientPriv, serverPub [32]byte) string {
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf(`[Interface]
PrivateKey = %s
Address = 10.100.0.250/32
DNS = 9.9.9.9, 8.8.8.8
MTU = 1280
Jc = 4
Jmin = 40
Jmax = 70
S1 = 50
S2 = 100
H1 = 66944168
H2 = 162652055
H3 = 135802665
H4 = 634276319

[Peer]
PublicKey = %s
PresharedKey = %s
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = 1.2.3.4:13337
PersistentKeepalive = 25
`, b64(clientPriv[:]), b64(serverPub[:]), b64(make([]byte, 32)))
}

func TestAWGParseConf(t *testing.T) {
	cPriv, _ := awgTestKey(t)
	_, sPub := awgTestKey(t)
	text := awgTestConfText(cPriv, sPub)

	c, err := parseAWGConf(text)
	if err != nil {
		t.Fatal(err)
	}
	if c.privateKey != cPriv || c.serverPub != sPub {
		t.Fatal("keys not parsed")
	}
	got := [9]int64{int64(c.jc), int64(c.jmin), int64(c.jmax), int64(c.s1), int64(c.s2),
		int64(c.h1), int64(c.h2), int64(c.h3), int64(c.h4)}
	want := [9]int64{4, 40, 70, 50, 100, 66944168, 162652055, 135802665, 634276319}
	if got != want {
		t.Fatalf("params = %v, want %v", got, want)
	}

	// Case and whitespace tolerant, comments ignored.
	loose := strings.ReplaceAll(text, "PrivateKey = ", "  privatekey=   ")
	loose = strings.ReplaceAll(loose, "[Peer]", "# the exit\n[ peer ]")
	loose = strings.ReplaceAll(loose, "H4 = ", "h4\t=\t")
	if c2, err := parseAWGConf(loose); err != nil || *c2 != *c {
		t.Fatalf("loose config: %v", err)
	}

	bad := map[string]string{
		"missing PrivateKey": regexpDropLine(text, "PrivateKey"),
		"missing PublicKey":  regexpDropLine(text, "PublicKey"),
		"bad base64":         strings.Replace(text, "PublicKey = ", "PublicKey = !!", 1),
		"short key":          strings.Replace(text, "PublicKey = "+base64.StdEncoding.EncodeToString(sPub[:]), "PublicKey = AAAA", 1),
		"missing H1":         regexpDropLine(text, "H1"),
		"missing Jc":         regexpDropLine(text, "Jc"),
		"jmin > jmax":        strings.Replace(text, "Jmin = 40", "Jmin = 80", 1),
		"not a number":       strings.Replace(text, "S2 = 100", "S2 = lots", 1),
	}
	for name, txt := range bad {
		if _, err := parseAWGConf(txt); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// regexpDropLine removes the line whose key is exactly key.
func regexpDropLine(text, key string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if k, _, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == key {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// awgTestServer answers every datagram on 127.0.0.1 with whatever handle
// returns (nothing for nil).
func awgTestServer(t *testing.T, handle func(pkt []byte) [][]byte) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1<<16)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			for _, out := range handle(bytes.Clone(buf[:n])) {
				pc.WriteTo(out, from)
			}
		}
	}()
	return pc.LocalAddr().String()
}

// Responder side of Noise_IKpsk2, written independently of awg.go: the KDF is
// HKDF (salt = chaining key, empty info), which is what WireGuard's KDFn is.
func awgTestHash(parts ...[]byte) []byte {
	h, _ := blake2s.New256(nil)
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func awgTestKDF2(ck, input []byte) (newCK, key []byte) {
	out, err := hkdf.Key(func() hash.Hash { h, _ := blake2s.New256(nil); return h }, input, ck, "", 64)
	if err != nil {
		panic(err)
	}
	return out[:32], out[32:]
}

// awgTestOpenInitiation checks mac1 and decrypts static and timestamp of a
// 148-byte initiation the way a WireGuard responder does, returning the
// initiator's static public key.
func awgTestOpenInitiation(msg []byte, sPriv, sPub [32]byte) ([]byte, error) {
	if len(msg) != 148 {
		return nil, fmt.Errorf("initiation is %d bytes", len(msg))
	}
	mk := awgTestHash([]byte("mac1----"), sPub[:])
	m, _ := blake2s.New128(mk)
	m.Write(msg[:116])
	if !bytes.Equal(m.Sum(nil), msg[116:132]) {
		return nil, errors.New("mac1 mismatch")
	}
	if !bytes.Equal(msg[132:148], make([]byte, 16)) {
		return nil, errors.New("mac2 not zero")
	}

	ck := awgTestHash([]byte("Noise_IKpsk2_25519_ChaChaPoly_BLAKE2s"))
	h := awgTestHash(ck, []byte("WireGuard v1 zx2c4 Jason@zx2c4.com"))
	h = awgTestHash(h, sPub[:])
	ephemeral := msg[8:40]
	ck, _ = awgTestKDF2(ck, ephemeral) // KDF1 is the first half of KDF2
	h = awgTestHash(h, ephemeral)

	ss, err := curve25519.X25519(sPriv[:], ephemeral)
	if err != nil {
		return nil, err
	}
	ck, key := awgTestKDF2(ck, ss)
	aead, _ := chacha20poly1305.New(key)
	static, err := aead.Open(nil, make([]byte, 12), msg[40:88], h)
	if err != nil {
		return nil, fmt.Errorf("static: %w", err)
	}
	h = awgTestHash(h, msg[40:88])

	ss, err = curve25519.X25519(sPriv[:], static)
	if err != nil {
		return nil, err
	}
	_, key = awgTestKDF2(ck, ss)
	aead, _ = chacha20poly1305.New(key)
	ts, err := aead.Open(nil, make([]byte, 12), msg[88:116], h)
	if err != nil {
		return nil, fmt.Errorf("timestamp: %w", err)
	}
	secs := int64(binary.BigEndian.Uint64(ts[:8]) - 0x400000000000000a)
	if d := time.Since(time.Unix(secs, 0)); d < -2*time.Second || d > 2*time.Second {
		return nil, fmt.Errorf("timestamp off by %v", d)
	}
	return static, nil
}

func TestAWGNoiseConstants(t *testing.T) {
	// Values from other WireGuard implementations (boringtun INITIAL_CHAIN_KEY
	// and INITIAL_CHAIN_HASH): pins the protocol strings.
	ck := awgTestHash([]byte("Noise_IKpsk2_25519_ChaChaPoly_BLAKE2s"))
	h := awgTestHash(ck, []byte("WireGuard v1 zx2c4 Jason@zx2c4.com"))
	if got := hex.EncodeToString(ck); got != "60e26daef327efc02ec335e2a025d2d016eb4206f87277f52d38d1988b78cd36" {
		t.Errorf("initial chain key %s", got)
	}
	if got := hex.EncodeToString(h); got != "2211b361081ac566691243db458ad5322d9c6c662293e8b70ee19c65ba079ef3" {
		t.Errorf("initial hash %s", got)
	}
}

func awgTestPair(t *testing.T) (c *awgConf, sPriv, sPub, cPub [32]byte) {
	t.Helper()
	cPriv, cPub := awgTestKey(t)
	sPriv, sPub = awgTestKey(t)
	c, err := parseAWGConf(awgTestConfText(cPriv, sPub))
	if err != nil {
		t.Fatal(err)
	}
	return c, sPriv, sPub, cPub
}

func awgTestReply(size, off int, typ uint32) []byte {
	b := make([]byte, size)
	rand.Read(b)
	binary.LittleEndian.PutUint32(b[off:], typ)
	return b
}

func TestAWGProbeHandshake(t *testing.T) {
	c, sPriv, sPub, cPub := awgTestPair(t)
	checked := make(chan error, 1)
	junk := 0
	addr := awgTestServer(t, func(pkt []byte) [][]byte {
		if len(pkt) != c.s1+148 {
			if len(pkt) < c.jmin || len(pkt) > c.jmax {
				checked <- fmt.Errorf("junk of %d bytes", len(pkt))
			}
			junk++
			return nil
		}
		msg := pkt[c.s1:]
		err := func() error {
			if junk != c.jc {
				return fmt.Errorf("%d junk datagrams before initiation, want %d", junk, c.jc)
			}
			if typ := binary.LittleEndian.Uint32(msg); typ != c.h1 {
				return fmt.Errorf("type %d, want H1 %d", typ, c.h1)
			}
			static, err := awgTestOpenInitiation(msg, sPriv, sPub)
			if err != nil {
				return err
			}
			if !bytes.Equal(static, cPub[:]) {
				return errors.New("decrypted static is not the client public key")
			}
			return nil
		}()
		checked <- err
		if err != nil {
			return nil
		}
		return [][]byte{awgTestReply(c.s2+92, c.s2, c.h2)}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ms, err := probeAWG(ctx, c, addr)
	select {
	case cerr := <-checked:
		if cerr != nil {
			t.Fatalf("server side: %v", cerr)
		}
	default:
		t.Fatal("server never saw the initiation")
	}
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if ms < 0 {
		t.Fatalf("latency %d", ms)
	}
}

func TestAWGProbeCookieReply(t *testing.T) {
	c, _, _, _ := awgTestPair(t)
	addr := awgTestServer(t, func(pkt []byte) [][]byte {
		if len(pkt) != c.s1+148 {
			return nil
		}
		return [][]byte{awgTestReply(64, 0, c.h3)}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := probeAWG(ctx, c, addr); err != nil {
		t.Fatal(err)
	}
}

func TestAWGProbeSilentServer(t *testing.T) {
	c, _, _, _ := awgTestPair(t)
	addr := awgTestServer(t, func([]byte) [][]byte { return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := probeAWG(ctx, c, addr); err == nil {
		t.Fatal("silent server reported ok")
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 2*time.Second {
		t.Fatalf("gave up after %v, want the ctx deadline", d)
	}
}

func TestAWGProbeWrongHeader(t *testing.T) {
	c, _, _, _ := awgTestPair(t)
	addr := awgTestServer(t, func(pkt []byte) [][]byte {
		if len(pkt) != c.s1+148 {
			return nil
		}
		return [][]byte{
			awgTestReply(c.s2+92, c.s2, c.h2+1), // right size, wrong type
			awgTestReply(c.s2+92, c.s2, c.h3),   // cookie type in response slot
			awgTestReply(92, 0, c.h2),           // H2 without S2 padding
			awgTestReply(c.s2+93, c.s2, c.h2),   // one byte too long
			awgTestReply(64, 0, c.h2),           // cookie size, wrong type
			awgTestReply(c.s2+92, 0, 2),         // plain WireGuard response type
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if ms, err := probeAWG(ctx, c, addr); err == nil {
		t.Fatalf("wrong headers reported ok (%d ms)", ms)
	}
}

// Real server: PROXYNESS_AWG_LIVE_CONF=<monitor.conf>
// PROXYNESS_AWG_LIVE_ADDR=45.67.128.112:13337 go test ./internal/topology/ -run AWGLive -v
func TestAWGLive(t *testing.T) {
	path, addr := os.Getenv("PROXYNESS_AWG_LIVE_CONF"), os.Getenv("PROXYNESS_AWG_LIVE_ADDR")
	if path == "" || addr == "" {
		t.Skip("set PROXYNESS_AWG_LIVE_CONF and PROXYNESS_AWG_LIVE_ADDR to probe a real server")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := parseAWGConf(string(data))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ms, err := probeAWG(ctx, c, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s answered the handshake in %d ms", addr, ms)
}
