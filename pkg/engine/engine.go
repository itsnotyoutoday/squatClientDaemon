package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	cs "github.com/itsnotyoutoday/cmcp/sdks/go/session"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/itsnotyoutoday/squatClientDaemon/pkg/conn"
	"github.com/itsnotyoutoday/squatClientDaemon/pkg/lua"
	"github.com/itsnotyoutoday/squatClientDaemon/pkg/proto"
	"github.com/itsnotyoutoday/squatClientDaemon/pkg/tfengine"
)

// Errors.
var (
	ErrNoSession = errors.New("engine: no such session")
	ErrClosed    = errors.New("engine: closed")
	ErrNoWorld   = errors.New("engine: no such world")
)

// Login is the automation run on connect. Template placeholders: {name}
// (CharName), {password}, {world}. The password is obtained at connect time
// (Dial's argument or Options.PasswordFor) and is never stored by the engine.
type Login struct {
	Template string
	CharName string
	Delay    time.Duration // wait after the connection is established
}

// World is a connection target.
type World struct {
	ID        string
	Name      string
	Host      string
	Port      int
	TLS       bool
	TLSVerify string // "strict" (default) | "insecure"
	Encoding  string // "utf-8" (default) | "latin1"
	Login     *Login
	// GameType, when set ("pennmush", "cobramush", "tinymux", "tinymush", "rhostmush", "mush", "other"),
	// is used instead of detecting the game's server.
	GameType string
	// Via is "" or "direct" for a direct connection, or the id of a squatter
	// added with AddSquatter: the daemon then holds the game connection.
	Via string
	// Ref (tf-squatterd only) names a world record that TinyFugue already has; the
	// connection is opened from it (TinyFugue's autologin applies, the client login
	// template does not). Empty: Host and Port make a temporary TinyFugue world.
	Ref string
}

// SessionInfo is proto.SessionInfo plus the engine-side extras the UI needs.
type SessionInfo struct {
	proto.SessionInfo
	WorldID string `json:"worldId,omitempty"`
	Via     string `json:"via"` // "direct" or the squatter id
	// Link is only set for squatter sessions: "attached" (live), "detached"
	// (suspended or the squatter connection was closed on purpose) or
	// "unreachable" (the squatter connection was lost or never established).
	Link string `json:"link,omitempty"`
	// GameType is the kind of game ("" until detected); GameFamily is "mush" for the MU* family,
	// whose module is the Object Editor; GameTypeSource says how it was found.
	// Encoding and TLSVerify are the connection settings the session was opened with (so a quick
	// connect can be saved as a world).
	Encoding       string `json:"encoding,omitempty"`
	TLSVerify      string `json:"tlsVerify,omitempty"`
	GameType       string `json:"gameType,omitempty"`
	GameFamily     string `json:"gameFamily,omitempty"`
	GameTypeSource string `json:"gameTypeSource,omitempty"`
}

// Options configures an Engine. The zero value is usable.
type Options struct {
	// SquatterReconnectDelays is the backoff between automatic reconnect attempts to a lost
	// squatter connection (the last delay repeats; default 1s, 2s, 5s, 10s, 30s, 60s).
	SquatterReconnectDelays []time.Duration
	// ConfigDir holds startup.tf, plugins/ and logs/ (default ~/.squatclient).
	ConfigDir   string
	StartupFile string // default ConfigDir/startup.tf
	PluginsDir  string // default ConfigDir/plugins
	LogsDir     string // default ConfigDir/logs (targets of /log)
	// SessionLogDir, when set, keeps each session's scrollback on disk too
	// (one sub-directory per session). Empty = memory only.
	SessionLogDir string
	RingSize      int // in-memory lines per session (default 20000)

	Caps     proto.Caps // zero value = proto.DefaultCaps()
	Restrict tfengine.Restrict
	TF       tfengine.Options
	Lua      lua.Options
	// OnLuaVar, if set, is told when a Lua variable (squat.var) is set or deleted (value nil). It is called
	// while the Lua runtime holds its lock: hand the change on and return.
	OnLuaVar func(name string, value any)

	Clock       func() time.Time // default time.Now
	MaxQueue    int              // per-subscriber event cap (default 100000), see package doc
	DialTimeout time.Duration
	TLSConfig   *tls.Config // base TLS config for conn (tests: RootCAs)
	Version     string

	// Dialer opens a transport; default conn.Open. See Transport.
	Dialer func(ctx context.Context, cfg conn.Config) (Transport, error)

	// PasswordFor returns the password for a world id when a world with a
	// login template is dialled by name (/connect). Called at connect time.
	PasswordFor func(worldID string) string
	// Notify raises a desktop notification; default: a notice event.
	Notify func(title, body string)
	// World book persistence hooks (TF /addworld /unworld /saveworld).
	OnWorldAdd    func(World) error
	OnWorldRemove func(name string) error
	OnSaveWorlds  func() error

	Logger *slog.Logger
}

