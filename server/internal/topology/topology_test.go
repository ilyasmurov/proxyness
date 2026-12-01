package topology

import (
	"errors"
	"testing"
	"time"
)

func findEdge(s *Snapshot, id string) *Edge {
	for i := range s.Edges {
		if s.Edges[i].ID == id {
			return &s.Edges[i]
		}
	}
	return nil
}

func findNode(s *Snapshot, id string) *Node {
	for i := range s.Nodes {
		if s.Nodes[i].ID == id {
			return &s.Nodes[i]
		}
	}
	return nil
}

func TestBuildSplitsDevicesBetweenDirectAndBridge(t *testing.T) {
	now := time.Date(2026, 9, 15, 14, 0, 0, 0, time.UTC)
	in := BuildInput{
		Now: now,
		Entries: []Entry{
			{ID: "aeza", Label: "Aeza NL", Addr: "178.236.252.28:443", Kind: "exit"},
			{ID: "ru", Label: "Aeza via RU", Addr: "157.22.194.55:4443", Kind: "bridge", Via: "aeza"},
		},
		Results: map[string]probeResult{
			"aeza": {ok: true, latencyMS: 45, total: 2, conns: []activeConn{
				{DeviceID: 1, RemoteIP: "87.248.238.76"},
				{DeviceID: 1, RemoteIP: "87.248.238.76"}, // second stream, same device
				{DeviceID: 2, RemoteIP: "157.22.194.55"}, // through the bridge
			}},
			"ru": {ok: true, latencyMS: 47},
		},
		LocalDevices: 2, DNSHost: "proxyness.smurov.com", DNSIPs: []string{"157.22.194.55"},
	}
	s := Build(in)
	if s.Overall != OK {
		t.Fatalf("overall = %s, want ok (checks: %+v)", s.Overall, s.Checks)
	}
	if e := findEdge(s, "clients-aeza"); e == nil || e.Devices != 1 || e.State != OK {
		t.Fatalf("direct edge: %+v", e)
	}
	if e := findEdge(s, "clients-ru"); e == nil || e.Devices != 1 {
		t.Fatalf("bridge inbound edge: %+v", e)
	}
	if e := findEdge(s, "ru-aeza"); e == nil || e.State != OK || e.LatencyMS != 47 {
		t.Fatalf("bridge→exit edge: %+v", e)
	}
	if n := findNode(s, "clients"); n == nil || n.Devices != 2 {
		t.Fatalf("clients node: %+v", n)
	}
	if n := findNode(s, "aeza"); n == nil || n.Devices != 2 || n.TotalDevices != 2 {
		t.Fatalf("exit node: %+v", n)
	}
	if e := findEdge(s, "control-aeza"); e == nil || e.State != OK {
		t.Fatalf("replica edge: %+v", e)
	}
}

func TestBuildMarksBrokenBridgeAndStaleReplica(t *testing.T) {
	in := BuildInput{
		Now: time.Now(),
		Entries: []Entry{
			{ID: "aeza", Label: "Aeza NL", Addr: "1.2.3.4:443", Kind: "exit"},
			{ID: "ru", Label: "via RU", Addr: "5.6.7.8:4443", Kind: "bridge", Via: "aeza"},
		},
		Results: map[string]probeResult{
			"aeza": {ok: true, latencyMS: 40, total: 1},
			"ru":   {err: "dial tcp 5.6.7.8:4443: i/o timeout", latencyMS: 5000},
		},
		LocalDevices: 3,
	}
	s := Build(in)
	if s.Overall != Down {
		t.Fatalf("overall = %s, want down", s.Overall)
	}
	if e := findEdge(s, "ru-aeza"); e == nil || e.State != Down || e.Error == "" {
		t.Fatalf("broken bridge edge: %+v", e)
	}
	if e := findEdge(s, "control-aeza"); e == nil || e.State != Down || e.Label != "DB replica · 3 devices here, 1 on the exit" {
		t.Fatalf("stale replica edge: %+v", e)
	}
}

