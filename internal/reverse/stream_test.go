package reverse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/devarashs/sluice/internal/config"
	"github.com/devarashs/sluice/internal/relay"
)

// replyAfterEOF is a target that answers only once the request has ended, as a
// one-shot protocol does, with size bytes in two parts pause apart.
func replyAfterEOF(t *testing.T, size int, pause time.Duration) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				request, err := io.ReadAll(conn)
				if err != nil {
					return
				}
				reply := bytes.Repeat(request, size/len(request))
				conn.Write(reply[:size/2])
				time.Sleep(pause)
				conn.Write(reply[size/2:])
			}()
		}
	}()
	return l.Addr().String()
}

func TestHalfClosedRequestGetsItsFullReply(t *testing.T) {
	const token, size = "reverse-secret", 8 << 20 // several stream windows
	dir := t.TempDir()
	server := startServerWith(t, serverConfig(t, dir, token), func(*Server) {})
	public := freeAddr(t)
	deps := newDeps(nil)
	defer startClient(t, clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: public, TargetAddr: replyAfterEOF(t, size, 100*time.Millisecond)}}), deps)()
	waitReady(t, deps)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			user, err := net.Dial("tcp", public)
			if err != nil {
				t.Error(err)
				return
			}
			defer user.Close()
			user.SetDeadline(time.Now().Add(20 * time.Second))
			user.Write([]byte("req!"))
			user.(*net.TCPConn).CloseWrite()
			reply, err := io.ReadAll(user)
			if err != nil || !bytes.Equal(reply, bytes.Repeat([]byte("req!"), size/4)) {
				t.Errorf("got %d of %d bytes, err = %v", len(reply), size, err)
			}
		}()
	}
	wg.Wait()
}

func TestGoroutinesStayStableOverReconnects(t *testing.T) {
	const token, reconnects = "reverse-secret", 50
	dir := t.TempDir()
	server := startServerWith(t, serverConfig(t, dir, token), func(*Server) {})
	cfg := clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: "127.0.0.1:0", TargetAddr: "127.0.0.1:1"}})
	client, err := NewClient(cfg, newDeps(nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	session := func() {
		ended := make(chan error, 1)
		go func() { ended <- client.connectAndServe(ctx) }()
		for deadline := time.Now().Add(5 * time.Second); server.clients.Load() != 1; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no session")
			}
		}
		dropSessions(server)
		<-ended
		for deadline := time.Now().Add(5 * time.Second); server.clients.Load() != 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the session did not end")
			}
		}
	}
	session()
	before := runtime.NumGoroutine()
	for range reconnects {
		session()
	}
	var after int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if after = runtime.NumGoroutine(); after <= before+5 {
			return
		}
	}
	t.Errorf("%d goroutines after the first session, %d after %d more", before, after, reconnects)
}

// dropSessions closes the connection of every client session.
func dropSessions(s *Server) {
	s.bindings.mu.Lock()
	var conns []net.Conn
	for _, claims := range s.bindings.byPort {
		for _, c := range claims {
			conns = append(conns, c.tenant.conn)
		}
	}
	s.bindings.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

func TestStuckClientDoesNotDelayShutdown(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	cfg := serverConfig(t, dir, token)
	cfg.Listener.DrainTimeout = config.Duration(200 * time.Millisecond)
	server, stopServer := startServer(t, cfg, newDeps(nil))
	proxy := newFreezableProxy(t, server.Addr().String())
	public := freeAddr(t)
	deps := newDeps(nil)
	defer startClient(t, clientConfig(t, proxy.addr, token, filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: public, TargetAddr: taggedEchoServer(t, "")}}), deps)()
	waitReady(t, deps)

	// Users keep sending after the client's end stops reading, until the
	// server is blocked writing into the tunnel.
	users := make([]net.Conn, 24)
	for i := range users {
		conn, ok := echoes(t, public, 3*time.Second)
		if !ok {
			t.Fatal("no answer through the tunnel")
		}
		users[i] = conn
	}
	proxy.frozen.Store(true)
	var wg sync.WaitGroup
	for _, user := range users {
		wg.Add(1)
		go func() {
			defer wg.Done()
			user.SetWriteDeadline(time.Now().Add(time.Second))
			for err := error(nil); err == nil; {
				_, err = user.Write(make([]byte, 64<<10))
			}
		}()
	}
	wg.Wait()

	started := time.Now()
	stopServer()
	if took := time.Since(started); took > 3*time.Second {
		t.Errorf("shutdown took %s with a drain timeout of 200ms", took)
	}
}

