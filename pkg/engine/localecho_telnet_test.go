package engine_test

import (
	"testing"

	"github.com/itsnotyoutoday/squatClientDaemon/pkg/telnet"
	"github.com/itsnotyoutoday/squatClientDaemon/pkg/testutil/fakemush"
)

// /localecho is TinyFugue's TELNET ECHO negotiation: off asks the server to echo (IAC DO ECHO), on asks it to stop (IAC DONT
// ECHO). It does not decide whether typed text is shown (that is %kecho).
func TestLocalEchoNegotiatesTelnetEcho(t *testing.T) {
	e, r := newEngine(t)
	e.SetLocalEchoDefault(true)
	srv := fakemush.New(t, fakemush.WithGreeting("Welcome\r\n"))
	id := dialNamed(t, e, r, srv, "Alpha")
	if err := e.SetForeground(id); err != nil {
		t.Fatal(err)
	}
	if err := e.Input(id, "/localecho off"); err != nil {
		t.Fatal(err)
	}
	srv.WaitNeg(telnet.DO, telnet.OptEcho)
	srv.Will(telnet.OptEcho)
	srv.Eventually(func() bool { si, err := e.Session(id); return err == nil && si.RemoteEcho }, "the server's WILL ECHO sets remote echo")
	if err := e.Input(id, "/localecho on"); err != nil {
		t.Fatal(err)
	}
	srv.WaitNeg(telnet.DONT, telnet.OptEcho)
	srv.Wont(telnet.OptEcho)
	srv.Eventually(func() bool { si, err := e.Session(id); return err == nil && !si.RemoteEcho }, "the server's WONT ECHO clears remote echo")
	typeAndSettle(t, e, srv, id, "still shown")
	if n := typedEchoes(e, id, "still shown"); n != 1 {
		t.Fatalf("/localecho must not change whether typed text is shown: %d echoes", n)
	}
}
