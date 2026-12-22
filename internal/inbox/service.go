package inbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	ccsock "github.com/PeterSR/claude-code-socket-transport"
	"github.com/PeterSR/claude-code-socket-transport/shim"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/notify"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

// AgentName is what sessions see and write to.
const AgentName = notify.FromName

// shimCommand is the hidden command line of the process behind the agent. The
// daemon starts it from the path it was itself started from, which can hold a
// newer version by then, so neither the word nor its arguments may change.
const shimCommand = "__inbox-shim"

// RunShim runs this process as the agent if args, without the program name, say
// so, and reports whether they did.
func RunShim(args []string) (bool, error) {
	if len(args) != 3 || args[0] != shimCommand {
		return false, nil
	}
	return true, shim.Run(args[1], args[2], os.Stdin, os.Stdout)
}

var (
	// ErrUnknownSender means that no session that is running bound the socket.
	ErrUnknownSender = errors.New("no running session has that socket")
	// ErrAmbiguousSender means that it cannot be told which session it is.
	ErrAmbiguousSender = errors.New("several sessions have that socket")
	// ErrNotASession means that another program registered the socket.
	ErrNotASession = errors.New("the sender is not a Claude Code session")
)

// Identify returns the session that bound a socket.
//
// The socket path has to be in the registry of a watched account, in an entry
// of the process that runs under its pid now. Anything short of exactly one such
// session is an error, because the answer decides whose wakeups are touched.
func Identify(socket string) (ccsock.Session, error) {
	if socket == "" {
		return ccsock.Session{}, ErrUnknownSender
	}
	sessions, err := notify.Sessions()
	if err != nil {
		return ccsock.Session{}, err
	}
	var found []ccsock.Session
	for _, s := range sessions {
		if s.SocketPath != socket {
			continue
		}
		if shim.IsShim(s) {
			return ccsock.Session{}, ErrNotASession
		}
		if s.SessionID == "" || !s.Running() {
			continue
		}
		if tok, err := ccsock.ProcessStartToken(s.PID); err == nil && s.ProcStart != "" && !s.MatchesProcess(tok) {
			continue // left by an earlier process with this pid
		}
		found = append(found, s)
	}
	switch len(found) {
	case 0:
		return ccsock.Session{}, ErrUnknownSender
	case 1:
		return found[0], nil
	}
	return ccsock.Session{}, ErrAmbiguousSender
}

// Service shows bloodhound to the sessions of the watched accounts and answers
// what they send. Tick and Close are called from one goroutine.
type Service struct {
	Store *store.Store
	Log   io.Writer

	// exe overrides the program to run as the agent. Tests set it.
	exe string

	pool  *shim.Pool
	shown string // the accounts pool was made for
	quiet bool   // said that this machine cannot do it
	// listed are the accounts that have listed the agent at socket. unusable are
	// those the log already names as not showing it.
	socket   string
	listed   map[string]bool
	unusable map[string]bool
	faults   seldom
	limits   limiter
	lanes    lanes
	// ctx is that of all answers, and ends when they take too long at the end.
	ctx  context.Context
	stop context.CancelFunc
}

func (v *Service) logf(format string, args ...any) {
	fmt.Fprintf(v.Log, "[daemon] inbox: "+format+"\n", args...)
}

// Tick makes the agent visible in exactly these config dirs, and starts it
// again if it is gone. No dirs means nowhere. One that does not exist is left
// out until it does.
func (v *Service) Tick(dirs []string) {
	if runtime.GOOS == "windows" {
		if len(dirs) > 0 && !v.quiet {
			v.quiet = true
			v.logf("sessions cannot write to bloodhound on Windows; `bloodhound wakeups request` works from a shell")
		}
		return
	}
	dirs = slices.DeleteFunc(slices.Clone(dirs), func(d string) bool {
		_, err := os.Stat(d)
		if errors.Is(err, os.ErrNotExist) {
			v.cannotUse(config.ClaudeDirKey(d), "it does not exist")
			return true
		}
		return false
	})
	accounts := make([]ccsock.Account, len(dirs))
	keys := make([]string, len(dirs))
	for i, d := range dirs {
		// The real directory, so that an account keeps its entry when ~/.claude
		// is switched to another one.
		keys[i] = config.ClaudeDirKey(d)
		accounts[i] = ccsock.Account{ConfigDir: keys[i]}
	}
	// The order changes when ~/.claude is switched, and does not matter here.
	slices.Sort(keys)
	shown := strings.Join(keys, "\n")
	if shown != v.shown || len(dirs) == 0 {
		v.Close()
	}
	if len(dirs) == 0 {
		return
	}
	if v.pool == nil {
		pool, err := shim.NewPool(shim.Options{
			Exe:       v.exe,
			Args:      func(name, cwd string) []string { return []string{shimCommand, name, cwd} },
			Accounts:  accounts,
			Max:       1,
			Log:       slog.New(slog.NewTextHandler(prefixWriter{v}, nil)),
			Stderr:    prefixWriter{v},
			OnMessage: v.onMessage,
			// A receipt says that an answer was held or refused by its reader.
			// There is nothing to do about it, and answering one could go on
			// forever.
			OnReceipt: nil,
		})
		if err != nil {
			fmt.Fprintf(prefixWriter{v}, "sessions cannot write to bloodhound: %v", err)
			return
		}
		v.pool, v.shown = pool, shown
		v.ctx, v.stop = context.WithCancel(context.Background())
		v.logf("sessions of %d account(s) can write to %q", len(dirs), AgentName)
	}
	if v.unlisted(accounts) {
		// Sessions cannot find it any more, and it does not write its entry
		// again. So it is started again.
		v.pool.Reconcile(nil)
	}
	if v.pool.Len() == 0 {
		// Nothing of ours is running, so an entry of ours is one that was left
		// behind by a process that was killed.
		shim.SweepIn(accounts)
	}
	cwd, err := config.StateDir()
	if err != nil {
		cwd = ""
	}
	v.pool.Reconcile([]shim.Spec{{Name: AgentName, CWD: cwd, Status: "idle"}})
}

