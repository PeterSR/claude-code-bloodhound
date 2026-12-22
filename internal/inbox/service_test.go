//go:build !windows

package inbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"
	"github.com/PeterSR/claude-code-socket-transport/shim"

	"github.com/PeterSR/claude-code-bloodhound/internal/account"
	"github.com/PeterSR/claude-code-bloodhound/internal/announce"
	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
	"github.com/PeterSR/claude-code-bloodhound/internal/usage"
)

// The test binary is also the agent process the service starts.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == listenerCommand {
		fmt.Fprintln(os.Stderr, listen(os.Args[2], os.Args[3]))
		os.Exit(1)
	}
	if handled, err := RunShim(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// machine is a home of its own with some accounts, so that nothing here can be
// seen by a session that is really running.
type machine struct {
	t    *testing.T
	home string
	s    *store.Store
	log  *lockedBuffer
	svc  *Service
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newMachine(t *testing.T, accounts ...string) *machine {
	t.Helper()
	// Short, because a socket path must stay under about 104 bytes.
	home, err := os.MkdirTemp("", "bhi")
	if err != nil {
		t.Fatal(err)
	}
	if home, err = filepath.EvalSymlinks(home); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	for _, k := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"} {
		dir := filepath.Join(home, strings.ToLower(k[4:]))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, dir)
	}
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN"} {
		t.Setenv(k, "")
	}
	m := &machine{t: t, home: home, log: &lockedBuffer{}}
	cfg := config.Default()
	cfg.ClaudeBinary, cfg.UsageSource = "/bin/false", "pty"
	for _, a := range accounts {
		cfg.ClaudeDirs = append(cfg.ClaudeDirs, m.dir(a))
	}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if m.s, err = store.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.s.Close() })
	for _, a := range accounts {
		m.login(a, a)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m.svc = &Service{Store: m.s, Log: m.log, exe: exe}
	t.Cleanup(m.svc.Close)
	return m
}

func (m *machine) dir(name string) string { return filepath.Join(m.home, ".claude-"+name) }

func (m *machine) login(dir, who string) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Join(m.dir(dir), "sessions"), 0o700); err != nil {
		m.t.Fatal(err)
	}
	state := fmt.Sprintf(`{"oauthAccount":{"accountUuid":"acc-%s","organizationUuid":"org","emailAddress":"%s@example.com"}}`, who, who)
	if err := os.WriteFile(filepath.Join(m.dir(dir), ".claude.json"), []byte(state), 0o600); err != nil {
		m.t.Fatal(err)
	}
	if _, _, err := account.Observe(context.Background(), m.s, m.dir(dir), time.Now()); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) accountID(dir string) int64 {
	m.t.Helper()
	a, _, err := account.Current(context.Background(), m.s, m.dir(dir))
	if err != nil {
		m.t.Fatal(err)
	}
	return a.ID
}

// reading records what a poll of the account signed in to dir said.
func (m *machine) reading(dir string, at time.Time, pct int, reset time.Time) {
	m.t.Helper()
	week, weekReset := 30, at.Add(72*time.Hour)
	if _, err := m.s.RecordUsage(context.Background(), m.accountID(dir), usage.Result{
		OK: true, Source: usage.SourceAPI, FetchedAt: at, SessionPct: &pct, SessionResetAt: &reset,
		WeekPct: &week, WeekResetAt: &weekReset,
	}, nil); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) tick(accounts ...string) {
	dirs := make([]string, len(accounts))
	for i, a := range accounts {
		dirs[i] = m.dir(a)
	}
	m.svc.Tick(dirs)
}

// client is a session as Claude Code runs one: a process of its own, an entry
// in the registry of its account, and a socket it reads messages from.
type client struct {
	m        *machine
	id, dir  string
	pid      int
	proc     *exec.Cmd
	socket   string
	file     string
	received chan string
}

