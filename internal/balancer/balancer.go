// Package balancer spreads a project's traffic over its replicas: the ones on this machine and,
// for the primary machine, the balancers of the other machines running it. One pool per project,
// each on its own port so any ingress (tunnel, LAN proxy, tailnet) can point at it.
package balancer

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	StrategyRoundRobin = "round_robin"
	StrategyLeastConn  = "least_conn"
	StrategyIPHash     = "ip_hash"

	ModeSpread     = "spread"
	ModeLocalFirst = "local_first"

	// PoolKeyHeader carries the shared key from the primary's balancer to a peer's.
	PoolKeyHeader = "X-Ownship-Pool-Key"
	// HealthPath is answered by the balancer itself, so a peer can be probed as a whole.
	HealthPath = "/__ownship/balancer/health"

	failuresToDown = 2
)

// Config is one project's pool, as the control plane last described it.
type Config struct {
	ProjectID  string   `json:"projectId"`
	Strategy   string   `json:"strategy"`
	Mode       string   `json:"mode"`
	Locals     []string `json:"locals"`
	Peers      []Peer   `json:"peers"`
	PoolKey    string   `json:"poolKey"`
	HealthPath string   `json:"healthPath"`
	Ingress    bool     `json:"ingress"`
}

type Peer struct {
	URL    string `json:"url"`
	Weight int    `json:"weight"`
}

type upstream struct {
	key      string
	url      *url.URL
	weight   int
	peer     bool
	healthy  atomic.Bool
	fails    atomic.Int32
	inflight atomic.Int64
	current  int // smooth weighted round robin, guarded by the pool's mutex
}

// Resolve maps a local workload id to the address the orchestrator gave it.
type Resolve func(workloadID string) (string, bool)

type pool struct {
	cfg       Config
	port      int
	addr      string
	srv       *http.Server
	mu        sync.Mutex
	upstreams []*upstream
	proxy     *httputil.ReverseProxy
	cancel    context.CancelFunc
}

// Manager owns every pool on this machine.
type Manager struct {
	mu       sync.Mutex
	pools    map[string]*pool
	resolve  Resolve
	host     string
	state    *stateFile
	client   *http.Client
	listen   func(port int) (net.Listener, error)
	interval time.Duration
}

// New restores the pools saved at statePath, so ingress routes keep working across restarts.
func New(statePath, host string, resolve Resolve) *Manager {
	return newWithListen(statePath, host, resolve, func(port int) (net.Listener, error) {
		return net.Listen("tcp", fmt.Sprintf(":%d", port))
	})
}

func newWithListen(statePath, host string, resolve Resolve, listen func(int) (net.Listener, error)) *Manager {
	m := &Manager{
		pools:    map[string]*pool{},
		resolve:  resolve,
		host:     host,
		state:    loadState(statePath),
		client:   &http.Client{Timeout: 3 * time.Second},
		listen:   listen,
		interval: 5 * time.Second,
	}
	for _, cfg := range m.state.configs() {
		_, _ = m.Apply(cfg)
	}
	return m
}

// URL is where the project's pool listens, or "" without one.
func (m *Manager) URL(projectID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pools[projectID]; ok {
		return m.urlFor(p.port)
	}
	return ""
}

func (m *Manager) urlFor(port int) string { return fmt.Sprintf("http://%s:%d", m.host, port) }

// addr is the pool's real listening address, for tests that bind to a random port.
func (m *Manager) addr(projectID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pools[projectID]; ok && p.addr != "" {
		return "http://" + p.addr
	}
	return ""
}

// Apply replaces a pool's configuration, starting its listener the first time.
func (m *Manager) Apply(cfg Config) (string, error) {
	if cfg.ProjectID == "" {
		return "", errors.New("balancer: no project id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pools[cfg.ProjectID]
	if !ok {
		ln, port, err := m.bind(cfg.ProjectID)
		if err != nil {
			return "", err
		}
		ctx, cancel := context.WithCancel(context.Background())
		p = &pool{port: port, addr: ln.Addr().String(), cancel: cancel}
		p.proxy = &httputil.ReverseProxy{
			Rewrite:   func(pr *httputil.ProxyRequest) { pr.Out.Host = pr.In.Host; pr.SetXForwarded() },
			Transport: &retryTransport{p: p, base: http.DefaultTransport},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "no healthy replica", http.StatusBadGateway)
			},
		}
		p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = p.srv.Serve(ln) }()
		go m.probe(ctx, p)
		m.pools[cfg.ProjectID] = p
	}
	p.configure(cfg, m.resolve)
	m.state.put(cfg, p.port)
	return m.urlFor(p.port), nil
}