// tunnelPair connects two tunnels over loopback.
func tunnelPair(t *testing.T, adjust func(*yamux.Config)) (server, client *tunnel) {
	t.Helper()
	near, far := loopbackPair(t)
	cfg := sessionConfig(io.Discard, DefaultStreamWindow)
	adjust(cfg)
	server, err := newTunnel(near, cfg, yamux.Server)
	if err != nil {
		t.Fatal(err)
	}
	client, err = newTunnel(far, cfg, yamux.Client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Session.Close(); client.Session.Close() })
	return server, client
}

func loopbackPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	near, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	far, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { near.Close(); far.Close() })
	return near, far
}

func openStream(t *testing.T, server, client *tunnel) (near, far *tunnelStream) {
	t.Helper()
	near, err := server.open()
	if err != nil {
		t.Fatal(err)
	}
	far, err = client.accept()
	if err != nil {
		t.Fatal(err)
	}
	return near, far
}

func TestReplyMayOutlastTheStreamCloseTimeout(t *testing.T) {
	server, client := tunnelPair(t, func(c *yamux.Config) { c.StreamCloseTimeout = 50 * time.Millisecond })
	near, far := openStream(t, server, client)
	near.Write([]byte("request"))
	near.CloseWrite()
	if got, err := io.ReadAll(far); err != nil || string(got) != "request" {
		t.Fatalf("request = %q, %v", got, err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := far.Write([]byte("reply")); err != nil {
		t.Fatal(err)
	}
	far.CloseWrite()
	near.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got, err := io.ReadAll(near); err != nil || string(got) != "reply" {
		t.Fatalf("reply = %q, %v", got, err)
	}
}

func TestClosingAfterHalfCloseStopsThePeer(t *testing.T) {
	server, client := tunnelPair(t, func(c *yamux.Config) { c.StreamCloseTimeout = 100 * time.Millisecond })
	for name, end := range map[string]func(*tunnelStream){
		"close": func(s *tunnelStream) { s.Close() },
		"reset": func(s *tunnelStream) { s.reset() },
	} {
		t.Run(name, func(t *testing.T) {
			near, far := openStream(t, server, client)
			near.CloseWrite()
			io.ReadAll(far) // the request has ended
			end(near)
			var err error
			for deadline := time.Now().Add(5 * time.Second); err == nil && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				_, err = far.Write([]byte("tick")) // a stream of events nobody reads
			}
			if !errors.Is(err, yamux.ErrConnectionReset) {
				t.Errorf("err = %v, want the peer told that the stream is gone", err)
			}
		})
	}
	if server.IsClosed() || client.IsClosed() {
		t.Error("ending a stream took the session with it")
	}
}

// TestSessionSurvivesEveryWayToEndAStream races half-close, close and reset
// against data on other streams, which would break the session if a frame were
// put in the wrong place or a FIN sent twice.
func TestSessionSurvivesEveryWayToEndAStream(t *testing.T) {
	server, client := tunnelPair(t, func(*yamux.Config) {})
	go func() {
		for {
			far, err := client.accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(far, far)
				far.CloseWrite()
				far.Close()
			}()
		}
	}()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 8<<10)
	var wg sync.WaitGroup
	for i := range 300 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			near, err := server.open()
			if err != nil {
				t.Error(err)
				return
			}
			defer near.Close()
			switch i % 3 {
			case 0:
				go func() { near.Write(payload); near.CloseWrite() }()
				near.SetReadDeadline(time.Now().Add(20 * time.Second))
				if got, err := io.ReadAll(near); err != nil || !bytes.Equal(got, payload) {
					t.Errorf("echoed %d of %d bytes, %v", len(got), len(payload), err)
				}
			case 1:
				near.Write(payload[:100])
				go near.CloseWrite()
				near.Close()
			case 2:
				near.Write(payload[:100])
				near.CloseWrite()
				near.reset()
			}
		}()
	}
	wg.Wait()
	if server.IsClosed() || client.IsClosed() {
		t.Fatal("the session broke")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		server.conn.mu.Lock()
		left := len(server.conn.streams)
		server.conn.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("%d streams are still followed", left)
			break
		}
	}
}