func TestBuildControlPlaneChecksAndEgress(t *testing.T) {
	in := BuildInput{
		Now:       time.Now(),
		Entries:   []Entry{{ID: "x", Label: "X", Addr: "1.1.1.1:443", Kind: "exit"}},
		Results:   map[string]probeResult{"x": {ok: true}},
		ConfigErr: errors.New("config service: HTTP 502"), LocalDevices: -1,
		DNSHost: "proxyness.smurov.com", DNSErr: errors.New("no such host"),
		Egress: "http://1.1.1.1:3128", EgressLatencyMS: 400,
	}
	s := Build(in)
	c := findNode(s, "control")
	if c == nil || c.State != Down || len(c.Checks) != 3 {
		t.Fatalf("control node: %+v", c)
	}
	if e := findEdge(s, "clients-control"); e == nil || e.State != Down {
		t.Fatalf("config poll edge: %+v", e)
	}
	if e := findEdge(s, "taskless-egress"); e == nil || e.State != OK || e.LatencyMS != 400 {
		t.Fatalf("egress edge: %+v", e)
	}
	if findNode(s, "egress") == nil || findNode(s, "taskless") == nil {
		t.Fatal("egress nodes missing")
	}
}

func TestBuildWithoutServersIsUnknownNotDown(t *testing.T) {
	s := Build(BuildInput{Now: time.Now(), LocalDevices: -1, DNSHost: "h", DNSIPs: []string{"1.1.1.1"}})
	if s.Overall != Unknown {
		t.Fatalf("overall = %s, want unknown", s.Overall)
	}
}

// PRXNS-35/36: monitoring-only routes from service_config.routes.

func tashkentInput() BuildInput {
	return BuildInput{
		Now: time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC),
		Entries: []Entry{
			{ID: "fastvps-ee", Label: "FastVPS Tallinn", Addr: "45.67.128.112:443", Kind: "exit"},
			{ID: "fastvps-ee-msk", Label: "Tallinn via Moscow", Addr: "157.22.194.55:4545", Kind: "bridge", Via: "fastvps-ee"},
		},
		Routes: []Route{
			{ID: "tas-ee", Label: "Tashkent → Tallinn", Kind: "tls", Addr: "81.85.49.208:443", Exit: "fastvps-ee", Feeds: []string{"fastvps-ee-msk"}},
			{ID: "awg-ee-tas", Label: "Amnezia via Tashkent", Kind: "awg", Addr: "81.85.49.208:13338", Exit: "fastvps-ee"},
		},
		Results: map[string]probeResult{
			"fastvps-ee": {ok: true, latencyMS: 60, total: 2, conns: []activeConn{
				{DeviceID: 7, RemoteIP: "81.85.49.208"},    // rode 4545 → Tashkent
				{DeviceID: 8, RemoteIP: "146.158.110.153"}, // direct
			}},
			"fastvps-ee-msk": {ok: true, latencyMS: 450},
			"tas-ee":         {ok: true, latencyMS: 190},
		},
		LocalDevices: 2, DNSHost: "proxyness.smurov.com", DNSIPs: []string{"157.22.194.55"},
	}
}

func TestBuildRouteFeedsReplaceBridgeEdge(t *testing.T) {
	s := Build(tashkentInput())
	if n := findNode(s, "tas-ee"); n == nil || n.Kind != "route" || n.RouteKind != "tls" || n.Via != "fastvps-ee" || n.State != OK || n.LatencyMS != 190 {
		t.Fatalf("route node: %+v", n)
	}
	if e := findEdge(s, "fastvps-ee-msk-tas-ee"); e == nil || e.State != OK {
		t.Fatalf("bridge→route edge: %+v", e)
	}
	if e := findEdge(s, "tas-ee-fastvps-ee"); e == nil || e.State != OK || e.LatencyMS != 190 {
		t.Fatalf("route→exit edge: %+v", e)
	}
	if e := findEdge(s, "fastvps-ee-msk-fastvps-ee"); e != nil {
		t.Fatalf("fed bridge must not draw bridge→exit directly: %+v", e)
	}
	if e := findEdge(s, "clients-tas-ee"); e != nil {
		t.Fatalf("a fed route has no direct clients edge: %+v", e)
	}
	if e := findEdge(s, "clients-awg-ee-tas"); e == nil {
		t.Fatal("unfed route needs a clients edge")
	}
}