// AddLocal adds one workload on this machine to a project's pool, creating it if needed.
func (m *Manager) AddLocal(projectID, workloadID string, ingress bool) (string, error) {
	m.mu.Lock()
	cfg := Config{ProjectID: projectID, Strategy: StrategyRoundRobin, Mode: ModeSpread, Ingress: ingress}
	if p, ok := m.pools[projectID]; ok {
		p.mu.Lock()
		cfg = p.cfg
		p.mu.Unlock()
		cfg.Ingress = cfg.Ingress || ingress
	}
	m.mu.Unlock()
	for _, l := range cfg.Locals {
		if l == workloadID {
			return m.Apply(cfg)
		}
	}
	cfg.Locals = append(append([]string{}, cfg.Locals...), workloadID)
	return m.Apply(cfg)
}

// RemoveLocal drops a workload from every pool, as when its replica is destroyed.
func (m *Manager) RemoveLocal(workloadID string) {
	m.mu.Lock()
	var changed []Config
	for _, p := range m.pools {
		p.mu.Lock()
		cfg := p.cfg
		p.mu.Unlock()
		kept := cfg.Locals[:0:0]
		for _, l := range cfg.Locals {
			if l != workloadID {
				kept = append(kept, l)
			}
		}
		if len(kept) != len(cfg.Locals) {
			cfg.Locals = kept
			changed = append(changed, cfg)
		}
	}
	m.mu.Unlock()
	for _, cfg := range changed {
		_, _ = m.Apply(cfg)
	}
}

// Remove stops a project's pool and forgets its port.
func (m *Manager) Remove(projectID string) {
	m.mu.Lock()
	p, ok := m.pools[projectID]
	delete(m.pools, projectID)
	m.mu.Unlock()
	if ok {
		p.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.srv.Shutdown(ctx)
	}
	m.state.remove(projectID)
}

// Has reports whether a project has a pool on this machine.
func (m *Manager) Has(projectID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.pools[projectID]
	return ok
}

// bind reuses the saved port so routes stay valid, else hashes into 7500-7999 and probes on.
func (m *Manager) bind(projectID string) (net.Listener, int, error) {
	if port, ok := m.state.port(projectID); ok {
		if ln, err := m.listen(port); err == nil {
			return ln, portOf(ln, port), nil
		}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(projectID))
	start := int(h.Sum32() % 500)
	for i := 0; i < 500; i++ {
		port := 7500 + (start+i)%500
		if m.state.taken(port, projectID) {
			continue
		}
		if ln, err := m.listen(port); err == nil {
			return ln, portOf(ln, port), nil
		}
	}
	return nil, 0, errors.New("balancer: no free port in 7500-7999")
}

func portOf(ln net.Listener, fallback int) int {
	if a, ok := ln.Addr().(*net.TCPAddr); ok && a.Port > 0 {
		return a.Port
	}
	return fallback
}

func (p *pool) configure(cfg Config, resolve Resolve) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old := map[string]*upstream{}
	for _, u := range p.upstreams {
		old[u.key] = u
	}
	var next []*upstream
	add := func(key, raw string, weight int, peer bool) {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" {
			return
		}
		if weight < 1 {
			weight = 1
		}
		if u, ok := old[key]; ok && u.url.String() == parsed.String() {
			u.weight = weight
			next = append(next, u)
			return
		}
		u := &upstream{key: key, url: parsed, weight: weight, peer: peer}
		u.healthy.Store(true)
		next = append(next, u)
	}
	for _, wl := range cfg.Locals {
		if addr, ok := resolve(wl); ok {
			add("local:"+wl, addr, 1, false)
		}
	}
	for _, peer := range cfg.Peers {
		add("peer:"+peer.URL, peer.URL, peer.Weight, true)
	}
	p.cfg = cfg
	p.upstreams = next
}

func (p *pool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	key, ingress := p.cfg.PoolKey, p.cfg.Ingress
	p.mu.Unlock()
	fromPeer := key != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(PoolKeyHeader)), []byte(key)) == 1
	if !ingress && !fromPeer {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	r.Header.Del(PoolKeyHeader)
	if r.URL.Path == HealthPath && fromPeer {
		if p.anyHealthy(false) {
			w.WriteHeader(http.StatusNoContent)
		} else {
			http.Error(w, "no healthy replica", http.StatusServiceUnavailable)
		}
		return
	}
	// A request from a peer is served here, never bounced on, so two machines can't loop.
	ctx := context.WithValue(r.Context(), peerHopKey{}, fromPeer)
	p.proxy.ServeHTTP(w, r.WithContext(ctx))
}

type peerHopKey struct{}

func (p *pool) anyHealthy(peers bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, u := range p.upstreams {
		if (peers || !u.peer) && u.healthy.Load() {
			return true
		}
	}
	return false
}

