package topology

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// PRXNS-39: awg routes are probed with the exit's monitor key from
// AWGMonitorDir; an exit without a key leaves its routes unknown.
func TestProbeOnceAWGRoutes(t *testing.T) {
	awgProbeTimeout = 400 * time.Millisecond
	t.Cleanup(func() { awgProbeTimeout = 2 * time.Second })

	conf, _, sPub, _ := awgTestPair(t)
	cPriv, _ := awgTestKey(t)
	dir := t.TempDir()
	// a fresh key for the file; the server below does not check mac1
	if err := os.WriteFile(filepath.Join(dir, "ex.conf"), []byte(awgTestConfText(cPriv, sPub)), 0o600); err != nil {
		t.Fatal(err)
	}
	answering := awgTestServer(t, func(pkt []byte) [][]byte {
		if len(pkt) == conf.s1+awgInitSize {
			return [][]byte{awgTestReply(conf.s2+awgResponseSize, conf.s2, conf.h2)}
		}
		return nil
	})
	silent := awgTestServer(t, func([]byte) [][]byte { return nil })

	servers, _ := json.Marshal([]Entry{
		{ID: "ex", Label: "Exit", Addr: "10.0.0.1:443", Kind: "exit"},
		{ID: "ex2", Label: "Exit 2", Addr: "10.0.0.2:443", Kind: "exit"},
	})
	routes, _ := json.Marshal([]Route{
		{ID: "awg-ok", Label: "A ok", Kind: "awg", Addr: answering, Exit: "ex"},
		{ID: "awg-silent", Label: "A silent", Kind: "awg", Addr: silent, Exit: "ex"},
		{ID: "awg-nokey", Label: "A nokey", Kind: "awg", Addr: answering, Exit: "ex2"},
	})
	cfg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"servers": string(servers), "routes": string(routes)})
	}))
	t.Cleanup(cfg.Close)

	p := New(Source{ConfigAddr: cfg.URL, AWGMonitorDir: dir})
	p.probeFn = func(context.Context, string, bool) probeResult { return probeResult{ok: true, latencyMS: 1} }
	s := p.probeOnce()

	if n := findNode(s, "awg-ok"); n == nil || n.State != OK {
		t.Fatalf("answering route: %+v", n)
	}
	if n := findNode(s, "awg-silent"); n == nil || n.State != Down || n.Error == "" {
		t.Fatalf("silent route: %+v", n)
	}
	if n := findNode(s, "awg-nokey"); n == nil || n.State != Unknown || !strings.Contains(n.Error, "no monitor key for ex2") {
		t.Fatalf("route without a key: %+v", n)
	}
	if s.Overall != Down {
		t.Fatalf("overall = %s, the silent route is down", s.Overall)
	}
}

func TestProbeOnceMissingKeyAloneKeepsOverall(t *testing.T) {
	servers, _ := json.Marshal([]Entry{{ID: "ex", Label: "Exit", Addr: "10.0.0.1:443", Kind: "exit"}})
	routes, _ := json.Marshal([]Route{{ID: "awg", Label: "A", Kind: "awg", Addr: "127.0.0.1:9", Exit: "ex"}})
	cfg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"servers": string(servers), "routes": string(routes)})
	}))
	t.Cleanup(cfg.Close)
	p := New(Source{ConfigAddr: cfg.URL, AWGMonitorDir: t.TempDir(), DNSHost: ""})
	p.probeFn = func(context.Context, string, bool) probeResult { return probeResult{ok: true, latencyMS: 1} }
	s := p.probeOnce()
	if n := findNode(s, "awg"); n == nil || n.State != Unknown {
		t.Fatalf("route: %+v", n)
	}
	// DNS is not set up in this test, so overall is down for that; the route's
	// own check must be unknown, not down.
	for _, c := range s.Checks {
		if c.ID == "route:awg" && c.State != Unknown {
			t.Fatalf("a missing monitor key must not turn the route red: %+v", c)
		}
	}
}