func TestBuildCountsDevicesOnRouteHost(t *testing.T) {
	s := Build(tashkentInput())
	if n := findNode(s, "tas-ee"); n == nil || n.Devices != 1 {
		t.Fatalf("route devices: %+v", n)
	}
	if e := findEdge(s, "clients-fastvps-ee-msk"); e == nil || e.Devices != 1 {
		t.Fatalf("feeding bridge devices: %+v", e)
	}
	if e := findEdge(s, "clients-fastvps-ee"); e == nil || e.Devices != 1 {
		t.Fatalf("direct devices (Tashkent conn must not count): %+v", e)
	}
	if n := findNode(s, "fastvps-ee"); n == nil || n.Devices != 2 {
		t.Fatalf("exit devices: %+v", n)
	}
}

func TestBuildUnprobedAWGRouteIsUnknown(t *testing.T) {
	s := Build(tashkentInput())
	if n := findNode(s, "awg-ee-tas"); n == nil || n.State != Unknown || n.RouteKind != "awg" {
		t.Fatalf("awg route: %+v", n)
	}
	if s.Overall != OK {
		t.Fatalf("overall = %s, an unprobed route must not turn it down (checks %+v)", s.Overall, s.Checks)
	}
}

func TestBuildBrokenRouteGoesDown(t *testing.T) {
	in := tashkentInput()
	in.Results["tas-ee"] = probeResult{err: "context deadline exceeded", latencyMS: 5000}
	s := Build(in)
	if e := findEdge(s, "tas-ee-fastvps-ee"); e == nil || e.State != Down {
		t.Fatalf("route→exit edge: %+v", e)
	}
	if s.Overall != Down {
		t.Fatalf("overall = %s, want down", s.Overall)
	}
}

func TestBuildRoutesErrorKeepsServers(t *testing.T) {
	in := tashkentInput()
	in.Routes, in.RoutesErr = nil, errors.New("routes: invalid character 'x'")
	s := Build(in)
	if findNode(s, "fastvps-ee") == nil || findEdge(s, "fastvps-ee-msk-fastvps-ee") == nil {
		t.Fatal("servers must still be drawn")
	}
	var c *Check
	for i := range s.Checks {
		if s.Checks[i].ID == "routes" {
			c = &s.Checks[i]
		}
	}
	if c == nil || c.State != Down || c.Error == "" {
		t.Fatalf("routes check: %+v", c)
	}
}