// Engine is the brain. Create with New, release with Close.
type Engine struct {
	opts Options

	layoutLua string // name of the Lua script of the layout in use (layoutlua.go)

	// noAutoReconnect turns off automatic reconnection of lost squatter connections (default: on).
	lastKey atomic.Int64 // unix nanos of the last typed line (idle())

	noAutoReconnect atomic.Bool

	extMu                sync.Mutex
	cmcpMu               sync.Mutex
	cmcpLogFn            func(string) // the client-diagnostics sink (SetCmcpLog)
	packHits, packMisses atomic.Int64 // pack-store lookups (PackStats)
	cmcpTrail            atomic.Bool  // the wire/action trail is written to it (SetCmcpTrail)
	cmcpRender           CmcpRender
	cmcpPacks            *PackStore
	cmcpCfg              func() cs.Config // nil: CMCP is off (see cmcp.go)
	worldDevHTTP         map[string]bool  // world name (lower case) -> the world is a local development game: plain http from its own loopback origin is allowed; guarded by cmcpMu
	worldCmcpProto       map[string]int   // world name (lower case) -> 1 or 2: the one CMCP version that world declares; guarded by cmcpMu
	extensions           []Extension      // protocol extensions offered to squatters (extension.go)
	// showGagged shows lines TinyFugue gagged (tf-squatterd sessions) instead of hiding them.
	showGagged atomic.Bool
	// console is the client's own screen (console.go); consoleOut > 0 routes what scripts print for "no world" to it even with a session in front.
	console    consoleLog
	consoleOut atomic.Int32
	// localEchoOff / worldLocalEcho: the persisted "show what I type" settings (the global one and per-world overrides, keyed by lower-case
	// world name: "on" or "off"); guarded by echoMu. A session starts with the world's value, else the global one. TinyFugue's %kecho
	// (/kecho, /set kecho) changes every open session and, once set, is what new sessions start with (kecho: 0 = never set, 1 = off, 2 = on).
	echoMu         sync.Mutex
	localEchoOff   bool
	worldLocalEcho map[string]string
	kecho          int8
	kechoSync      atomic.Bool // the engine itself is setting TF's kecho to follow the settings: not a user change
	log            *slog.Logger
	tf             *tfengine.Engine
	lua            *lua.Runtime
	bus            *bus

	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.RWMutex
	sessions map[string]*session
	order    []string
	fg       string
	nextID   int
	worlds   []World
	timers   map[*time.Timer]struct{}
	caps     proto.Caps
	closed   bool

	squatters map[string]*squatter
	suspended bool
}

