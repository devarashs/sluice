package main

import (
	"runtime"
	"testing"
	"time"

	"github.com/devarashs/sluice/internal/process"
)

func TestMeasureCountsStacksAndDescriptors(t *testing.T) {
	const conns = 200
	got, err := measure(conns, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// Every goroutine has a stack of at least 2KiB and a connection has more
	// than one goroutine, so less than this means stacks were not counted.
	if got.stacks < conns*2048 {
		t.Errorf("stack growth = %d bytes for %d connections, want at least %d", got.stacks, conns, conns*2048)
	}
	if runtime.GOOS != "linux" {
		return
	}
	// The pool may hold a few spare pipes, so allow a little above the cost.
	perConn := got.perConnection(got.descriptors)
	if perConn < process.DescriptorsPerForward || perConn > process.DescriptorsPerForward+0.5 {
		t.Errorf("descriptors per connection = %.2f, want %d", perConn, process.DescriptorsPerForward)
	}
}

func TestMeasureRejectsNoConnections(t *testing.T) {
	if _, err := measure(0, 0); err == nil {
		t.Fatal("measure accepted zero connections")
	}
}