func (m *machine) session(dir, id string) *client {
	m.t.Helper()
	proc := exec.Command("sleep", "300")
	if err := proc.Start(); err != nil {
		m.t.Fatal(err)
	}
	c := &client{m: m, id: id, dir: dir, pid: proc.Process.Pid, proc: proc, received: make(chan string, 50)}
	m.t.Cleanup(c.kill)
	c.socket = filepath.Join(m.home, strconv.Itoa(c.pid)+".sock")
	ln, err := net.Listen("unix", c.socket)
	if err != nil {
		m.t.Fatal(err)
	}
	m.t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(conn)
			for sc.Scan() {
				var f struct {
					Type      string `json:"type"`
					SessionID string `json:"session_id"`
					Message   struct{ Content string }
				}
				if json.Unmarshal(sc.Bytes(), &f) == nil && f.Type == "user" && f.SessionID == c.id {
					c.received <- ccsock.ParseEnvelope(f.Message.Content).Body
				}
			}
			conn.Close()
		}
	}()
	c.register(dir, time.Now())
	return c
}

func (c *client) kill() { _ = c.proc.Process.Kill(); _ = c.proc.Wait() }

// register writes the entry into the registry of an account.
func (c *client) register(dir string, updated time.Time) {
	c.m.t.Helper()
	tok, err := ccsock.ProcessStartToken(c.pid)
	if err != nil {
		c.m.t.Fatal(err)
	}
	c.file = filepath.Join(c.m.dir(dir), "sessions", strconv.Itoa(c.pid)+".json")
	c.m.entry(c.file, map[string]any{"pid": c.pid, "sessionId": c.id, "messagingSocketPath": c.socket, "procStart": tok,
		"cwd": "/home/dev/myapp", "name": "worker", "kind": "interactive", "updatedAt": updated.UnixMilli()})
}