// cannotUse logs once that sessions of an account do not find the agent.
func (v *Service) cannotUse(dir, why string) {
	if v.unusable[dir] {
		return
	}
	if v.unusable == nil {
		v.unusable = map[string]bool{}
	}
	v.unusable[dir] = true
	v.logf("sessions of %s cannot write to %q: %s", dir, AgentName, why)
}

// unlisted reports whether an account that listed the running agent does not any
// more, because somebody deleted its entry. In an account that never did, the
// entry could not be written, and starting the agent again changes nothing.
func (v *Service) unlisted(accounts []ccsock.Account) bool {
	socket, err := ccsock.ParseAddress(v.pool.ReplyAddr(AgentName))
	if err != nil {
		return false // it is not up yet
	}
	if socket != v.socket {
		v.socket, v.listed = socket, map[string]bool{}
	}
	gone := false
	for _, a := range accounts {
		list, err := ccsock.ListSessionsIn([]ccsock.Account{a})
		switch {
		case slices.ContainsFunc(list, func(s ccsock.Session) bool { return s.SocketPath == socket }):
			v.listed[a.ConfigDir] = true
			delete(v.unusable, a.ConfigDir)
		case !v.listed[a.ConfigDir]:
			v.cannotUse(a.ConfigDir, "its entry could not be written there")
		case err == nil:
			gone = true
		}
	}
	return gone
}

// Close takes the agent away. It returns when the last message is answered.
func (v *Service) Close() {
	if v.pool == nil {
		return
	}
	v.pool.Close()
	late := time.AfterFunc(closeTimeout, v.stop)
	v.lanes.running.Wait()
	late.Stop()
	v.stop()
	v.pool, v.shown = nil, ""
	v.logf("sessions can no longer write to %q", AgentName)
}

// answerTimeout bounds one answer, from finding out who asked to sending it. It
// has a context of its own, so that a daemon that is stopping still answers.
const answerTimeout = 20 * time.Second

// closeTimeout is how long the answers that are left at the end may take
// together. A session that got none asks again.
const closeTimeout = 10 * time.Second

// atOnce is how many senders are answered at the same time. An answer to a
// session that is stopped takes until its timeout, and must not keep the others
// waiting.
const atOnce = 4

// lanes runs jobs side by side, at most atOnce of them, and those of one sender
// one after the other in the order they came.
type lanes struct {
	mu      sync.Mutex
	waiting map[string][]func() // by sender, there while a goroutine works on it
	slots   chan struct{}
	running sync.WaitGroup
}

func (l *lanes) do(sender string, job func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waiting == nil {
		l.waiting, l.slots = map[string][]func(){}, make(chan struct{}, atOnce)
	}
	jobs, busy := l.waiting[sender]
	l.waiting[sender] = append(jobs, job)
	if !busy {
		l.running.Go(func() { l.work(sender) })
	}
}

func (l *lanes) work(sender string) {
	for {
		l.mu.Lock()
		jobs := l.waiting[sender]
		if len(jobs) == 0 {
			delete(l.waiting, sender)
			l.mu.Unlock()
			return
		}
		l.waiting[sender] = jobs[1:]
		l.mu.Unlock()
		l.slots <- struct{}{}
		jobs[0]()
		<-l.slots
	}
}

// onMessage runs while the pool is open, one message at a time. Close waits for
// the answers.
func (v *Service) onMessage(m shim.Inbound) {
	// No more is read of it, and it can wait here for a while. The copy lets go
	// of the rest.
	m.Body = strings.Clone(m.Body[:min(len(m.Body), maxRead)])
	verb := Parse(m.Body, time.Now()).Verb
	if verb == VerbNone || strings.HasPrefix(strings.TrimSpace(m.Body), "[Cross-session ") {
		return // a courtesy, or a notice Claude Code wrote itself
	}
	sender := m.FromSocket
	if !v.limits.knows(sender) {
		if _, err := Identify(sender); err != nil {
			sender = nobody
		}
	}
	verdict := v.limits.take(sender, verb == VerbUnknown && sender != nobody, time.Now())
	if verdict == limitSilent || verdict == limitTell && sender == nobody {
		return
	}
	from := v.pool.ReplyAddr(AgentName)
	v.lanes.do(m.FromSocket, func() { v.answer(m, verb, verdict, from) })
}