// New creates an Engine. It performs no I/O; call LoadScripts to load the
// startup file and plugins.
func New(o Options) *Engine {
	if o.ConfigDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			o.ConfigDir = filepath.Join(h, ".squatclient")
		}
	}
	if o.StartupFile == "" {
		o.StartupFile = filepath.Join(o.ConfigDir, "startup.tf")
	}
	if o.PluginsDir == "" {
		o.PluginsDir = filepath.Join(o.ConfigDir, "plugins")
	}
	if o.LogsDir == "" {
		o.LogsDir = filepath.Join(o.ConfigDir, "logs")
	}
	if o.RingSize <= 0 {
		o.RingSize = 20000
	}
	if o.Caps == (proto.Caps{}) {
		o.Caps = proto.DefaultCaps()
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.MaxQueue <= 0 {
		o.MaxQueue = 100000
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	e := &Engine{
		opts: o, log: o.Logger, bus: newBus(o.MaxQueue),
		sessions: map[string]*session{}, timers: map[*time.Timer]struct{}{}, caps: o.Caps,
		squatters: map[string]*squatter{},
	}
	e.ctx, e.cancel = context.WithCancel(context.Background())
	topts := o.TF
	topts.Restrict = o.Restrict
	if topts.Version == "" {
		topts.Version = o.Version
	}
	if topts.LogsDir == "" {
		topts.LogsDir = o.LogsDir
	}
	if topts.LibDirs == nil && o.ConfigDir != "" {
		topts.LibDirs = []string{o.ConfigDir}
	}
	// the console starts with a banner; the interpreter then loads the library as it is created, and its lines follow
	e.consoleSystem(bannerLine(o.Version))
	e.consoleSystem("Welcome! Use the Worlds button or type /connect <world> to get started, and /help for help.")
	e.consoleSystem("Source code, releases and bug reports: https://github.com/itsnotyoutoday/squatclient")
	e.tf = tfengine.New(&tfHost{e}, topts)
	e.syncKEchoVar(!e.localEchoOff)
	if o.OnLuaVar != nil {
		o.Lua.OnVar = o.OnLuaVar
	}
	e.lua = lua.New(&luaHost{e}, o.Lua)
	return e
}

func bannerLine(version string) string {
	if version == "" {
		return "SquatClient: a graphical MU* client with TinyFugue-compatible scripting."
	}
	return "SquatClient " + version + ": a graphical MU* client with TinyFugue-compatible scripting."
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// Subscribe returns the event channel and a cancel func. Call cancel when
// done (it is idempotent). The channel is closed after cancel, after Close,
// or when the subscriber fell Options.MaxQueue events behind.
func (e *Engine) Subscribe() (<-chan Event, func()) { return e.bus.subscribe() }

// Close ends every session, stops timers and closes the event channels.
func (e *Engine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	ss := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		ss = append(ss, s)
	}
	for t := range e.timers {
		t.Stop()
	}
	e.timers = map[*time.Timer]struct{}{}
	sqs := make([]*squatter, 0, len(e.squatters))
	for _, q := range e.squatters {
		sqs = append(sqs, q)
	}
	e.mu.Unlock()
	e.cancel()
	// squatter connections are only closed (detached): the daemon keeps the
	// sessions running; shutdown() below is a no-op for them.
	for _, q := range sqs {
		q.shutdown()
	}
	for _, s := range ss {
		s.shutdown()
		s.closeStore()
	}
	e.tf.Close()
	e.lua.Close()
	e.bus.shutdown()
}

func (e *Engine) now() time.Time { return e.opts.Clock() }

// schedule runs fn after d unless the engine is closed first.
func (e *Engine) schedule(d time.Duration, fn func()) (cancel func()) {
	var t *time.Timer
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return func() {}
	}
	t = time.AfterFunc(d, func() {
		e.mu.Lock()
		delete(e.timers, t)
		closed := e.closed
		e.mu.Unlock()
		if !closed {
			fn()
		}
	})
	e.timers[t] = struct{}{}
	e.mu.Unlock()
	return func() {
		t.Stop()
		e.mu.Lock()
		delete(e.timers, t)
		e.mu.Unlock()
	}
}

// ---- worlds ------------------------------------------------------------

// SetWorlds replaces the world book used by /connect and friends.
func (e *Engine) SetWorlds(ws []World) {
	e.mu.Lock()
	e.worlds = append([]World(nil), ws...)
	e.mu.Unlock()
}

// Worlds returns a copy of the world book.
func (e *Engine) Worlds() []World {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return append([]World(nil), e.worlds...)
}

func (e *Engine) findWorld(name string) (World, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, w := range e.worlds {
		if w.ID == name || strings.EqualFold(w.Name, name) {
			return w, true
		}
	}
	return World{}, false
}

// ---- sessions ----------------------------------------------------------

// Sessions lists all sessions in creation order.
func (e *Engine) Sessions() []SessionInfo {
	e.mu.RLock()
	ss := make([]*session, 0, len(e.order))
	for _, id := range e.order {
		ss = append(ss, e.sessions[id])
	}
	e.mu.RUnlock()
	out := make([]SessionInfo, len(ss))
	for i, s := range ss {
		out[i] = s.snapshot()
	}
	return out
}

// Session returns one session's info.
func (e *Engine) Session(id string) (SessionInfo, error) {
	s := e.get(id)
	if s == nil {
		return SessionInfo{}, ErrNoSession
	}
	return s.snapshot(), nil
}

func (e *Engine) get(id string) *session {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.sessions[id]
}

