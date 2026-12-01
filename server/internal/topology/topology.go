// Package topology builds the live traffic map shown on the admin
// "Topology" page (PRXNS-23): which exits and bridges the config service
// lists, whether the control plane can reach each of them, how many devices
// ride each path, and the health of the control plane's own parts.
//
// Probing runs in this process (the control plane's proxy binary): the
// browser cannot open UDP or talk to other hosts. It is lazy — the loop
// starts on the first Snapshot() call, repeats every Interval while calls
// keep coming, and stops after IdleStop without any. Exits run the same
// binary but nobody asks them, so they never probe.
package topology

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	Interval     = 15 * time.Second
	IdleStop     = 2 * time.Minute
	probeTimeout = 5 * time.Second
)

// awgProbeTimeout bounds one AmneziaWG handshake. An exit's awg routes share
// its monitor key and run one after another (see probeOnce), so the three
// Tallinn routes take at most 3×this, inside probeOnce's deadline. A var so
// tests can shrink it.
var awgProbeTimeout = 2 * time.Second

// State of a node, edge or check.
type State string

const (
	OK      State = "ok"
	Down    State = "down"
	Unknown State = "unknown"
)

// Entry is one row of the config service's servers list.
type Entry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Addr  string `json:"addr"`
	Kind  string `json:"kind,omitempty"` // "exit" (default) | "bridge"
	Via   string `json:"via,omitempty"`  // bridge → exit id
}

// Route is a monitoring-only path from service_config.routes (PRXNS-35).
// It never reaches clients: /api/client-config serves a fixed set of fields.
// A "tls" route is probed like a bridge (the exit's admin API through Addr)
// and Feeds names the bridges whose DNAT forwards into it — e.g. FirstVDS
// :4545 → Tashkent :443 → Tallinn draws as bridge → route → exit. An "awg"
// route is an AmneziaWG endpoint, probed with a real handshake.
type Route struct {
	ID    string   `json:"id"`
	Label string   `json:"label"`
	Kind  string   `json:"kind"` // "tls" | "awg"
	Addr  string   `json:"addr"`
	Exit  string   `json:"exit"`
	Feeds []string `json:"feeds,omitempty"`
}

// parseRoutes validates the routes list against the servers list. Any bad
// entry rejects the whole list: the page then shows the servers as before
// plus a red "routes" check, instead of a half-drawn guess.
func parseRoutes(raw string, entries []Entry) ([]Route, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var routes []Route
	if err := json.Unmarshal([]byte(raw), &routes); err != nil {
		return nil, fmt.Errorf("routes: %w", err)
	}
	kindOf := map[string]string{}
	for _, e := range entries {
		kindOf[e.ID] = e.Kind
	}
	seen := map[string]bool{}
	for _, r := range routes {
		switch {
		case r.ID == "" || r.Label == "" || r.Addr == "" || r.Exit == "":
			return nil, fmt.Errorf("routes: %q needs id, label, addr and exit", r.ID)
		case r.Kind != "tls" && r.Kind != "awg":
			return nil, fmt.Errorf("routes: %s: kind must be tls or awg", r.ID)
		case seen[r.ID] || kindOf[r.ID] != "":
			return nil, fmt.Errorf("routes: duplicate id %s", r.ID)
		case kindOf[r.Exit] != "exit":
			return nil, fmt.Errorf("routes: %s: exit %q is not an exit in servers", r.ID, r.Exit)
		case r.Kind != "tls" && len(r.Feeds) > 0:
			return nil, fmt.Errorf("routes: %s: only tls routes take feeds", r.ID)
		}
		if _, _, err := net.SplitHostPort(r.Addr); err != nil {
			return nil, fmt.Errorf("routes: %s: addr: %w", r.ID, err)
		}
		for _, b := range r.Feeds {
			if kindOf[b] != "bridge" {
				return nil, fmt.Errorf("routes: %s: feed %q is not a bridge in servers", r.ID, b)
			}
		}
		seen[r.ID] = true
	}
	return routes, nil
}

