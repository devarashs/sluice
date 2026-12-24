package relay

import (
	"io"
	"sync/atomic"
	"testing"
	"time"
)

// TestCountsAreReportedWhileTheRelayRuns proves bytes are published as they
// move, not only when the relay ends, and that they add up to the result.
func TestCountsAreReportedWhileTheRelayRuns(t *testing.T) {
	for kind, newPair := range pairKinds {
		t.Run(kind, func(t *testing.T) {
			var up, down atomic.Int64
			left, right, results, cancel := relayed(t, newPair, Options{
				CountAToB: func(n int64) { up.Add(n) },
				CountBToA: func(n int64) { down.Add(n) },
			})
			deadline := time.Now().Add(10 * time.Second)
			left.SetDeadline(deadline)
			right.SetDeadline(deadline)

			waitFor := func(counter *atomic.Int64, want int64) {
				t.Helper()
				for counter.Load() != want {
					if time.Now().After(deadline) {
						t.Fatalf("reported %d bytes while open, want %d", counter.Load(), want)
					}
					time.Sleep(time.Millisecond)
				}
			}
			for round := int64(1); round <= 3; round++ {
				if _, err := left.Write(make([]byte, 100)); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(right, make([]byte, 100)); err != nil {
					t.Fatal(err)
				}
				waitFor(&up, 100*round)
				if _, err := right.Write(make([]byte, 7)); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(left, make([]byte, 7)); err != nil {
					t.Fatal(err)
				}
				waitFor(&down, 7*round)
			}

			cancel()
			result := awaitResult(t, results, 5*time.Second)
			if result.BytesAToB != up.Load() || result.BytesBToA != down.Load() {
				t.Errorf("result %+v, reported %d and %d", result, up.Load(), down.Load())
			}
		})
	}
}
