package telnet

import (
	"bytes"
	"testing"
)

// /localecho as TinyFugue does it: off asks DO ECHO, on asks DONT ECHO; the answer is not acknowledged again, and the
// echo state follows the server's answer.
func TestRequestEcho(t *testing.T) {
	m := New(Config{})
	if b := m.RequestEcho(true); b != nil {
		t.Fatalf("already echoing locally: nothing to ask, got %v", b)
	}
	if b := m.RequestEcho(false); !bytes.Equal(b, []byte{IAC, DO, OptEcho}) {
		t.Fatalf("/localecho off must send IAC DO ECHO, got %v", b)
	}
	_, reply, evs := m.Feed([]byte{IAC, WILL, OptEcho})
	if len(reply) != 0 {
		t.Fatalf("the answer to our DO must not be acknowledged, got %v", reply)
	}
	if !m.RemoteEcho() || !hasEcho(evs, true) {
		t.Fatal("the server's WILL ECHO turns remote echo on")
	}
	if b := m.RequestEcho(true); !bytes.Equal(b, []byte{IAC, DONT, OptEcho}) {
		t.Fatalf("/localecho on must send IAC DONT ECHO, got %v", b)
	}
	_, reply, evs = m.Feed([]byte{IAC, WONT, OptEcho})
	if len(reply) != 0 {
		t.Fatalf("the answer to our DONT must not be acknowledged, got %v", reply)
	}
	if m.RemoteEcho() || !hasEcho(evs, false) {
		t.Fatal("the server's WONT ECHO turns remote echo off")
	}
	// a server-initiated WILL ECHO (no request outstanding) is still acknowledged
	if _, reply, _ = m.Feed([]byte{IAC, WILL, OptEcho}); !bytes.Equal(reply, []byte{IAC, DO, OptEcho}) {
		t.Fatalf("unrequested WILL ECHO must be answered DO, got %v", reply)
	}
}

func hasEcho(evs []Event, on bool) bool {
	for _, e := range evs {
		if e.Kind == EvRemoteEcho && e.Bool == on {
			return true
		}
	}
	return false
}
