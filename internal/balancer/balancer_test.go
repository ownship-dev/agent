package balancer

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// backend answers with its name and counts the requests it served.
func backend(t *testing.T, name string, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, name)
	}))
	t.Cleanup(s.Close)
	return s, &n
}

func newManager(t *testing.T, addrs map[string]string) *Manager {
	t.Helper()
	m := New(filepath.Join(t.TempDir(), "balancers.json"), "127.0.0.1", func(id string) (string, bool) {
		a, ok := addrs[id]
		return a, ok
	})
	m.listen = func(int) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	t.Cleanup(func() {
		for id := range m.pools {
			m.Remove(id)
		}
	})
	return m
}

func get(t *testing.T, url string, header map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func applyOn(t *testing.T, m *Manager, cfg Config) string {
	t.Helper()
	m.listen = func(int) (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") }
	if _, err := m.Apply(cfg); err != nil {
		t.Fatal(err)
	}
	return m.addr(cfg.ProjectID)
}

func TestRoundRobinSpreadsEvenly(t *testing.T) {
	a, na := backend(t, "a", 200)
	b, nb := backend(t, "b", 200)
	m := newManager(t, map[string]string{"p": a.URL, "r1": b.URL})
	url := applyOn(t, m, Config{ProjectID: "p", Strategy: StrategyRoundRobin, Mode: ModeSpread, Locals: []string{"p", "r1"}, Ingress: true})
	for i := 0; i < 10; i++ {
		if code, _ := get(t, url, nil); code != 200 {
			t.Fatalf("status %d", code)
		}
	}
	if na.Load() != 5 || nb.Load() != 5 {
		t.Fatalf("got %d/%d, want 5/5", na.Load(), nb.Load())
	}
}

func TestPeerWeightAndKey(t *testing.T) {
	local, nl := backend(t, "local", 200)
	remote, nr := backend(t, "remote", 200)
	peerSide := newManager(t, map[string]string{"r2": remote.URL})
	peerURL := applyOn(t, peerSide, Config{ProjectID: "p", Locals: []string{"r2"}, PoolKey: "k", Ingress: false})

	// A peer pool refuses anyone without the key.
	if code, _ := get(t, peerURL, nil); code != http.StatusForbidden {
		t.Fatalf("peer without key: %d", code)
	}

	m := newManager(t, map[string]string{"p": local.URL})
	url := applyOn(t, m, Config{ProjectID: "p", Locals: []string{"p"}, Peers: []Peer{{URL: peerURL, Weight: 3}}, PoolKey: "k", Ingress: true})
	for i := 0; i < 8; i++ {
		get(t, url, nil)
	}
	if nl.Load() != 2 || nr.Load() != 6 {
		t.Fatalf("got local %d remote %d, want 2/6", nl.Load(), nr.Load())
	}
}

func TestLocalFirstFailsOverToPeers(t *testing.T) {
	remote, nr := backend(t, "remote", 200)
	peerSide := newManager(t, map[string]string{"r2": remote.URL})
	peerURL := applyOn(t, peerSide, Config{ProjectID: "p", Locals: []string{"r2"}, PoolKey: "k"})

	m := newManager(t, map[string]string{"p": "http://127.0.0.1:1"})
	url := applyOn(t, m, Config{ProjectID: "p", Mode: ModeLocalFirst, Locals: []string{"p"}, Peers: []Peer{{URL: peerURL, Weight: 1}}, PoolKey: "k", Ingress: true})
	// The dead local replica fails the first attempt; the retry reaches the peer.
	if code, body := get(t, url, nil); code != 200 || body != "remote" {
		t.Fatalf("got %d %q", code, body)
	}
	if nr.Load() != 1 {
		t.Fatalf("peer served %d", nr.Load())
	}
}

func TestIPHashIsSticky(t *testing.T) {
	a, _ := backend(t, "a", 200)
	b, _ := backend(t, "b", 200)
	c, _ := backend(t, "c", 200)
	m := newManager(t, map[string]string{"p": a.URL, "r1": b.URL, "r2": c.URL})
	url := applyOn(t, m, Config{ProjectID: "p", Strategy: StrategyIPHash, Locals: []string{"p", "r1", "r2"}, Ingress: true})
	_, first := get(t, url, map[string]string{"CF-Connecting-IP": "203.0.113.7"})
	for i := 0; i < 5; i++ {
		if _, body := get(t, url, map[string]string{"CF-Connecting-IP": "203.0.113.7"}); body != first {
			t.Fatalf("visitor moved from %s to %s", first, body)
		}
	}
}

func TestProbeTakesFailingReplicaOut(t *testing.T) {
	good, ng := backend(t, "good", 200)
	bad, _ := backend(t, "bad", 503)
	m := newManager(t, map[string]string{"p": good.URL, "r1": bad.URL})
	m.interval = 20 * time.Millisecond
	url := applyOn(t, m, Config{ProjectID: "p", Locals: []string{"p", "r1"}, HealthPath: "/healthz", Ingress: true})
	time.Sleep(150 * time.Millisecond)
	for i := 0; i < 4; i++ {
		if _, body := get(t, url, nil); body != "good" {
			t.Fatalf("routed to %s", body)
		}
	}
	if ng.Load() < 4 {
		t.Fatalf("good served %d", ng.Load())
	}
}

// portListener reports the port it was asked for, so a test never depends on a real port being free.
type portListener struct {
	net.Listener
	port int
}

func (l portListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: l.port} }

func TestStateKeepsPortAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "balancers.json")
	resolve := func(string) (string, bool) { return "http://127.0.0.1:9", true }
	var asked []int
	listen := func(port int) (net.Listener, error) {
		asked = append(asked, port)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		return portListener{ln, port}, err
	}
	m := newWithListen(path, "127.0.0.1", resolve, listen)
	if _, err := m.Apply(Config{ProjectID: "p", Locals: []string{"p"}, Ingress: true}); err != nil {
		t.Fatal(err)
	}
	port, _ := m.state.port("p")
	m.Remove("p")
	m.state.put(Config{ProjectID: "p", Locals: []string{"p"}, Ingress: true}, port)

	asked = nil
	again := newWithListen(path, "127.0.0.1", resolve, listen)
	defer again.Remove("p")
	if len(asked) != 1 || asked[0] != port {
		t.Fatalf("restore asked for ports %v, want only %d", asked, port)
	}
	if got := again.URL("p"); got != fmt.Sprintf("http://127.0.0.1:%d", port) {
		t.Fatalf("restored at %s, want port %d", got, port)
	}
}
