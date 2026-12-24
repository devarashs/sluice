package relay

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestSplicedRelayPassesUrgentDataMark sends a TCP urgent byte in the middle of
// a stream. The kernel will not splice across the mark, so the relay has to
// step over it. The urgent byte itself is not relayed: it is not part of the
// stream a normal read returns.
func TestSplicedRelayPassesUrgentDataMark(t *testing.T) {
	left, right, _, _ := relayed(t, tcpPair, Options{})
	send := func(data string, flags int) {
		t.Helper()
		raw, err := left.(*net.TCPConn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var sendErr error
		if err := raw.Write(func(fd uintptr) bool {
			sendErr = unix.Sendto(int(fd), []byte(data), flags, nil)
			return sendErr != unix.EAGAIN
		}); err != nil {
			t.Fatal(err)
		}
		if sendErr != nil {
			t.Fatal(sendErr)
		}
	}
	send("before", 0)
	send("!", unix.MSG_OOB)
	send("after", 0)

	right.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len("beforeafter"))
	if n, err := io.ReadFull(right, got); err != nil {
		t.Fatalf("got %q then %v", got[:n], err)
	}
	if string(got) != "beforeafter" {
		t.Fatalf("got %q, want %q", got, "beforeafter")
	}
}

// TestSplicedRelayReportsALostPeer has the kernel give up on a peer for real:
// it stops reading, and TCP_USER_TIMEOUT makes that fatal after a moment. The
// waiting direction must take the resulting ETIMEDOUT for a lost connection,
// not for a watchdog poke, although both call themselves timeouts.
func TestSplicedRelayReportsALostPeer(t *testing.T) {
	_, relayA := tcpPair(t) // the near end never reads
	relayB, right := tcpPair(t)
	raw, err := relayA.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		optErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, 500)
	}); err != nil || optErr != nil {
		t.Fatal(err, optErr)
	}

	results := make(chan Result, 1)
	go func() { results <- Pipe(context.Background(), relayA, relayB, Options{}) }()
	go func() {
		data := make([]byte, 64<<10)
		for {
			if _, err := right.Write(data); err != nil {
				return
			}
		}
	}()
	if result := awaitResult(t, results, 20*time.Second); !errors.Is(result.Err, unix.ETIMEDOUT) {
		t.Fatalf("Err = %v, want ETIMEDOUT", result.Err)
	}
}

// TestSplicedRelayReportsAResetWhileIdle resets a connection that both
// directions are waiting on, which is when no splice is in progress.
func TestSplicedRelayReportsAResetWhileIdle(t *testing.T) {
	left, right, results, _ := relayed(t, tcpPair, Options{})
	if _, err := left.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	right.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(right, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	left.(*net.TCPConn).SetLinger(0)
	left.Close()
	if result := awaitResult(t, results, 5*time.Second); !errors.Is(result.Err, unix.ECONNRESET) || result.BytesAToB != 1 {
		t.Fatalf("result = %+v, want 1 byte and ECONNRESET", result)
	}
}