// Source is everything the prober needs from the host process.
type Source struct {
	ConfigAddr string // e.g. http://172.17.0.1:8443
	AdminUser  string
	AdminPass  string
	// LocalDevices returns this host's device count (the primary's, on the
	// control plane) for the replica check.
	LocalDevices func() (int, error)
	// DBPing checks the local Postgres.
	DBPing func(ctx context.Context) error
	// DNSHost is the name clients poll for config (and the landing).
	DNSHost string
	// AWGMonitorDir holds <exit-id>.conf — the AmneziaWG client config of the
	// monitor peer on that exit (PRXNS-35). No file = the exit's awg routes
	// stay unknown.
	AWGMonitorDir string
}

type Check struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	State     State     `json:"state"`
	LatencyMS int64     `json:"latency_ms"`
	Devices   int       `json:"devices"`
	CheckedAt time.Time `json:"checked_at"`
	Detail    string    `json:"detail,omitempty"`
	Error     string    `json:"error,omitempty"`
}

type Node struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"`                  // clients|bridge|exit|route|internet|control|source|egress
	RouteKind    string   `json:"route_kind,omitempty"`  // route nodes: tls|awg
	Feeds        []string `json:"feeds,omitempty"`       // route nodes: bridges forwarding into it
	ReachedVia   string   `json:"reached_via,omitempty"` // exit nodes: label of the bridge/hop that answered when the direct probe did not
	Label        string   `json:"label"`
	Sub          string   `json:"sub,omitempty"`
	Addr         string   `json:"addr,omitempty"`
	Via          string   `json:"via,omitempty"`
	State        State    `json:"state"`
	LatencyMS    int64    `json:"latency_ms,omitempty"`
	Devices      int      `json:"devices"`
	TotalDevices int      `json:"total_devices,omitempty"`
	Error        string   `json:"error,omitempty"`
	Checks       []Check  `json:"checks,omitempty"`
}