// resolve maps "" (foreground), a session id, or a script-visible world name
// to a session. For names, a live session is preferred.
func (e *Engine) resolve(w string) *session {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if w == "" {
		return e.sessions[e.fg]
	}
	if s := e.sessions[w]; s != nil {
		return s
	}
	var best *session
	for _, id := range e.order {
		s := e.sessions[id]
		if s.tfName == w || strings.EqualFold(s.world.Name, w) {
			if best == nil || (best.isEnded() && !s.isEnded()) {
				best = s
			}
		}
	}
	return best
}

// Foreground returns the foreground session id ("" if none).
func (e *Engine) Foreground() string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.fg
}

// SetForeground selects the foreground session.
func (e *Engine) SetForeground(id string) error {
	e.mu.Lock()
	if e.sessions[id] == nil {
		e.mu.Unlock()
		return ErrNoSession
	}
	changed := e.fg != id
	e.fg = id
	e.mu.Unlock()
	if changed {
		e.bus.publish(Event{Kind: EvForeground, Session: id})
	}
	return nil
}

// Dial opens a session to w. password is used for the world's login template
// and is not retained after the login line has been sent. The first session
// becomes the foreground session. Dial returns at once; connection progress
// arrives as session events (state connecting -> connected | ended).
func (e *Engine) Dial(w World, password string) (SessionInfo, error) {
	if w.Name == "" {
		w.Name = fmt.Sprintf("%s:%d", w.Host, w.Port)
	}
	if w.Via != "" && w.Via != "direct" {
		return e.dialVia(w, password)
	}
	cfg := conn.Config{
		World: proto.World{Name: w.Name, Host: w.Host, Port: w.Port, TLS: w.TLS,
			TLSVerify: orDefault(w.TLSVerify, "strict"), Encoding: orDefault(w.Encoding, "utf-8")},
		Caps: e.getCaps(), Version: e.opts.Version, DialTimeout: e.opts.DialTimeout, TLSConfig: e.opts.TLSConfig,
		NoCobra: !e.cmcpOn(), CobraGate: e.cmcpGate(w.Name),
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return SessionInfo{}, ErrClosed
	}
	e.nextID++
	id := fmt.Sprintf("s%d", e.nextID)
	tfName := e.uniqueName(w.Name)
	e.mu.Unlock()
	e.tf.SessionOpened(tfName, w.Host, w.Port, w.TLS)

	s, err := newSession(e, id, tfName, w, cfg, loginLine(w, password))
	if err != nil {
		return SessionInfo{}, err
	}
	e.mu.Lock()
	e.sessions[id] = s
	e.order = append(e.order, id)
	first := e.fg == ""
	if first {
		e.fg = id
	}
	e.mu.Unlock()
	if first {
		e.bus.publish(Event{Kind: EvForeground, Session: id})
	}
	if err := s.start(); err != nil {
		e.remove(s)
		return SessionInfo{}, err
	}
	return s.snapshot(), nil
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// uniqueName returns a script-visible name not used by any session. e.mu held.
func (e *Engine) uniqueName(base string) string {
	name := base
	for n := 2; ; n++ {
		taken := false
		for _, s := range e.sessions {
			if s.tfName == name {
				taken = true
				break
			}
		}
		if !taken {
			return name
		}
		name = fmt.Sprintf("%s#%d", base, n)
	}
}

func loginLine(w World, password string) string {
	if w.Login == nil || w.Login.Template == "" {
		return ""
	}
	t := w.Login.Template
	// A login that needs a character name or a password nobody has set must not be sent at all: the
	// game would get "connect  " and answer with an error. The user then logs in by hand.
	if strings.Contains(t, "{name}") && strings.TrimSpace(w.Login.CharName) == "" {
		return ""
	}
	if strings.Contains(t, "{password}") && password == "" {
		return ""
	}
	return strings.NewReplacer("{name}", w.Login.CharName, "{password}", password, "{world}", w.Name).Replace(t)
}

// Disconnect closes the session's connection (it ends with client_quit and
// stays listed until Dismiss).
func (e *Engine) Disconnect(id string) error {
	s := e.get(id)
	if s == nil {
		return ErrNoSession
	}
	s.tr.Close()
	return nil
}

// Dismiss disconnects if needed and removes the session and its scrollback.
func (e *Engine) Dismiss(id string) error {
	s := e.get(id)
	if s == nil {
		return ErrNoSession
	}
	if s.remote != nil {
		return e.dismissRemote(s)
	}
	s.shutdown()
	e.remove(s)
	return nil
}

func (e *Engine) remove(s *session) {
	e.mu.Lock()
	delete(e.sessions, s.id)
	for i, id := range e.order {
		if id == s.id {
			e.order = append(e.order[:i], e.order[i+1:]...)
			break
		}
	}
	wasFg := e.fg == s.id
	if wasFg {
		e.fg = ""
		if n := len(e.order); n > 0 {
			e.fg = e.order[n-1]
		}
	}
	nfg := e.fg
	e.mu.Unlock()
	s.closeStore()
	e.bus.publish(Event{Kind: EvSessionRemoved, Session: s.id})
	if wasFg && nfg != "" {
		e.bus.publish(Event{Kind: EvForeground, Session: nfg})
	}
}

// Resize informs the game (NAWS) of the output size.
func (e *Engine) Resize(id string, cols, rows int) error {
	s := e.get(id)
	if s == nil {
		return ErrNoSession
	}
	s.setSize(cols, rows)
	return nil
}

// SetCaps changes the advertised capabilities for new sessions and, at the
// next TTYPE exchange, existing ones.
func (e *Engine) SetCaps(c proto.Caps) {
	e.mu.Lock()
	e.caps = c
	ss := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		ss = append(ss, s)
	}
	sqs := make([]*squatter, 0, len(e.squatters))
	for _, q := range e.squatters {
		sqs = append(sqs, q)
	}
	e.mu.Unlock()
	for _, s := range ss {
		if s.remote == nil {
			s.tr.SetCaps(c)
		}
	}
	for _, q := range sqs {
		q.setCaps(c)
	}
}

