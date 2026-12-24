package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devarashs/sluice/internal/process"
)

// runAsSluice makes the test binary behave as the sluice command, so a test
// can start real processes and look at their descriptors from outside.
const runAsSluice = "SLUICE_TEST_RUN_AS_COMMAND"

func TestMain(m *testing.M) {
	if os.Getenv(runAsSluice) != "" {
		os.Exit(Run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// TestDescriptorsPerConnection holds idle connections through every mode and
// counts what each process has open. The expected figures are the ones in
// docs/tuning.md; change both together.
func TestDescriptorsPerConnection(t *testing.T) {
	const connections = 40
	dir := t.TempDir()
	target := startEcho(t)

	addrs := freeAddrs(t, 10)
	forwardAddr, receiverAddr, entryAddr, tunnelAddr, publicAddr := addrs[0], addrs[1], addrs[2], addrs[3], addrs[4]
	admin := addrs[5:]

	forward := startSluice(t, dir, admin[0], "forward", []string{"forward"}, map[string]any{
		"listenAddr": forwardAddr, "targetAddr": target,
	})

	receiver := startSluice(t, dir, admin[1], "receiver", []string{"tls", "receiver"}, map[string]any{
		"listenAddr": receiverAddr, "targetAddr": target, "certFile": "receiver.crt", "keyFile": "receiver.key",
	})
	entry := startSluice(t, dir, admin[2], "entry", []string{"tls", "entry"}, map[string]any{
		"listenAddr": entryAddr, "receiverAddr": receiverAddr, "pinnedCertFile": "receiver.crt",
	})

	server := startSluice(t, dir, admin[3], "server", []string{"reverse", "server"}, map[string]any{
		"tunnelListenAddr": tunnelAddr, "token": "descriptor-test-token",
		"certFile": "server.crt", "keyFile": "server.key",
	})
	client := startSluice(t, dir, admin[4], "client", []string{"reverse", "client"}, map[string]any{
		"serverAddr": tunnelAddr, "token": "descriptor-test-token", "pinnedCertFile": "server.crt",
		"bindings": []map[string]string{{"publicAddr": publicAddr, "targetAddr": target}},
	})

	type cost struct {
		name    string
		process *sluiceProcess
		sockets int
		pipes   int
	}
	cases := []struct {
		name  string
		addr  string
		costs []cost
	}{
		{"forward", forwardAddr, []cost{{"forward", forward, process.DescriptorsPerIdleForward, 0}}},
		{"tls", entryAddr, []cost{{"tls entry", entry, 2, 0}, {"tls receiver", receiver, 2, 0}}},
		{"reverse", publicAddr, []cost{{"reverse server", server, 1, 0}, {"reverse client", client, 1, 0}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := make([]descriptors, len(c.costs))
			for i, cost := range c.costs {
				before[i] = cost.process.descriptors(t)
			}
			for range connections {
				openIdle(t, c.addr)
			}
			for i, cost := range c.costs {
				want := descriptors{
					sockets: before[i].sockets + connections*cost.sockets,
					pipes:   before[i].pipes + connections*cost.pipes,
				}
				var got descriptors
				if !eventually(func() bool { cost.process.collect(t); got = cost.process.descriptors(t); return got == want }) {
					t.Errorf("%s with %d idle connections: %+v, started from %+v, want %+v", cost.name, connections, got, before[i], want)
				}
			}
		})
	}
}

// TestDescriptorsPerBusyForward fills connections until nobody reads in either
// direction, so both are stuck mid-transfer, which is when a forwarded
// connection costs the most.
func TestDescriptorsPerBusyForward(t *testing.T) {
	const connections = 10
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go flood(conn)
		}
	}()

	addr := freeAddrs(t, 2)
	forward := startSluice(t, t.TempDir(), addr[1], "forward", []string{"forward"}, map[string]any{
		"listenAddr": addr[0], "targetAddr": listener.Addr().String(),
	})
	before := forward.descriptors(t)
	for range connections {
		conn, err := net.DialTimeout("tcp", addr[0], 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		go flood(conn)
	}

	want := descriptors{
		sockets: before.sockets + connections*2,
		pipes:   before.pipes + connections*(process.DescriptorsPerBusyForward-2),
	}
	var got descriptors
	if !eventually(func() bool { forward.collect(t); got = forward.descriptors(t); return got == want }) {
		t.Errorf("%d busy connections: %+v, started from %+v, want %+v", connections, got, before, want)
	}
}

// flood writes to conn, and never reads, until conn is closed.
func flood(conn net.Conn) {
	defer conn.Close()
	data := make([]byte, 64<<10)
	for {
		if _, err := conn.Write(data); err != nil {
			return
		}
	}
}

// descriptors counts the open descriptors of a process that connections cost.
type descriptors struct {
	sockets, pipes int
}

type sluiceProcess struct {
	pid   int
	admin string
}

// collect makes the process run a garbage collection. Go keeps used pipes in a
// pool that only collections empty, and the test is about what connections
// hold, not about what the pool still has from opening them.
func (p *sluiceProcess) collect(t *testing.T) {
	t.Helper()
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := client.Get("http://" + p.admin + "/debug/pprof/heap?gc=1")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
}

func (p *sluiceProcess) descriptors(t *testing.T) descriptors {
	t.Helper()
	dir := fmt.Sprintf("/proc/%d/fd", p.pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var count descriptors
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue // closed since the directory was read
		}
		switch {
		case strings.HasPrefix(link, "socket:"):
			count.sockets++
		case strings.HasPrefix(link, "pipe:"):
			count.pipes++
		}
	}
	return count
}

// startSluice runs one mode as its own process in dir, with its admin endpoints on
// admin, and waits until it
// reports ready.
func startSluice(t *testing.T, dir, admin, name string, command []string, cfg map[string]any) *sluiceProcess {
	t.Helper()
	cfg["admin"] = map[string]string{"listenAddr": admin}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, name+".log"))
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], append(command, "-config", name+".json")...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), runAsSluice+"=1")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		log.Close()
		if t.Failed() {
			output, _ := os.ReadFile(log.Name())
			t.Logf("%s log:\n%s", name, output)
		}
	})

	// One request per connection, so probing leaves no idle socket behind in
	// the process being counted.
	probe := http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	ready := eventually(func() bool {
		response, err := probe.Get("http://" + admin + "/readyz")
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	if !ready {
		t.Fatalf("%s did not become ready", name)
	}
	return &sluiceProcess{pid: cmd.Process.Pid, admin: admin}
}

// openIdle opens a connection, proves it reaches the target and back, and
// leaves it idle until the test ends.
func openIdle(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
}

// startEcho runs a target that sends back whatever it receives.
func startEcho(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String()
}

// freeAddrs returns n different loopback addresses nothing listens on right now.
// It holds all of them before releasing any, so none repeats.
func freeAddrs(t *testing.T, n int) []string {
	t.Helper()
	addrs := make([]string, n)
	for i := range addrs {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		addrs[i] = listener.Addr().String()
	}
	return addrs
}

// eventually polls condition for up to ten seconds.
func eventually(condition func() bool) bool {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if condition() {
			return true
		}
	}
	return false
}
