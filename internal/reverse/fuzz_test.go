package reverse

import (
	"bytes"
	"testing"
)

// FuzzReadClientHello feeds arbitrary bytes to the parser a server runs on a
// new peer. Anything it accepts must be within the protocol's bounds and mean
// the same when written back.
func FuzzReadClientHello(f *testing.F) {
	var valid bytes.Buffer
	if err := WriteClientHello(&valid, testToken, sampleBindings()); err != nil {
		f.Fatal(err)
	}
	f.Add(valid.Bytes())
	f.Add(valid.Bytes()[:valid.Len()-1])
	f.Add([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
	f.Add([]byte{})

	// What follows the token digest is all a fuzzer can usefully change; it
	// cannot guess the digest, so each input is also tried behind a valid one.
	prefix := bytes.Clone(valid.Bytes()[:4+1+tokenDigestLen])
	f.Add(bytes.Clone(valid.Bytes()[len(prefix):]))

	f.Fuzz(func(t *testing.T, raw []byte) {
		checkClientHello(t, raw)
		checkClientHello(t, append(bytes.Clone(prefix), raw...))
	})
}

func checkClientHello(t *testing.T, raw []byte) {
	t.Helper()
	hello, err := ReadClientHello(bytes.NewReader(raw), testToken)
	if err != nil {
		if hello != nil {
			t.Fatalf("returned a hello together with error %v", err)
		}
		return
	}
	if len(hello.Bindings) == 0 || len(hello.Bindings) > MaxBindings {
		t.Fatalf("accepted %d bindings", len(hello.Bindings))
	}
	var again bytes.Buffer
	if err := WriteClientHello(&again, testToken, hello.Bindings); err != nil {
		t.Fatalf("accepted a hello that cannot be written: %v", err)
	}
	if !bytes.HasPrefix(raw, again.Bytes()) {
		t.Fatalf("hello changed when written back:\n read %x\nwrote %x", raw, again.Bytes())
	}
}

// FuzzReadServerHello does the same for the reply a client reads.
func FuzzReadServerHello(f *testing.F) {
	for _, hello := range []ServerHello{
		{Status: StatusAccepted, Results: []BindResult{{OK: true}, {Message: "address already in use"}}},
		{Status: StatusAuthFailed},
	} {
		var raw bytes.Buffer
		if err := WriteServerHello(&raw, hello); err != nil {
			f.Fatal(err)
		}
		f.Add(raw.Bytes(), uint8(len(hello.Results)))
	}
	f.Fuzz(func(t *testing.T, raw []byte, expectBindings uint8) {
		hello, err := ReadServerHello(bytes.NewReader(raw), int(expectBindings))
		if err != nil {
			if hello != nil {
				t.Fatalf("returned a hello together with error %v", err)
			}
			return
		}
		want := 0
		if hello.Status == StatusAccepted {
			want = int(expectBindings)
		}
		if len(hello.Results) != want {
			t.Fatalf("status %v with %d results, want %d", hello.Status, len(hello.Results), want)
		}
	})
}