// TestPeerWithoutHalfCloseStillWorks talks to a peer that uses the library
// directly and closes a stream on the first EOF, as v0.1.0 does.
func TestPeerWithoutHalfCloseStillWorks(t *testing.T) {
	near, far := loopbackPair(t)
	server, err := newTunnel(near, sessionConfig(io.Discard, DefaultStreamWindow), yamux.Server)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Session.Close()
	old, err := yamux.Client(far, sessionConfig(io.Discard, DefaultStreamWindow))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	for range 20 {
		stream, err := server.open()
		if err != nil {
			t.Fatal(err)
		}
		peer, err := old.AcceptStream()
		if err != nil {
			t.Fatal(err)
		}
		stream.Write([]byte("hello"))
		stream.CloseWrite()
		if got, err := io.ReadAll(peer); err != nil || string(got) != "hello" {
			t.Fatalf("peer read %q, %v", got, err)
		}
		peer.Close()
		stream.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadAll(stream); err != nil {
			t.Fatalf("after the peer closed: %v", err)
		}
		stream.Close()
	}
	if server.IsClosed() || old.IsClosed() {
		t.Error("the session broke")
	}
}

func TestPeerThatNeverFinishesDoesNotDelayClose(t *testing.T) {
	server, client := tunnelPair(t, func(*yamux.Config) {})
	near, _ := openStream(t, server, client) // the far end does nothing at all
	user, relayed := loopbackPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan relay.Result, 1)
	go func() { done <- relay.Pipe(ctx, relayed, near, relay.Options{}) }()
	user.Write([]byte("x"))
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the relay is still waiting for the peer to finish")
	}
}

func TestRelayEndsWithItsSession(t *testing.T) {
	for name, peerFinishedFirst := range map[string]bool{"stream open": false, "peer had finished": true} {
		t.Run(name, func(t *testing.T) {
			server, client := tunnelPair(t, func(*yamux.Config) {})
			near, far := openStream(t, server, client)
			user, local := loopbackPair(t)
			done := make(chan relay.Result, 1)
			go func() { done <- near.relay(context.Background(), local, false, relay.Options{}) }()
			far.Write([]byte("last words"))
			got := make([]byte, 10)
			user.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.ReadFull(user, got); err != nil {
				t.Fatal(err)
			}
			if peerFinishedFirst {
				far.CloseWrite()
				if _, err := user.Read(got); err != io.EOF {
					t.Fatalf("err = %v, want the peer's EOF passed on", err)
				}
			}
			client.Session.Close()
			select { // although the user keeps its connection open
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("the relay outlived its session")
			}
		})
	}
}

// TestRequestsEndedBeforeAcceptKeepNoSlot opens as many streams as may be
// waiting for an acknowledgement, all half-closed before the client accepts
// them. While their replies are pending, one more must still open.
func TestRequestsEndedBeforeAcceptKeepNoSlot(t *testing.T) {
	server, client := tunnelPair(t, func(*yamux.Config) {})
	backlog := yamux.DefaultConfig().AcceptBacklog
	users := make([]*tunnelStream, backlog)
	for i := range users {
		stream, err := server.open()
		if err != nil {
			t.Fatal(err)
		}
		stream.CloseWrite()
		users[i] = stream
	}
	arrived := func() bool {
		client.conn.mu.Lock()
		defer client.conn.mu.Unlock()
		n := 0
		for _, s := range client.conn.streams {
			if s.peerFinished {
				n++
			}
		}
		return n == backlog
	}
	for deadline := time.Now().Add(5 * time.Second); !arrived(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the streams did not all arrive")
		}
	}
	targets := make(chan *tunnelStream, backlog+1)
	go func() {
		for {
			stream, err := client.accept()
			if err != nil {
				return
			}
			targets <- stream
		}
	}()

	opened := make(chan error, 1)
	go func() {
		_, err := server.open()
		opened <- err
	}()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("stream %d could not be opened", backlog+1)
	}

	// The late acknowledgement does not get in the way of the replies.
	for range backlog {
		target := <-targets
		target.Write([]byte("reply"))
		target.CloseWrite()
	}
	for _, user := range users {
		user.SetReadDeadline(time.Now().Add(5 * time.Second))
		if got, err := io.ReadAll(user); err != nil || string(got) != "reply" {
			t.Fatalf("reply = %q, %v", got, err)
		}
	}
}