func TestParseRoutes(t *testing.T) {
	entries := tashkentInput().Entries
	good := `[{"id":"tas-ee","label":"T","kind":"tls","addr":"81.85.49.208:443","exit":"fastvps-ee","feeds":["fastvps-ee-msk"]},
	          {"id":"awg-ee","label":"A","kind":"awg","addr":"45.67.128.112:13337","exit":"fastvps-ee"}]`
	rs, err := parseRoutes(good, entries)
	if err != nil || len(rs) != 2 || rs[0].Feeds[0] != "fastvps-ee-msk" {
		t.Fatalf("good list: %+v, %v", rs, err)
	}
	if rs, err := parseRoutes("  ", entries); err != nil || rs != nil {
		t.Fatalf("empty: %+v, %v", rs, err)
	}
	bad := map[string]string{
		"json":           `[{`,
		"no exit":        `[{"id":"a","label":"A","kind":"awg","addr":"1.2.3.4:1"}]`,
		"unknown exit":   `[{"id":"a","label":"A","kind":"awg","addr":"1.2.3.4:1","exit":"nope"}]`,
		"exit is bridge": `[{"id":"a","label":"A","kind":"awg","addr":"1.2.3.4:1","exit":"fastvps-ee-msk"}]`,
		"bad kind":       `[{"id":"a","label":"A","kind":"udp","addr":"1.2.3.4:1","exit":"fastvps-ee"}]`,
		"bad addr":       `[{"id":"a","label":"A","kind":"awg","addr":"1.2.3.4","exit":"fastvps-ee"}]`,
		"dup id":         `[{"id":"a","label":"A","kind":"awg","addr":"1.2.3.4:1","exit":"fastvps-ee"},{"id":"a","label":"B","kind":"awg","addr":"1.2.3.4:2","exit":"fastvps-ee"}]`,
		"server id":      `[{"id":"fastvps-ee","label":"A","kind":"awg","addr":"1.2.3.4:1","exit":"fastvps-ee"}]`,
		"feeds on awg":   `[{"id":"a","label":"A","kind":"awg","addr":"1.2.3.4:1","exit":"fastvps-ee","feeds":["fastvps-ee-msk"]}]`,
		"feeds exit":     `[{"id":"a","label":"A","kind":"tls","addr":"1.2.3.4:1","exit":"fastvps-ee","feeds":["fastvps-ee"]}]`,
	}
	for name, raw := range bad {
		if _, err := parseRoutes(raw, entries); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// PRXNS-35 follow-up: an exit Russia cuts directly but that answers through a
// bridge or hop is alive — its internet edge, devices and replica come from
// that answer; only the direct path stays red.
func TestBuildExitAliveThroughHopOnly(t *testing.T) {
	in := tashkentInput()
	conns := in.Results["fastvps-ee"].conns
	in.Results["fastvps-ee"] = probeResult{err: "context deadline exceeded", latencyMS: 5000}
	in.Results["tas-ee"] = probeResult{ok: true, latencyMS: 190, total: 2, conns: conns}
	in.Results["fastvps-ee-msk"] = probeResult{ok: true, latencyMS: 450, total: 2, conns: conns}
	s := Build(in)
	n := findNode(s, "fastvps-ee")
	if n == nil || n.State != OK || n.Devices != 2 || n.TotalDevices != 2 || n.ReachedVia != "Tallinn via Moscow" {
		t.Fatalf("exit node: %+v", n)
	}
	if e := findEdge(s, "fastvps-ee-internet"); e == nil || e.State != OK {
		t.Fatalf("exit→internet: %+v", e)
	}
	if e := findEdge(s, "clients-fastvps-ee"); e == nil || e.State != Down {
		t.Fatalf("direct edge must stay red: %+v", e)
	}
	if e := findEdge(s, "control-fastvps-ee"); e == nil || e.State != OK {
		t.Fatalf("replica edge: %+v", e)
	}
	if e := findEdge(s, "clients-fastvps-ee-msk"); e == nil || e.Devices != 1 {
		t.Fatalf("devices through the bridge: %+v", e)
	}
}

func TestBuildExitDownWhenNoPathAnswers(t *testing.T) {
	in := tashkentInput()
	for _, id := range []string{"fastvps-ee", "fastvps-ee-msk", "tas-ee"} {
		in.Results[id] = probeResult{err: "context deadline exceeded", latencyMS: 5000}
	}
	s := Build(in)
	if n := findNode(s, "fastvps-ee"); n == nil || n.State != Down || n.ReachedVia != "" {
		t.Fatalf("exit node: %+v", n)
	}
	if e := findEdge(s, "fastvps-ee-internet"); e == nil || e.State != Down {
		t.Fatalf("exit→internet: %+v", e)
	}
}

// Behind the host nginx SNI router every TLS conn reaches the exit's proxy
// from the docker gateway, so its path is unknown: it counts for the exit,
// never for the direct edge or a bridge.
func TestBuildDockerGatewayConnsHaveUnknownPath(t *testing.T) {
	in := tashkentInput()
	in.Results["fastvps-ee"] = probeResult{ok: true, latencyMS: 60, total: 2, conns: []activeConn{
		{DeviceID: 1, RemoteIP: "172.17.0.1"}, {DeviceID: 2, RemoteIP: "172.17.0.1"}, {DeviceID: 3, RemoteIP: "127.0.0.1"},
	}}
	s := Build(in)
	if n := findNode(s, "fastvps-ee"); n == nil || n.Devices != 3 {
		t.Fatalf("exit devices: %+v", n)
	}
	if e := findEdge(s, "clients-fastvps-ee"); e == nil || e.Devices != 0 {
		t.Fatalf("direct edge must not claim gateway conns: %+v", e)
	}
	if n := findNode(s, "clients"); n == nil || n.Devices != 3 {
		t.Fatalf("clients: %+v", n)
	}
}
