// Command sluice-capacity measures how much Go memory and how many file
// descriptors one idle forwarded connection costs on the host it runs on, so an operator can turn a memory
// budget into a connection ceiling.
//
// It stands up a forward in-process to a local accept-and-hold server, opens
// -conns connections through it, waits for them to settle, and reports the
// growth per connection. It is a development and sizing tool; it is not
// built into the sluice binary or shipped in releases.
//
// Usage:
//
//	go run ./cmd/sluice-capacity -conns 20000
//
// The per-connection figure is meaningful only on the target OS: the relay's
// splice fast path on Linux holds no user-space buffer, while other platforms
// keep a pooled buffer per active copy. Run it on the box you will deploy to.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"time"

	"github.com/devarashs/sluice/internal/admin"
	"github.com/devarashs/sluice/internal/app"
	"github.com/devarashs/sluice/internal/config"
	"github.com/devarashs/sluice/internal/forward"
	"github.com/devarashs/sluice/internal/metrics"
	"github.com/devarashs/sluice/internal/version"
)

func main() {
	conns := flag.Int("conns", 10000, "number of concurrent idle connections to open")
	settle := flag.Duration("settle", 3*time.Second, "time to let connections settle before measuring")
	flag.Parse()

	if err := run(*conns, *settle); err != nil {
		fmt.Fprintln(os.Stderr, "sluice-capacity:", err)
		os.Exit(1)
	}
}

func run(conns int, settle time.Duration) error {
	fmt.Println(version.String())
	fmt.Printf("opening %d connections through the forwarder, then settling for %v...\n", conns, settle)
	c, err := measure(conns, settle)
	if err != nil {
		return err
	}

	fmt.Println("---")
	fmt.Printf("connections held:         %d\n", conns)
	fmt.Printf("heap growth:              %s\n", config.ByteSize(c.heap))
	fmt.Printf("goroutine stack growth:   %s\n", config.ByteSize(c.stacks))
	fmt.Printf("per connection (heap):    ~%.0f bytes\n", c.perConnection(c.heap))
	fmt.Printf("per connection (stacks):  ~%.0f bytes\n", c.perConnection(c.stacks))
	fmt.Printf("per connection (memory):  ~%.0f bytes\n", c.perConnection(c.heap+c.stacks))
	if c.descriptors >= 0 {
		fmt.Printf("per connection (files):   ~%.1f descriptors\n", c.perConnection(c.descriptors))
	} else {
		fmt.Println("per connection (files):   not available on this platform")
	}
	fmt.Println("---")
	fmt.Printf("A host with B bytes for the relay's Go memory can hold roughly B / %.0f connections,\n", c.perConnection(c.heap+c.stacks))
	fmt.Println("if its descriptor limit allows. Memory includes this tool's own end of every")
	fmt.Println("connection, so it reads slightly high; descriptors are the forwarder's alone.")
	fmt.Println("Kernel memory for sockets and pipes is extra; see docs/tuning.md.")
	return nil
}

// cost is what a number of idle connections added to the process.
type cost struct {
	conns  int
	heap   int64
	stacks int64
	// descriptors counts the forwarder's descriptors, without this tool's own
	// two sockets per connection. Negative where they cannot be counted.
	descriptors int64
}

func (c cost) perConnection(total int64) float64 {
	return float64(total) / float64(c.conns)
}

// measure opens conns connections through an in-process forwarder and reports
// what they cost once settled.
func measure(conns int, settle time.Duration) (cost, error) {
	if conns < 1 {
		return cost{}, fmt.Errorf("-conns must be at least 1, got %d", conns)
	}
	target := startHoldServer()
	forwardAddr, err := startForward(target)
	if err != nil {
		return cost{}, err
	}

	heapBefore, stacksBefore := memoryInUse()
	descriptorsBefore := openDescriptors()

	held := make([]net.Conn, 0, conns)
	defer func() {
		for _, c := range held {
			c.Close()
		}
	}()
	for i := 0; i < conns; i++ {
		c, err := net.Dial("tcp", forwardAddr)
		if err != nil {
			return cost{}, fmt.Errorf("after %d connections: %w (raise ulimit -n, or lower -conns)", i, err)
		}
		held = append(held, c)
		// One byte so the relay is fully established, then leave the
		// connection idle and open.
		if _, err := c.Write([]byte{'x'}); err != nil {
			return cost{}, fmt.Errorf("write on connection %d: %w", i, err)
		}
	}
	time.Sleep(settle)

	heap, stacks := memoryInUse()
	// Go drops pooled splice pipes over two collections and closes them shortly
	// after. They are left over from opening the connections, not held by them.
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	result := cost{conns: conns, heap: heap - heapBefore, stacks: stacks - stacksBefore, descriptors: -1}
	if descriptorsBefore >= 0 {
		result.descriptors = openDescriptors() - descriptorsBefore - 2*int64(conns)
	}
	return result, nil
}

// startHoldServer accepts connections and holds them open without reading, so
// the far side of every forwarded connection stays established and idle.
func startHoldServer() string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	go func() {
		var held []net.Conn
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			held = append(held, conn) // keep a reference so it is not GC'd/closed
		}
	}()
	return listener.Addr().String()
}

func startForward(target string) (string, error) {
	cfg := &forward.Config{
		Common:     app.Common{Admin: admin.Config{Disabled: true}},
		ListenAddr: "127.0.0.1:0",
		TargetAddr: target,
	}
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	deps := app.Deps{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: metrics.NewRegistry(),
		Ready:    app.NewReadiness(),
	}
	f, err := forward.New(cfg, deps)
	if err != nil {
		return "", err
	}
	go f.Serve(context.Background())
	for deps.Ready.Check() != nil {
		time.Sleep(time.Millisecond)
	}
	return f.Addr().String(), nil
}

// memoryInUse returns the heap and goroutine-stack bytes in use after a
// collection. Stacks are counted apart from the heap by the runtime, and with
// several goroutines per connection they are a large share of the cost.
func memoryInUse() (heap, stacks int64) {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapInuse), int64(m.StackInuse)
}

// openDescriptors counts this process's open files, or returns -1 on a
// platform without /proc.
func openDescriptors() int64 {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return int64(len(entries))
}