func (e *Engine) getCaps() proto.Caps {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.caps
}

// notice shows a client-side message: as a stored system line when it belongs
// to a session, otherwise as a notice event.
func (e *Engine) notice(session, level, text string) {
	if s := e.get(session); s != nil {
		s.systemLine(text)
		return
	}
	e.bus.publish(Event{Kind: EvNotice, Level: level, Text: text})
}

// SetLocalEchoDefault sets the global local-echo setting for sessions that have not been told otherwise (on by default) and applies it to the
// open sessions that follow the settings.
func (e *Engine) SetLocalEchoDefault(on bool) {
	e.echoMu.Lock()
	e.localEchoOff = !on
	set := e.kecho != 0
	e.echoMu.Unlock()
	e.applyLocalEchoSettings()
	if !set {
		e.syncKEchoVar(on)
	}
}

// syncKEchoVar makes TF's %kecho show the global setting (until a script or the user sets it), so that /kecho and
// /set kecho start from what the window shows and always register as a change.
func (e *Engine) syncKEchoVar(on bool) {
	if e.tf == nil {
		return
	}
	v := "off"
	if on {
		v = "on"
	}
	e.kechoSync.Store(true)
	defer e.kechoSync.Store(false)
	e.tf.SetVar("kecho", v)
}

// SetWorldLocalEcho sets the per-world local-echo overrides: world name -> "on" or "off" (a world not in the map follows the global setting).
func (e *Engine) SetWorldLocalEcho(m map[string]string) {
	c := make(map[string]string, len(m))
	for k, v := range m {
		if v == "on" || v == "off" {
			c[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	e.echoMu.Lock()
	e.worldLocalEcho = c
	e.echoMu.Unlock()
	e.applyLocalEchoSettings()
}

// effectiveLocalEcho is the setting a session of the named world starts with: %kecho once a script or the user set it, else the
// world's own setting, else the global one.
func (e *Engine) effectiveLocalEcho(world string) bool {
	e.echoMu.Lock()
	defer e.echoMu.Unlock()
	if e.kecho != 0 {
		return e.kecho == 2
	}
	switch e.worldLocalEcho[strings.ToLower(strings.TrimSpace(world))] {
	case "on":
		return true
	case "off":
		return false
	}
	return !e.localEchoOff
}

// applyLocalEchoSettings re-applies the settings to the open sessions, except those where %kecho was set (that stays until the session ends).
func (e *Engine) applyLocalEchoSettings() {
	e.mu.RLock()
	ss := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		ss = append(ss, s)
	}
	e.mu.RUnlock()
	for _, s := range ss {
		s.mu.Lock()
		if !s.localEchoManual {
			s.localEcho = e.effectiveLocalEcho(s.world.Name)
		}
		s.mu.Unlock()
	}
}