// breakingTarget sends reply to whoever connects and then resets the
// connection. If accepted is not nil it hands the connection over instead.
func breakingTarget(t *testing.T, reply []byte, accepted chan<- net.Conn) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			if accepted != nil {
				accepted <- conn
				continue
			}
			conn.Write(reply)
			time.Sleep(100 * time.Millisecond) // let the reply out of the kernel
			conn.(*net.TCPConn).SetLinger(0)
			conn.Close()
		}
	}()
	return l.Addr().String()
}

func TestBrokenConnectionIsNotPassedOnAsComplete(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	server := startServerWith(t, serverConfig(t, dir, token), func(*Server) {})
	reply := bytes.Repeat([]byte("r"), 300<<10)
	accepted := make(chan net.Conn, 1)
	bindings := []ClientBinding{
		{PublicAddr: freeAddr(t), TargetAddr: breakingTarget(t, reply, nil)},
		{PublicAddr: freeAddr(t), TargetAddr: breakingTarget(t, nil, accepted)},
	}
	deps := newDeps(nil)
	defer startClient(t, clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"), bindings), deps)()
	waitReady(t, deps)

	t.Run("target", func(t *testing.T) {
		user, err := net.Dial("tcp", bindings[0].PublicAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer user.Close()
		user.SetReadDeadline(time.Now().Add(10 * time.Second))
		got, err := io.ReadAll(user)
		if err == nil || isTimeoutErr(err) {
			t.Errorf("err = %v, want the user told that the connection broke", err)
		}
		if !bytes.Equal(got, reply) {
			t.Errorf("the user got %d of the %d bytes sent before that", len(got), len(reply))
		}
	})
	t.Run("user", func(t *testing.T) {
		user, err := net.Dial("tcp", bindings[1].PublicAddr)
		if err != nil {
			t.Fatal(err)
		}
		user.Write([]byte("half an upload"))
		target := <-accepted
		defer target.Close()
		target.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(target, make([]byte, len("half an upload"))); err != nil {
			t.Fatal(err)
		}
		user.(*net.TCPConn).SetLinger(0)
		user.Close()
		if _, err := target.Read(make([]byte, 1)); err == nil || err == io.EOF || isTimeoutErr(err) {
			t.Errorf("err = %v, want the target told that the connection broke", err)
		}
	})
}

// TestFinishedReplySurvivesTheEndOfItsSession ends the session while a complete
// reply is still on its way to a slow user.
func TestFinishedReplySurvivesTheEndOfItsSession(t *testing.T) {
	server, client := tunnelPair(t, func(*yamux.Config) {})
	near, far := openStream(t, server, client)
	user, local := net.Pipe() // no kernel buffer: every byte waits for the user
	defer user.Close()
	done := make(chan relay.Result, 1)
	go func() { done <- near.relay(context.Background(), local, false, relay.Options{}) }()

	reply := bytes.Repeat([]byte("reply..."), 25<<10)
	if _, err := far.Write(reply); err != nil {
		t.Fatal(err)
	}
	far.CloseWrite()
	far.Write(nil)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		finished := false
		server.conn.note(near.StreamID(), func(s *muxStream) { finished = s.peerFinished })
		if finished {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the end of the reply did not arrive")
		}
	}
	client.Session.Close()
	<-server.CloseChan()

	user.SetReadDeadline(time.Now().Add(5 * time.Second))
	if got, err := io.ReadAll(user); err != nil || !bytes.Equal(got, reply) {
		t.Errorf("the user got %d of %d bytes, %v", len(got), len(reply), err)
	}
	if result := <-done; errors.Is(result.Err, yamux.ErrSessionShutdown) {
		t.Error("a complete reply was treated as cut short, which resets the user")
	}
}