func (v *Service) answer(m shim.Inbound, verb Verb, verdict limitVerdict, from string) {
	if v.ctx.Err() != nil {
		return
	}
	sess, err := Identify(m.FromSocket)
	for try := 0; errors.Is(err, ErrUnknownSender) && try < 3; try++ {
		// Claude Code may be rewriting the entry this very moment.
		time.Sleep(150 * time.Millisecond)
		sess, err = Identify(m.FromSocket)
	}
	if err != nil {
		v.logf("ignored a message: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(v.ctx, answerTimeout)
	defer cancel()
	var reply string
	if verdict == limitTell {
		reply = fmt.Sprintf("Too many messages from this session. Bloodhound does not answer it for the next %d minutes. Nothing was changed by this one.", int(limitWindow.Minutes()))
	} else {
		var ok bool
		reply, ok = Desk{Store: v.Store}.Answer(ctx, sess, m.Body)
		v.logf("session %s: %s, done=%v", short(sess.SessionID), verb, ok)
		if verdict == limitLast {
			reply += fmt.Sprintf("\nMessages that are not understood get no more answers for up to %d minutes. The lines above still do.", int(limitWindow.Minutes()))
		}
	}
	if err := notify.New().Reply(ctx, sess, from, reply+"\nNo answer is needed."); err != nil {
		v.logf("answer to session %s: %v", short(sess.SessionID), err)
	}
}

func (v Verb) String() string {
	return [...]string{"not understood", "help", "wake", "list", "cancel", "left", "courtesy", "several requests"}[v]
}

func short(id string) string { return id[:min(8, len(id))] }

// prefixWriter puts what the pool and its process report into the daemon log.
// The pool tries again every few seconds for as long as the agent does not
// start, so what it says again is not written again.
type prefixWriter struct{ v *Service }

func (p prefixWriter) Write(b []byte) (int, error) {
	for line := range strings.Lines(string(b)) {
		if line = strings.TrimSpace(line); line != "" && p.v.faults.first(line, time.Now()) {
			p.v.logf("%s", line)
		}
	}
	return len(b), nil
}

// faultEvery is how often the same line may be logged.
const faultEvery = time.Hour

// seldom remembers which lines were logged lately. Lines that differ only in
// numbers, such as a time or a pid, are the same line.
type seldom struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

var digits = regexp.MustCompile(`[0-9.]+`)

func (s *seldom) first(line string, now time.Time) bool {
	key := digits.ReplaceAllString(line, "#")
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, at := range s.seen {
		if now.Sub(at) >= faultEvery {
			delete(s.seen, k)
		}
	}
	if _, ok := s.seen[key]; ok {
		return false
	}
	if s.seen == nil {
		s.seen = map[string]time.Time{}
	}
	s.seen[key] = now
	return true
}

// What a sender may cause in limitWindow. Two agents that keep answering each
// other are stopped by the first number, a script gone wrong by the second.
const (
	limitWindow = 10 * time.Minute
	maxUnknown  = 3
	maxAnswers  = 20
)

// nobody is the sender of every message whose address is not that of a running
// session. Anybody can make up addresses, so they share one limit, and take
// nothing from the sessions there are.
const nobody = ""

type limitVerdict int

const (
	limitAnswer limitVerdict = iota
	limitLast                // answer, and say that the next one like it is not
	limitTell                // say once that no more answers come
	limitSilent
)

type limiter struct {
	mu      sync.Mutex
	senders map[string]*senderLimit
}

type senderLimit struct {
	since            time.Time
	answers, unknown int
	told             bool
}

// knows reports whether sender has been counted by itself lately.
func (l *limiter) knows(sender string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.senders[sender] != nil
}

// take counts one message and says what to do with it.
func (l *limiter) take(sender string, unknown bool, now time.Time) limitVerdict {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, s := range l.senders {
		if now.Sub(s.since) >= limitWindow {
			delete(l.senders, k)
		}
	}
	s := l.senders[sender]
	if s == nil {
		if l.senders == nil {
			l.senders = map[string]*senderLimit{}
		}
		s = &senderLimit{since: now}
		l.senders[sender] = s
	}
	if s.told {
		return limitSilent
	}
	if unknown {
		// Past its limit this only stops the help. What is understood still is.
		if s.unknown++; s.unknown > maxUnknown {
			return limitSilent
		}
	}
	if s.answers++; s.answers > maxAnswers {
		s.told, s.since = true, now
		return limitTell
	}
	if unknown && s.unknown == maxUnknown {
		return limitLast
	}
	return limitAnswer
}