func (m *machine) entry(file string, rec map[string]any) {
	m.t.Helper()
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// agent finds bloodhound the way the session would: in its own account's list.
func (c *client) agent() (ccsock.Session, bool) {
	list, _ := ccsock.ListSessionsIn([]ccsock.Account{{ConfigDir: c.m.dir(c.dir)}})
	for _, s := range list {
		if s.Name == AgentName && s.Reachable(time.Second) {
			return s, true
		}
	}
	return ccsock.Session{}, false
}

func (c *client) send(text string) {
	c.m.t.Helper()
	var to ccsock.Session
	eventually(c.m.t, "bloodhound to be listed", func() bool {
		s, ok := c.agent()
		to = s
		return ok
	})
	client := ccsock.Client{Accounts: []ccsock.Account{{ConfigDir: c.m.dir(c.dir)}}}
	if _, err := client.Send(context.Background(), to, ccsock.Message{Text: text, From: ccsock.Address(c.socket), FromName: "worker"}); err != nil {
		c.m.t.Fatal(err)
	}
}

func (c *client) next() string {
	c.m.t.Helper()
	select {
	case s := <-c.received:
		return s
	case <-time.After(10 * time.Second):
		c.m.t.Fatalf("no answer; log:\n%s", c.m.log)
		return ""
	}
}

func (c *client) ask(text string) string {
	c.m.t.Helper()
	c.send(text)
	return c.next()
}

// silent sends something else afterwards, whose answer has to come first.
func (c *client) nothingWaiting() {
	c.m.t.Helper()
	if got := c.ask("list"); !strings.Contains(got, "Waiting for this session") && !strings.Contains(got, "Nothing is waiting") {
		c.m.t.Errorf("an answer that should not have come: %s", got)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func has(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("no %q in:\n%s", w, got)
		}
	}
}

// From the request to the wakeup, over real sockets, with an account each.
func TestSessionsOfTwoAccountsAskAndAreWoken(t *testing.T) {
	m := newMachine(t, "work", "private")
	now := time.Now()
	workReset, privateReset := now.Add(time.Hour), now.Add(3*time.Hour)
	m.reading("work", now, 42, workReset)
	m.reading("private", now, 97, privateReset)
	m.tick("work", "private")
	a, b := m.session("work", "session-abc12345"), m.session("private", "session-def67890")

	has(t, a.ask("wake me on reset: continue with the migration"),
		"Noted", "5h window of work@example.com", "at 42% now", workReset.Format("15:04 MST"),
		`"continue with the migration"`, "No answer is needed")
	has(t, b.ask("wake me on reset"), "5h window of private@example.com", "at 97% now", privateReset.Format("15:04 MST"))
	has(t, a.ask("left"), "58% of the 5h window", "70% of the week window")

	// Each sees and cancels only its own, also by number.
	theirs, _ := m.s.PendingWakeupsFor(context.Background(), b.id)
	if len(theirs) != 1 {
		t.Fatalf("pending = %+v", theirs)
	}
	if got := a.ask("list"); !strings.Contains(got, ": 1.") || strings.Contains(got, "private") {
		t.Errorf("list:\n%s", got)
	}
	has(t, a.ask(fmt.Sprintf("cancel %d", theirs[0].ID)), "Nothing was cancelled")
	has(t, a.ask("cancel week"), "Nothing was cancelled")

	st, err := announce.Run(context.Background(), m.s, announce.Options{Now: workReset.Add(time.Minute)})
	if err != nil || st.Resumed != 1 {
		t.Fatalf("resumed %d, %v, %v", st.Resumed, st.Errors, err)
	}
	has(t, a.next(), "5h window of work@example.com should have reopened", `quoted: "continue with the migration"`)
	select {
	case got := <-b.received:
		t.Errorf("the other account's session was woken: %s", got)
	default:
	}
	has(t, b.ask("cancel"), "Cancelled: 1")
	has(t, b.ask("list"), "Nothing is waiting")
}

func TestWhatIsNotUnderstoodChangesNothing(t *testing.T) {
	m := newMachine(t, "work")
	m.reading("work", time.Now(), 42, time.Now().Add(time.Hour))
	m.tick("work")
	c := m.session("work", "session-abc12345")
	got := c.ask("do not wake me on reset")
	has(t, strings.SplitN(got, "\n", 2)[0], "Not understood", "nothing was changed", `"wake me on reset"`)
	has(t, c.ask("help"), "wake me on reset")
	if p, _ := m.s.PendingWakeups(context.Background()); len(p) != 0 {
		t.Errorf("pending = %+v", p)
	}
}

// Two agents that are polite to each other must run out of things to say.
func TestNoReplyLoops(t *testing.T) {
	m := newMachine(t, "work")
	m.tick("work")
	c := m.session("work", "session-abc12345")
	c.send("Thanks!")
	c.send("[Cross-session delivery notice] your message was held")
	c.nothingWaiting()
	for range maxUnknown {
		has(t, c.ask("You are welcome, happy to help you"), "Not understood")
	}
	for range 5 {
		c.send("You are welcome, happy to help you")
	}
	// A request is still answered, and is the next thing that arrives.
	c.nothingWaiting()

	// Receipts for our own answers.
	to, _ := c.agent()
	conn, err := net.Dial("unix", to.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, `{"type":"control","action":"peer_message_status","status":"held","orig_msg_id":"x","from":%q}`+"\n", ccsock.Address(c.socket))
	conn.Close()
	c.nothingWaiting()
}

func TestAFloodIsToldOnceAndThenIgnored(t *testing.T) {
	m := newMachine(t, "work")
	m.tick("work")
	c, other := m.session("work", "session-abc12345"), m.session("work", "session-def67890")
	for range maxAnswers {
		c.ask("list")
	}
	has(t, c.ask("cancel"), "Too many messages")
	for range 10 {
		c.send("list")
	}
	other.nothingWaiting()
	select {
	case got := <-c.received:
		t.Errorf("answered after the limit: %s", got)
	default:
	}
}

func TestIdentify(t *testing.T) {
	m := newMachine(t, "work", "private")
	c := m.session("work", "session-abc12345")
	is := func(what, socket string, want error, dir string) {
		t.Helper()
		s, err := Identify(socket)
		if err != want {
			t.Errorf("%s: %v, want %v", what, err, want)
		} else if err == nil && (s.SessionID != c.id || s.Account.ConfigDir != m.dir(dir)) {
			t.Errorf("%s: %s in %s, want it in %s", what, s.SessionID, s.Account.ConfigDir, dir)
		}
	}
	is("one entry", c.socket, nil, "work")
	is("no socket", "", ErrUnknownSender, "")
	is("another socket", c.socket+"x", ErrUnknownSender, "")

	// The process wrote its entry in another account since, as it does when
	// ~/.claude is switched under it: the newer one says where it is.
	c.register("private", time.Now().Add(time.Minute))
	is("moved to another account", c.socket, nil, "private")

	// Another live process that claims the same socket.
	d := m.session("work", "session-def67890")
	d.socket = c.socket
	d.register("work", time.Now())
	is("two sessions", c.socket, ErrAmbiguousSender, "")
	// The same, left by a process that is gone.
	d.kill()
	is("one of them is dead", c.socket, nil, "private")

	// An entry of an earlier process under a pid that is in use again.
	e := m.session("work", "session-0ld")
	m.entry(e.file, map[string]any{"pid": e.pid, "sessionId": e.id, "messagingSocketPath": e.socket, "procStart": "1"})
	is("recycled pid", e.socket, ErrUnknownSender, "")

	f := m.session("work", "session-5h1m")
	m.entry(f.file, map[string]any{"pid": f.pid, "sessionId": f.id, "messagingSocketPath": f.socket, "name": "other-bot", shim.Marker: true})
	is("another tool", f.socket, ErrNotASession, "")
}

// Who the config dir is signed in to now decides, not the newest turn, which
// lags behind a session that was moved.
func TestTheAccountIsTheOneTheSessionRunsOnNow(t *testing.T) {
	m := newMachine(t, "work", "private")
	now := time.Now()
	workReset, privateReset := now.Add(time.Hour), now.Add(3*time.Hour)
	m.reading("work", now, 42, workReset)
	m.reading("private", now, 10, privateReset)
	c := m.session("private", "session-abc12345")
	if _, err := m.s.DB.Exec(`INSERT INTO turns (session_uuid, turn_idx, ts, ts_unix_ms, model, input_tokens, output_tokens, cache_read,
			cache_create_5m, cache_create_1h, gap_s, classification, project, source_path_hash, account_id)
		VALUES (?, 0, '', ?, 'm', 1, 1, 0, 0, 0, 0, 'normal', 'p', 'h', ?)`, c.id, now.UnixMilli(), m.accountID("work")); err != nil {
		t.Fatal(err)
	}
	ask := func(want string, reset time.Time, waiting int) {
		t.Helper()
		sess, err := Identify(c.socket)
		if err != nil {
			t.Fatal(err)
		}
		reply, ok := Desk{Store: m.s}.Answer(context.Background(), sess, "wake me on reset")
		if !ok {
			t.Fatal(reply)
		}
		has(t, reply, want, reset.Format("15:04 MST"))
		// One for each account it asked on, the soonest first.
		if p, _ := m.s.PendingWakeupsFor(context.Background(), c.id); len(p) != waiting || p[0].DueMS/1000 != reset.Unix() {
			t.Errorf("pending = %+v, want %d", p, waiting)
		}
	}
	ask("private@example.com", privateReset, 1)

	// ~/.claude led to private when the session started and leads to work now.
	// Its entry is still in private, and so is its login.
	def := filepath.Join(m.home, ".claude")
	link := func(to string) {
		os.Remove(def)
		os.Remove(def + ".json")
		if err := os.Symlink(m.dir(to), def); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(m.dir(to), ".claude.json"), def+".json"); err != nil {
			t.Fatal(err)
		}
	}
	link("private")
	cfg, _ := config.Load()
	cfg.ClaudeDirs = []string{def, m.dir("work"), m.dir("private")}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	ask("private@example.com", privateReset, 1)
	link("work")
	ask("private@example.com", privateReset, 1)

	// Somebody signed in to another account in that dir, and nothing has
	// ingested or polled since.
	state, _ := os.ReadFile(filepath.Join(m.dir("work"), ".claude.json"))
	if err := os.WriteFile(filepath.Join(m.dir("private"), ".claude.json"), state, 0o600); err != nil {
		t.Fatal(err)
	}
	ask("work@example.com", workReset, 2)
}

