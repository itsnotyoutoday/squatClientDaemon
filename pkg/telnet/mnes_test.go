package telnet

import (
	"bytes"
	"testing"

	"github.com/itsnotyoutoday/squatClientDaemon/pkg/proto"
)

func envSB(b ...byte) []byte { return Subneg(OptNewEnv, b) }

func vv(name, val string) []byte {
	b := append([]byte{envVar}, name...)
	if val != "" {
		b = append(append(b, envValue), val...)
	}
	return b
}

func TestMNES(t *testing.T) {
	m := New(Config{UTF8: true, Version: "1.2", Caps: proto.Caps{Truecolor: true}})
	_, r, _ := m.Feed([]byte{IAC, DO, OptNewEnv})
	if !bytes.Equal(r, []byte{IAC, WILL, OptNewEnv}) {
		t.Fatalf("DO: %q", r)
	}
	// MNES request: named variables, plus one we do not know
	ask := []byte{envSEND}
	for _, n := range []string{"CHARSET", "CLIENT_NAME", "CLIENT_VERSION", "MTTS", "TERMINAL_TYPE", "IPADDRESS"} {
		ask = append(append(ask, envVar), n...)
	}
	_, r, _ = m.Feed(envSB(ask...))
	want := []byte{envIS}
	for _, p := range [][]byte{vv("CHARSET", "UTF-8"), vv("CLIENT_NAME", "SquatClient"), vv("CLIENT_VERSION", "1.2"),
		vv("MTTS", "269"), vv("TERMINAL_TYPE", "XTERM-TRUECOLOR"), vv("IPADDRESS", "")} {
		want = append(want, p...)
	}
	if !bytes.Equal(r, envSB(want...)) {
		t.Fatalf("IS:\n got %q\nwant %q", r, envSB(want...))
	}
	// empty SEND: everything
	_, r, _ = m.Feed(envSB(envSEND))
	if !bytes.Contains(r, vv("OSC_HYPERLINKS", "1")) || !bytes.Contains(r, vv("CHARSET", "UTF-8")) {
		t.Fatalf("all: %q", r)
	}
	// a capability change is reported with INFO
	b := m.SetCaps(proto.Caps{})
	wantInfo := envSB(append(append([]byte{envINFO}, vv("MTTS", "13")...), vv("TERMINAL_TYPE", "XTERM-256COLOR")...)...)
	if !bytes.Equal(b, wantInfo) {
		t.Fatalf("INFO:\n got %q\nwant %q", b, wantInfo)
	}
	// latin1 world
	m = New(Config{})
	m.Feed([]byte{IAC, DO, OptNewEnv})
	_, r, _ = m.Feed(envSB(envSEND, envVar, 'C', 'H', 'A', 'R', 'S', 'E', 'T'))
	if !bytes.Equal(r, envSB(append([]byte{envIS}, vv("CHARSET", "ISO-8859-1")...)...)) {
		t.Fatalf("latin1: %q", r)
	}
}

// A latin1 world accepts UTF-8 when the game offers it through CHARSET, switches, and says so through MNES.
func TestLatin1WorldAcceptsOfferedUTF8(t *testing.T) {
	m := New(Config{}) // latin1
	m.Feed([]byte{IAC, DO, OptNewEnv})
	m.Feed([]byte{IAC, WILL, OptCharset})
	_, r, ev := m.Feed(append([]byte("caf\xe9 "), Subneg(OptCharset, []byte("\x01;UTF-8"))...))
	want := append(Subneg(OptCharset, []byte("\x02UTF-8")),
		envSB(append(append([]byte{envINFO}, vv("CHARSET", "UTF-8")...), vv("MTTS", "13")...)...)...)
	if !bytes.Equal(r, want) {
		t.Fatalf("reply:\n got %q\nwant %q", r, want)
	}
	if len(ev) != 1 || ev[0].Kind != EvCharset || ev[0].Offset != 5 {
		t.Fatalf("events %+v", ev)
	}
	if m.MTTS()&MTTSUTF8 == 0 {
		t.Fatal("MTTS has no UTF-8 bit")
	}
	// a game offering only Latin-1 is still refused (we never agreed to switch away from UTF-8 that way)
	_, r, _ = m.Feed(Subneg(OptCharset, []byte("\x01;ISO-8859-1")))
	if !bytes.Equal(r, Subneg(OptCharset, []byte{3})) {
		t.Fatalf("latin1 offer: %q", r)
	}
}

// A switch in the middle of the TTYPE cycle does not skip the terminal type.
func TestUTF8SwitchKeepsTTypeCycle(t *testing.T) {
	m := New(Config{Caps: proto.Caps{Truecolor: true}})
	m.Feed([]byte{IAC, DO, OptTType})
	ask := Subneg(OptTType, []byte{1})
	var got []string
	_, r, _ := m.Feed(ask)
	got = append(got, string(r[4:len(r)-2]))
	m.SetUTF8(true)
	for i := 0; i < 3; i++ {
		_, r, _ = m.Feed(ask)
		got = append(got, string(r[4:len(r)-2]))
	}
	want := []string{"TINYFUGUE", "XTERM-TRUECOLOR", "MTTS 269", "SQUATCLIENT"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("cycle %q, want %q", got, want)
		}
	}
	// after the cycle, a change rewinds to the MTTS answer
	m.SetUTF8(false)
	_, r, _ = m.Feed(ask)
	if string(r[4:len(r)-2]) != "MTTS 265" {
		t.Fatalf("after change: %q", r)
	}
}