type Edge struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	To        string `json:"to"`
	State     State  `json:"state"`
	Label     string `json:"label"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Devices   int    `json:"devices"`
	Error     string `json:"error,omitempty"`
}

type Snapshot struct {
	CheckedAt time.Time `json:"checked_at"`
	IntervalS int       `json:"interval_s"`
	Overall   State     `json:"overall"`
	Nodes     []Node    `json:"nodes"`
	Edges     []Edge    `json:"edges"`
	Checks    []Check   `json:"checks"`
}

// activeConn mirrors the exit's /admin/api/stats/active row.
type activeConn struct {
	DeviceID int    `json:"device_id"`
	RemoteIP string `json:"remote_ip"`
}

// probeResult is what one admin-API probe of an exit or bridge yields.
type probeResult struct {
	ok        bool
	latencyMS int64
	err       string
	conns     []activeConn
	total     int  // total_devices from /stats/overview (exits only)
	unknown   bool // not measured (e.g. no monitor key); err says why
}

// Prober owns the cached snapshot and the lazy loop.
type Prober struct {
	src     Source
	client  *http.Client
	now     func() time.Time
	probeFn func(ctx context.Context, addr string, withOverview bool) probeResult

	mu      sync.Mutex
	snap    *Snapshot
	lastReq time.Time
	running bool
}

func New(src Source) *Prober {
	p := &Prober{
		src: src,
		client: &http.Client{
			Timeout:   probeTimeout,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true},
		},
		now: time.Now,
	}
	p.probeFn = p.probeAdmin
	return p
}

// Snapshot returns the latest map, probing synchronously the first time so
// the page never paints an all-grey diagram, and keeps the loop alive.
func (p *Prober) Snapshot() *Snapshot {
	p.mu.Lock()
	p.lastReq = p.now()
	snap := p.snap
	start := !p.running
	if start {
		p.running = true
	}
	p.mu.Unlock()

	if snap == nil {
		snap = p.probeOnce()
		p.mu.Lock()
		p.snap = snap
		p.mu.Unlock()
	}
	if start {
		go p.loop()
	}
	return snap
}

func (p *Prober) loop() {
	t := time.NewTicker(Interval)
	defer t.Stop()
	for range t.C {
		p.mu.Lock()
		idle := p.now().Sub(p.lastReq) > IdleStop
		if idle {
			p.running = false
		}
		p.mu.Unlock()
		if idle {
			return
		}
		snap := p.probeOnce()
		p.mu.Lock()
		p.snap = snap
		p.mu.Unlock()
	}
}

// ---------------------------------------------------------------- probes

func (p *Prober) basicGet(ctx context.Context, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(p.src.AdminUser, p.src.AdminPass)
	return p.client.Do(req)
}

// fetchEntries reads the servers list, the egress proxy URL and the raw
// monitoring routes from the config service.
func (p *Prober) fetchEntries(ctx context.Context) ([]Entry, string, string, int64, error) {
	start := p.now()
	resp, err := p.basicGet(ctx, strings.TrimRight(p.src.ConfigAddr, "/")+"/api/admin/services")
	if err != nil {
		return nil, "", "", 0, err
	}
	defer resp.Body.Close()
	lat := p.now().Sub(start).Milliseconds()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", lat, fmt.Errorf("config service: HTTP %d", resp.StatusCode)
	}
	var cfg map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
		return nil, "", "", lat, fmt.Errorf("config service: %w", err)
	}
	var entries []Entry
	if raw := strings.TrimSpace(cfg["servers"]); raw != "" {
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			return nil, "", "", lat, fmt.Errorf("servers list: %w", err)
		}
	}
	for i := range entries {
		if entries[i].Kind == "" {
			entries[i].Kind = "exit"
		}
	}
	return entries, strings.TrimSpace(cfg["egress_proxy"]), cfg["routes"], lat, nil
}

// probeAdmin hits an exit's admin API at addr (directly, or through a
// bridge's DNAT). Reachability + latency come from /stats/active; exits also
// get /stats/overview for the replica check.
func (p *Prober) probeAdmin(ctx context.Context, addr string, withOverview bool) probeResult {
	start := p.now()
	resp, err := p.basicGet(ctx, "https://"+addr+"/admin/api/stats/active")
	if err != nil {
		return probeResult{err: err.Error(), latencyMS: p.now().Sub(start).Milliseconds()}
	}
	defer resp.Body.Close()
	lat := p.now().Sub(start).Milliseconds()
	if resp.StatusCode != http.StatusOK {
		return probeResult{err: fmt.Sprintf("HTTP %d", resp.StatusCode), latencyMS: lat}
	}
	var conns []activeConn
	if err := json.NewDecoder(resp.Body).Decode(&conns); err != nil {
		return probeResult{err: "bad stats payload: " + err.Error(), latencyMS: lat}
	}
	res := probeResult{ok: true, latencyMS: lat, conns: conns}
	if withOverview {
		if r2, err := p.basicGet(ctx, "https://"+addr+"/admin/api/stats/overview"); err == nil {
			var ov struct {
				TotalDevices int `json:"total_devices"`
			}
			_ = json.NewDecoder(r2.Body).Decode(&ov)
			r2.Body.Close()
			res.total = ov.TotalDevices
		}
	}
	return res
}

func (p *Prober) probeEgress(ctx context.Context, proxyURL string) (int64, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return 0, err
	}
	c := &http.Client{Timeout: probeTimeout, Transport: &http.Transport{Proxy: http.ProxyURL(u), DisableKeepAlives: true}}
	start := p.now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/v1/models", nil)
	resp, err := c.Do(req)
	if err != nil {
		return p.now().Sub(start).Milliseconds(), err
	}
	resp.Body.Close()
	return p.now().Sub(start).Milliseconds(), nil // any HTTP answer = the tunnel works (401 expected)
}

// monitorConf reads the exit's monitor-peer config from AWGMonitorDir.
func (p *Prober) monitorConf(exit string) (*awgConf, error) {
	raw, err := os.ReadFile(filepath.Join(p.src.AWGMonitorDir, exit+".conf"))
	if p.src.AWGMonitorDir == "" || err != nil {
		return nil, fmt.Errorf("no monitor key for %s", exit)
	}
	c, err := parseAWGConf(string(raw))
	if err != nil {
		return nil, fmt.Errorf("monitor key for %s: %w", exit, err)
	}
	return c, nil
}

// probeOnce runs every probe concurrently and assembles the snapshot.
func (p *Prober) probeOnce() *Snapshot {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout+2*time.Second)
	defer cancel()
	now := p.now()

	entries, egress, routesRaw, cfgLat, cfgErr := p.fetchEntries(ctx)
	routes, routesErr := parseRoutes(routesRaw, entries)

	results := map[string]probeResult{}
	var wg sync.WaitGroup
	var rmu sync.Mutex
	probe := func(id, addr string, withOverview bool) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := p.probeFn(ctx, addr, withOverview)
			rmu.Lock()
			results[id] = r
			rmu.Unlock()
		}()
	}
	// Bridges and hops reach the same admin API as the direct probe, so they
	// fetch the overview too: when Russia cuts the direct path, the exit's
	// devices and replica state still come through them.
	for _, e := range entries {
		probe(e.ID, e.Addr, true)
	}
	awgByExit := map[string][]Route{}
	for _, rt := range routes {
		switch rt.Kind {
		case "tls":
			probe(rt.ID, rt.Addr, true)
		case "awg":
			awgByExit[rt.Exit] = append(awgByExit[rt.Exit], rt)
		}
	}
	// One monitor key per exit, and the server drops an initiation that comes
	// within 20 ms of the previous one or carries an older timestamp — so an
	// exit's routes are probed one by one, different exits in parallel.
	for exit, rts := range awgByExit {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conf, confErr := p.monitorConf(exit)
			for _, rt := range rts {
				r := probeResult{unknown: true}
				if confErr != nil {
					r.err = confErr.Error()
				} else {
					pctx, cancel := context.WithTimeout(ctx, awgProbeTimeout)
					lat, err := probeAWG(pctx, conf, rt.Addr)
					cancel()
					r = probeResult{ok: err == nil, latencyMS: lat, err: errString(err)}
				}
				rmu.Lock()
				results[rt.ID] = r
				rmu.Unlock()
			}
		}()
	}
	var dbErr error
	var dbLat int64
	var dnsIPs []string
	var dnsErr error
	var egressLat int64
	var egressErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		if p.src.DBPing != nil {
			s := p.now()
			dbErr = p.src.DBPing(ctx)
			dbLat = p.now().Sub(s).Milliseconds()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		if p.src.DNSHost != "" {
			dnsIPs, dnsErr = net.DefaultResolver.LookupHost(ctx, p.src.DNSHost)
		}
	}()
	if egress != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			egressLat, egressErr = p.probeEgress(ctx, egress)
		}()
	}
	wg.Wait()

	local := -1
	if p.src.LocalDevices != nil {
		if n, err := p.src.LocalDevices(); err == nil {
			local = n
		}
	}

	return Build(BuildInput{
		Now: now, Entries: entries, Routes: routes, RoutesErr: routesErr, Results: results,
		ConfigLatencyMS: cfgLat, ConfigErr: cfgErr,
		DBLatencyMS: dbLat, DBErr: dbErr, LocalDevices: local,
		DNSHost: p.src.DNSHost, DNSIPs: dnsIPs, DNSErr: dnsErr,
		Egress: egress, EgressLatencyMS: egressLat, EgressErr: egressErr,
	})
}

// ---------------------------------------------------------------- graph

// BuildInput is the pure input of Build — everything measured, nothing live,
// so the graph logic is unit-testable without a network.
type BuildInput struct {
	Now             time.Time
	Entries         []Entry
	Routes          []Route // validated by parseRoutes
	RoutesErr       error
	Results         map[string]probeResult // by server id and route id; a route without a result is unknown
	ConfigLatencyMS int64
	ConfigErr       error
	DBLatencyMS     int64
	DBErr           error
	LocalDevices    int // -1 = unknown
	DNSHost         string
	DNSIPs          []string
	DNSErr          error
	Egress          string
	EgressLatencyMS int64
	EgressErr       error
}

func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func stateOf(ok bool) State {
	if ok {
		return OK
	}
	return Down
}

// Build turns measurements into nodes, edges and the checks table.
func Build(in BuildInput) *Snapshot {
	snap := &Snapshot{CheckedAt: in.Now, IntervalS: int(Interval / time.Second), Overall: Unknown}
	addCheck := func(c Check) {
		c.CheckedAt = in.Now
		snap.Checks = append(snap.Checks, c)
	}

	// Which bridges front which exit, and which remote IPs are bridges.
	bridgesOf := map[string][]Entry{}
	bridgeByHost := map[string]Entry{}
	var exits []Entry
	for _, e := range in.Entries {
		switch e.Kind {
		case "bridge":
			bridgesOf[e.Via] = append(bridgesOf[e.Via], e)
			bridgeByHost[hostOf(e.Addr)] = e
		default:
			exits = append(exits, e)
		}
	}

	// Monitoring routes by exit; tls routes also by the host the exit sees
	// (the route machine MASQUERADEs) and by the bridges that feed them.
	routesOf := map[string][]Route{}
	fedBy := map[string][]Route{}
	routeByHost := map[string]Route{} // host + "|" + exit id
	for _, rt := range in.Routes {
		routesOf[rt.Exit] = append(routesOf[rt.Exit], rt)
		if rt.Kind == "tls" {
			routeByHost[hostOf(rt.Addr)+"|"+rt.Exit] = rt
			for _, b := range rt.Feeds {
				fedBy[b] = append(fedBy[b], rt)
			}
		}
	}

	// Clients node — devices summed over every exit's active connections.
	allDevices := map[int]bool{}
	nodes := []Node{{ID: "clients", Kind: "clients", Label: "Clients", State: OK}}
	var edges []Edge

	for _, ex := range exits {
		r := in.Results[ex.ID]
		// The exit is alive if its admin API answered on any TLS path: direct,
		// through a bridge or through a hop. On 2026-12-01 Russia cut the direct
		// path to Tallinn and Zurich while the Tashkent bridges carried all the
		// traffic, and judging the exit by the direct probe painted a working exit
		// red with 0 devices. Every path ends at the same admin API, so the conns
		// and total of whichever answered describe the whole exit. Only the direct
		// clients → exit edge and the exit:<id> check keep the direct result.
		seen, reachedVia := r, ""
		for _, b := range bridgesOf[ex.ID] {
			if br := in.Results[b.ID]; !seen.ok && br.ok {
				seen, reachedVia = br, b.Label
			}
		}
		for _, rt := range routesOf[ex.ID] {
			if rr := in.Results[rt.ID]; !seen.ok && rt.Kind == "tls" && rr.ok {
				seen, reachedVia = rr, rt.Label
			}
		}
		alive := seen.ok
		direct := map[int]bool{}
		unknownPath := map[int]bool{}
		viaBridge := map[string]map[int]bool{}
		viaRoute := map[string]map[int]bool{}
		mark := func(m map[string]map[int]bool, id string, dev int) {
			if m[id] == nil {
				m[id] = map[int]bool{}
			}
			m[id][dev] = true
		}
		for _, c := range seen.conns {
			allDevices[c.DeviceID] = true
			if b, isBridge := bridgeByHost[c.RemoteIP]; isBridge && b.Via == ex.ID {
				mark(viaBridge, b.ID, c.DeviceID)
			} else if rt, isRoute := routeByHost[c.RemoteIP+"|"+ex.ID]; isRoute {
				mark(viaRoute, rt.ID, c.DeviceID)
			} else if ip := net.ParseIP(c.RemoteIP); ip != nil && (ip.IsPrivate() || ip.IsLoopback()) {
				// The host nginx SNI router hands every TLS conn to the proxy
				// container from the docker gateway (172.17.0.1), so the real
				// peer — and the path — is unknown: count it for the exit only.
				// Real attribution needs PROXY protocol from nginx.
				unknownPath[c.DeviceID] = true
			} else {
				direct[c.DeviceID] = true
			}
		}
		devices := map[int]bool{}
		for _, set := range []map[int]bool{direct, unknownPath} {
			for id := range set {
				devices[id] = true
			}
		}
		for _, group := range []map[string]map[int]bool{viaBridge, viaRoute} {
			for _, m := range group {
				for id := range m {
					devices[id] = true
				}
			}
		}
		nodes = append(nodes, Node{
			ID: ex.ID, Kind: "exit", Label: ex.Label, Addr: ex.Addr, Sub: hostOf(ex.Addr),
			State: stateOf(alive), LatencyMS: seen.latencyMS, Devices: len(devices), TotalDevices: seen.total,
			Error: map[bool]string{true: "", false: r.err}[alive], ReachedVia: reachedVia,
		})
		addCheck(Check{ID: "exit:" + ex.ID, Label: "Control plane → " + ex.Label + " (direct)", State: stateOf(r.ok),
			LatencyMS: r.latencyMS, Devices: len(direct), Detail: "TLS + /admin/api/stats/active on " + ex.Addr, Error: r.err})
		edges = append(edges, Edge{ID: "clients-" + ex.ID, From: "clients", To: ex.ID, State: stateOf(r.ok),
			Label: edgeLabel("direct", r.latencyMS, len(direct), r.ok), LatencyMS: r.latencyMS, Devices: len(direct), Error: r.err})
		edges = append(edges, Edge{ID: ex.ID + "-internet", From: ex.ID, To: "internet", State: stateOf(alive),
			Label: map[bool]string{true: "ok", false: "no answer"}[alive], Devices: len(devices),
			Error: map[bool]string{true: "", false: r.err}[alive]})

		for _, b := range bridgesOf[ex.ID] {
			br := in.Results[b.ID]
			// A bridge that feeds routes also carries their devices. With several
			// bridges feeding one route the split is unknowable, so each of them
			// gets all of the route's devices (overcount, never undercount).
			bridgeDevs := map[int]bool{}
			for id := range viaBridge[b.ID] {
				bridgeDevs[id] = true
			}
			for _, rt := range fedBy[b.ID] {
				for id := range viaRoute[rt.ID] {
					bridgeDevs[id] = true
				}
			}
			n := len(bridgeDevs)
			nodes = append(nodes, Node{ID: b.ID, Kind: "bridge", Label: b.Label, Addr: b.Addr, Via: ex.ID, Sub: hostOf(b.Addr),
				State: stateOf(br.ok), LatencyMS: br.latencyMS, Devices: n, Error: br.err})
			addCheck(Check{ID: "bridge:" + b.ID, Label: "via " + b.Label + " (" + b.Addr + ")", State: stateOf(br.ok),
				LatencyMS: br.latencyMS, Devices: n, Detail: "TCP through the bridge's DNAT to " + ex.Label + " (UDP not probed)", Error: br.err})
			edges = append(edges, Edge{ID: "clients-" + b.ID, From: "clients", To: b.ID, State: stateOf(br.ok),
				Label: devicesLabel(n), Devices: n, Error: br.err})
			if len(fedBy[b.ID]) == 0 {
				edges = append(edges, Edge{ID: b.ID + "-" + ex.ID, From: b.ID, To: ex.ID, State: stateOf(br.ok),
					Label: edgeLabel("bridge", br.latencyMS, -1, br.ok), LatencyMS: br.latencyMS, Devices: n, Error: br.err})
			}
			// The bridge's own probe runs end to end, so its state is the state
			// of the first leg: bridge red + route green = bridge → route broke.
			for _, rt := range fedBy[b.ID] {
				edges = append(edges, Edge{ID: b.ID + "-" + rt.ID, From: b.ID, To: rt.ID, State: stateOf(br.ok),
					Label: edgeLabel("bridge", br.latencyMS, -1, br.ok), LatencyMS: br.latencyMS, Devices: n, Error: br.err})
			}
		}

		for _, rt := range routesOf[ex.ID] {
			rr, probed := in.Results[rt.ID]
			st := Unknown
			if probed && !rr.unknown {
				st = stateOf(rr.ok)
			}
			n := len(viaRoute[rt.ID])
			kind, detail := "route", "TCP through "+rt.Addr+" to "+ex.Label
			if rt.Kind == "awg" {
				kind, detail = "handshake", "AmneziaWG handshake to "+rt.Addr
			}
			label := edgeLabel(kind, rr.latencyMS, -1, rr.ok)
			if st == Unknown {
				label = kind + " · not probed"
			}
			nodes = append(nodes, Node{ID: rt.ID, Kind: "route", RouteKind: rt.Kind, Label: rt.Label, Addr: rt.Addr, Via: ex.ID,
				Sub: hostOf(rt.Addr), Feeds: rt.Feeds, State: st, LatencyMS: rr.latencyMS, Devices: n, Error: rr.err})
			addCheck(Check{ID: "route:" + rt.ID, Label: rt.Label + " (" + rt.Addr + ")", State: st,
				LatencyMS: rr.latencyMS, Devices: n, Detail: detail, Error: rr.err})
			if len(rt.Feeds) == 0 {
				inLabel := devicesLabel(n)
				if rt.Kind == "awg" {
					inLabel = "AmneziaWG"
				}
				edges = append(edges, Edge{ID: "clients-" + rt.ID, From: "clients", To: rt.ID, State: st, Label: inLabel, Devices: n, Error: rr.err})
			}
			edges = append(edges, Edge{ID: rt.ID + "-" + ex.ID, From: rt.ID, To: ex.ID, State: st,
				Label: label, LatencyMS: rr.latencyMS, Devices: n, Error: rr.err})
		}

		// Replica freshness: the exit's total_devices vs the primary's.
		if alive {
			st, detail := OK, "in sync"
			if in.LocalDevices >= 0 && seen.total != in.LocalDevices {
				st, detail = Down, fmt.Sprintf("%d devices here, %d on the exit", in.LocalDevices, seen.total)
			} else if in.LocalDevices >= 0 {
				detail = fmt.Sprintf("%d devices on both", in.LocalDevices)
			}
			edges = append(edges, Edge{ID: "control-" + ex.ID, From: "control", To: ex.ID, State: st, Label: "DB replica · " + detail})
			addCheck(Check{ID: "replica:" + ex.ID, Label: "DB replica on " + ex.Label, State: st, Detail: detail})
		} else {
			edges = append(edges, Edge{ID: "control-" + ex.ID, From: "control", To: ex.ID, State: Unknown, Label: "DB replica · exit unreachable"})
		}
	}
	if in.RoutesErr != nil {
		addCheck(Check{ID: "routes", Label: "Monitoring routes (service_config.routes)", State: Down,
			Detail: "routes are drawn only when the whole list is valid", Error: in.RoutesErr.Error()})
	}
	nodes[0].Devices = len(allDevices)
	nodes[0].Sub = devicesLabel(len(allDevices)) + " online"

	// Control plane and its parts.
	cfgState := stateOf(in.ConfigErr == nil)
	dbState := stateOf(in.DBErr == nil)
	dnsState := stateOf(in.DNSErr == nil && len(in.DNSIPs) > 0)
	dnsDetail := "A → " + strings.Join(in.DNSIPs, ", ")
	if in.DNSErr != nil {
		dnsDetail = ""
	}
	control := Node{ID: "control", Kind: "control", Label: "Control plane", Sub: in.DNSHost, State: OK}
	control.Checks = []Check{
		{ID: "config", Label: "Config service", State: cfgState, LatencyMS: in.ConfigLatencyMS, Detail: "GET /api/admin/services (local)", Error: errString(in.ConfigErr), CheckedAt: in.Now},
		{ID: "db", Label: "Postgres (primary)", State: dbState, LatencyMS: in.DBLatencyMS, Detail: "SELECT 1", Error: errString(in.DBErr), CheckedAt: in.Now},
		{ID: "dns", Label: "DNS " + in.DNSHost, State: dnsState, Detail: dnsDetail, Error: errString(in.DNSErr), CheckedAt: in.Now},
	}
	for _, c := range control.Checks {
		if c.State != OK {
			control.State = Down
		}
		snap.Checks = append(snap.Checks, c)
	}
	nodes = append(nodes, control, Node{ID: "internet", Kind: "internet", Label: "Internet", State: OK})
	edges = append(edges, Edge{ID: "clients-control", From: "clients", To: "control", State: cfgState, Label: "config poll", LatencyMS: in.ConfigLatencyMS, Error: errString(in.ConfigErr)})

	// Optional Taskless egress path.
	if in.Egress != "" {
		st := stateOf(in.EgressErr == nil)
		nodes = append(nodes,
			Node{ID: "taskless", Kind: "source", Label: "Taskless", Sub: "api", State: st},
			Node{ID: "egress", Kind: "egress", Label: "Egress proxy", Sub: in.Egress, Addr: in.Egress, State: st, LatencyMS: in.EgressLatencyMS, Error: errString(in.EgressErr)})
		edges = append(edges,
			Edge{ID: "taskless-egress", From: "taskless", To: "egress", State: st, Label: edgeLabel("egress", in.EgressLatencyMS, -1, in.EgressErr == nil), LatencyMS: in.EgressLatencyMS, Error: errString(in.EgressErr)},
			Edge{ID: "egress-internet", From: "egress", To: "internet", State: st, Label: "Anthropic · Telegram"})
		addCheck(Check{ID: "egress", Label: "Taskless egress proxy (" + in.Egress + ")", State: st, LatencyMS: in.EgressLatencyMS,
			Detail: "CONNECT api.anthropic.com:443 through the proxy", Error: errString(in.EgressErr)})
	}

	snap.Nodes, snap.Edges = nodes, edges
	sort.SliceStable(snap.Checks, func(i, j int) bool { return snap.Checks[i].ID < snap.Checks[j].ID })
	snap.Overall = OK
	if len(in.Entries) == 0 && in.ConfigErr == nil {
		snap.Overall = Unknown
	}
	for _, c := range snap.Checks {
		if c.State == Down {
			snap.Overall = Down
			break
		}
	}
	return snap
}

func devicesLabel(n int) string {
	switch n {
	case 1:
		return "1 device"
	default:
		return fmt.Sprintf("%d devices", n)
	}
}

func edgeLabel(kind string, latencyMS int64, devices int, ok bool) string {
	if !ok {
		return kind + " · no answer"
	}
	parts := []string{kind, fmt.Sprintf("%d ms", latencyMS)}
	if devices >= 0 {
		parts = append(parts, devicesLabel(devices))
	}
	return strings.Join(parts, " · ")
}