func TestTheAgentIsShownWhereItShouldBe(t *testing.T) {
	m := newMachine(t, "work", "private")
	a, b := m.session("work", "session-abc12345"), m.session("private", "session-def67890")
	shown := func(c *client) bool { _, ok := c.agent(); return ok }

	m.tick("work")
	eventually(t, "it to be shown to work", func() bool { return shown(a) })
	if shown(b) {
		t.Error("shown to an account that is not watched")
	}
	// An account was added, then the setting was turned off, then on again.
	m.tick("work", "private")
	eventually(t, "it to be shown to both", func() bool { return shown(a) && shown(b) })
	before, _ := a.agent()
	m.tick("private", "work") // only the order changed
	if after, _ := a.agent(); after.PID != before.PID {
		t.Error("restarted because of the order of the accounts")
	}
	m.tick()
	if shown(a) || shown(b) {
		t.Error("still shown after it was turned off")
	}
	m.tick("work", "private")
	eventually(t, "it to be back", func() bool { return shown(a) && shown(b) })

	// Killed hard, it leaves its entries behind. The next daemon removes them.
	left, _ := a.agent()
	if err := syscall.Kill(left.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pool to notice", func() bool { return m.svc.pool.Len() == 0 })
	if _, err := os.Stat(left.File); err != nil {
		t.Fatalf("nothing was left behind, so this tests nothing: %v", err)
	}
	m.svc.Close()
	m.tick("work", "private")
	eventually(t, "it to be back", func() bool { return shown(a) && shown(b) })
	if _, err := os.Stat(left.File); err == nil {
		t.Error("the entry of the killed process is still there")
	}
}

// A daemon that is stopping answers what it has already received.
func TestAMessageDuringShutdownIsAnsweredOrRefused(t *testing.T) {
	m := newMachine(t, "work")
	m.tick("work")
	c := m.session("work", "session-abc12345")
	c.nothingWaiting()
	for range 5 {
		c.send("list")
	}
	m.svc.Close()
	for range 5 {
		has(t, c.next(), "Nothing is waiting")
	}
	if _, ok := c.agent(); ok {
		t.Error("still listed after closing")
	}
	files, _ := filepath.Glob(filepath.Join(m.dir("work"), "sessions", "*.json"))
	if len(files) != 1 {
		t.Errorf("entries left: %v", files)
	}
}

// A program that is not there, or will not run as the agent, costs the inbox
// and nothing else.
func TestABrokenAgentDoesNotStopTheDaemon(t *testing.T) {
	for _, exe := range []string{"/nonexistent/bloodhound", "/bin/false"} {
		m := newMachine(t, "work")
		m.svc.exe = exe
		for range 3 {
			m.tick("work")
		}
		eventually(t, "a line in the log", func() bool { return strings.Contains(m.log.String(), "shim failed") })
		for range 20 {
			m.tick("work")
			time.Sleep(50 * time.Millisecond)
		}
		if n := strings.Count(m.log.String(), "shim failed"); n > 2 {
			t.Errorf("logged %d times:\n%s", n, m.log)
		}
		m.svc.Close()
	}
}

// ~/.claude can lead to an account, and be switched while the daemon runs. The
// account keeps its entry, whatever path it was given by.
func TestAnAccountGivenThroughALinkIsTheSameAccount(t *testing.T) {
	m := newMachine(t, "work")
	c := m.session("work", "session-abc12345")
	link := m.dir("link")
	if err := os.Symlink(m.dir("work"), link); err != nil {
		t.Fatal(err)
	}
	m.tick("link")
	var before ccsock.Session
	eventually(t, "it to be shown", func() bool { s, ok := c.agent(); before = s; return ok })
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	m.tick("work")
	if after, ok := c.agent(); !ok || after.PID != before.PID {
		t.Errorf("pid %d, was %d", after.PID, before.PID)
	}
}

// Claude Code writes its entry anew now and then, and it is not there for a
// moment.
func TestASenderWhoseEntryIsBeingRewritten(t *testing.T) {
	m := newMachine(t, "work")
	m.tick("work")
	c := m.session("work", "session-abc12345")
	eventually(t, "it to be shown", func() bool { _, ok := c.agent(); return ok })
	if err := os.Remove(c.file); err != nil {
		t.Fatal(err)
	}
	c.send("list")
	time.Sleep(100 * time.Millisecond)
	c.register("work", time.Now())
	has(t, c.next(), "Nothing is waiting")
}

func TestInventedSendersShareOneLimit(t *testing.T) {
	m := newMachine(t, "work")
	m.tick("work")
	c := m.session("work", "session-abc12345")
	huge := "list " + strings.Repeat("x", 1<<20)
	for i := range 1200 {
		m.svc.onMessage(shim.Inbound{Body: huge, FromSocket: filepath.Join(m.home, strconv.Itoa(i)+".sock")})
	}
	m.svc.limits.mu.Lock()
	senders := len(m.svc.limits.senders)
	m.svc.limits.mu.Unlock()
	if senders != 1 {
		t.Errorf("%d senders are counted", senders)
	}
	c.nothingWaiting()
	m.svc.lanes.running.Wait()
	if n := strings.Count(m.log.String(), "ignored a message"); n > maxAnswers {
		t.Errorf("%d lines in the log", n)
	}
}

// What waits for its answer is no more than what is read of it.
func TestOnlyWhatIsReadOfAMessageIsKept(t *testing.T) {
	m := newMachine(t, "work")
	m.tick("work")
	c := m.session("work", "session-abc12345")
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range atOnce { // nothing is answered until these are free
		m.svc.lanes.do("busy", func() {})
	}
	m.svc.lanes.running.Wait()
	for range atOnce {
		m.svc.lanes.slots <- struct{}{}
	}
	for range maxAnswers - 1 {
		m.svc.onMessage(shim.Inbound{Body: "list" + strings.Repeat(" ", 1<<20), FromSocket: c.socket})
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	for range atOnce {
		<-m.svc.lanes.slots
	}
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > 4<<20 {
		t.Errorf("%d MB are kept", grown>>20)
	}
	m.svc.lanes.running.Wait()
}

// An account that cannot show the agent must not take it from the others.
func TestAnAccountThatCannotBeUsedStopsNothing(t *testing.T) {
	m := newMachine(t, "work", "locked")
	locked := filepath.Join(m.dir("locked"), "sessions")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o700)
	if f, err := os.Create(filepath.Join(locked, "x")); err == nil {
		f.Close()
		t.Skip("this user can write everywhere")
	}
	c := m.session("work", "session-abc12345")
	pids := map[int]bool{}
	for range 8 {
		m.tick("work", "locked", "gone")
		time.Sleep(150 * time.Millisecond)
		if a, ok := c.agent(); ok {
			pids[a.PID] = true
		}
	}
	if len(pids) != 1 {
		t.Errorf("%d agents, want 1", len(pids))
	}
	for _, name := range []string{"locked", "gone"} {
		if n := strings.Count(m.log.String(), m.dir(name)+" cannot write"); n != 1 {
			t.Errorf("%s is logged %d times:\n%s", name, n, m.log.String())
		}
	}
	// One that is made later is served from then on.
	if err := os.MkdirAll(filepath.Join(m.dir("gone"), "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	late := m.session("gone", "session-def12345")
	eventually(t, "the agent in the new account", func() bool {
		m.tick("work", "locked", "gone")
		_, ok := late.agent()
		return ok
	})
}

func TestTheSameFaultIsLoggedOnceAnHour(t *testing.T) {
	var s seldom
	now := time.Now()
	for _, c := range []struct {
		line string
		in   time.Duration
		want bool
	}{
		{"time=2026-01-06T14:00:00.5+01:00 msg=\"shim failed\" pid=12", 0, true},
		{"time=2026-01-06T14:00:20.1+01:00 msg=\"shim failed\" pid=345", 20 * time.Second, false},
		{"another fault", 30 * time.Second, true},
		{"time=2026-01-06T14:59:59.0+01:00 msg=\"shim failed\" pid=6", 59 * time.Minute, false},
		{"time=2026-01-06T15:00:00.6+01:00 msg=\"shim failed\" pid=7", time.Hour, true},
	} {
		if got := s.first(c.line, now.Add(c.in)); got != c.want {
			t.Errorf("%s after %s: %v", c.line, c.in, got)
		}
	}
}