// candidates are the upstreams a request may go to, healthy ones first by mode.
func (p *pool) candidates(localOnly bool, exclude map[*upstream]bool) []*upstream {
	var local, peers, all []*upstream
	for _, u := range p.upstreams {
		if exclude[u] || (localOnly && u.peer) {
			continue
		}
		all = append(all, u)
		if !u.healthy.Load() {
			continue
		}
		if u.peer {
			peers = append(peers, u)
		} else {
			local = append(local, u)
		}
	}
	switch {
	case p.cfg.Mode == ModeLocalFirst && len(local) > 0:
		return local
	case len(local)+len(peers) > 0:
		return append(local, peers...)
	default:
		// Every upstream failing its probe is more often a probe problem than a total outage.
		return all
	}
}

func (p *pool) pick(r *http.Request, exclude map[*upstream]bool) *upstream {
	localOnly, _ := r.Context().Value(peerHopKey{}).(bool)
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.candidates(localOnly, exclude)
	if len(c) == 0 {
		return nil
	}
	switch p.cfg.Strategy {
	case StrategyLeastConn:
		best := c[0]
		for _, u := range c[1:] {
			if float64(u.inflight.Load()+1)/float64(u.weight) < float64(best.inflight.Load()+1)/float64(best.weight) {
				best = u
			}
		}
		return best
	case StrategyIPHash:
		ip := clientIP(r)
		var best *upstream
		bestScore := math.Inf(-1)
		for _, u := range c {
			// Weighted rendezvous hashing: a replica leaving moves only its own visitors.
			h := fnv.New64a()
			_, _ = h.Write([]byte(ip + "|" + u.key))
			x := (float64(h.Sum64()>>11) + 0.5) / float64(uint64(1)<<53)
			score := float64(u.weight) / -math.Log(x)
			if score > bestScore {
				best, bestScore = u, score
			}
		}
		return best
	default:
		total := 0
		var best *upstream
		for _, u := range c {
			u.current += u.weight
			total += u.weight
			if best == nil || u.current > best.current {
				best = u
			}
		}
		best.current -= total
		return best
	}
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("CF-Connecting-IP"); v != "" {
		return v
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		return strings.TrimSpace(strings.Split(v, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (u *upstream) markFailure() {
	if u.fails.Add(1) >= failuresToDown {
		u.healthy.Store(false)
	}
}

func (u *upstream) markSuccess() {
	u.fails.Store(0)
	u.healthy.Store(true)
}

// retryTransport picks an upstream per attempt and tries another once when a safe request
// could not reach the first.
type retryTransport struct {
	p    *pool
	base http.RoundTripper
}

func (t *retryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tried := map[*upstream]bool{}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		u := t.p.pick(r, tried)
		if u == nil {
			break
		}
		tried[u] = true
		out := r.Clone(r.Context())
		out.URL.Scheme, out.URL.Host = u.url.Scheme, u.url.Host
		if u.peer {
			t.p.mu.Lock()
			out.Header.Set(PoolKeyHeader, t.p.cfg.PoolKey)
			t.p.mu.Unlock()
		}
		u.inflight.Add(1)
		res, err := t.base.RoundTrip(out)
		if err == nil {
			if res.StatusCode == http.StatusSwitchingProtocols {
				u.inflight.Add(-1)
				return res, nil
			}
			res.Body = &countedBody{ReadCloser: res.Body, u: u}
			return res, nil
		}
		u.inflight.Add(-1)
		u.markFailure()
		lastErr = err
		if !replayable(r) {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no upstream")
	}
	return nil, lastErr
}

func replayable(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return r.Body == nil || r.Body == http.NoBody
	}
	return false
}

type countedBody struct {
	io.ReadCloser
	u    *upstream
	once sync.Once
}

func (b *countedBody) Close() error {
	b.once.Do(func() { b.u.inflight.Add(-1) })
	return b.ReadCloser.Close()
}

// probe checks every upstream on an interval: a local one on the health path, a peer as a whole.
func (m *Manager) probe(ctx context.Context, p *pool) {
	t := time.NewTicker(m.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		p.mu.Lock()
		ups := append([]*upstream{}, p.upstreams...)
		path, key := p.cfg.HealthPath, p.cfg.PoolKey
		p.mu.Unlock()
		if path == "" {
			path = "/"
		}
		for _, u := range ups {
			target := *u.url
			if u.peer {
				target.Path = HealthPath
			} else {
				target.Path = path
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
			if err != nil {
				continue
			}
			if u.peer {
				req.Header.Set(PoolKeyHeader, key)
			}
			res, err := m.client.Do(req)
			if err != nil {
				u.markFailure()
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			_ = res.Body.Close()
			if res.StatusCode >= 500 {
				u.markFailure()
			} else {
				u.markSuccess()
			}
		}
	}
}
