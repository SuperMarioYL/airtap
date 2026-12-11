package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SuperMarioYL/airtap/internal/agent"
	"github.com/SuperMarioYL/airtap/internal/manifest"
	"github.com/SuperMarioYL/airtap/internal/plugin"
	"github.com/SuperMarioYL/airtap/internal/tunnel"
)

// fix-daemon-resolves-paths-against-workdir: box.ca, egress.audit and the
// -cert/-key flags are supplied relative to the directory airtapd is started
// from, while agent.workdir is a different tree entirely (the repo the agent
// edits). v0.7.0 chdir'd into the workdir FIRST, so prepareRun failed to find
// the CA next to the manifest and wrote the egress audit trail into the workdir.
// This test runs from a temp dir holding the manifest + TLS material with the
// workdir pointing at a second temp dir.
func TestPrepareRunResolvesPathsBeforeChdir(t *testing.T) {
	cfgDir := t.TempDir()
	workDir := t.TempDir()
	t.Chdir(cfgDir)

	caCert, caKey, err := tunnel.GenCA()
	if err != nil {
		t.Fatalf("GenCA: %v", err)
	}
	leafCert, leafKey, err := tunnel.GenClientCert(caCert, caKey)
	if err != nil {
		t.Fatalf("GenClientCert: %v", err)
	}
	write := func(name string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cfgDir, name), data, mode); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write("ca.pem", caCert, 0o644)
	write("airtap.crt", leafCert, 0o644)
	write("airtap.key", leafKey, 0o600)

	m := &manifest.Manifest{
		Box:    manifest.Box{Addr: "127.0.0.1:0", TLS: "mTLS", CA: "ca.pem"},
		Model:  manifest.Model{Endpoint: "http://127.0.0.1:8000/v1", Name: "deepseek-v3"},
		Egress: manifest.Egress{Allow: []string{"127.0.0.1:8000"}, Mode: manifest.ModeAirgap, Audit: "audit.log"},
		Agent:  manifest.AgentCfg{Workdir: workDir, Tools: []string{"read"}},
	}

	auditLog, ln, err := prepareRun(m, "airtap.crt", "airtap.key")
	if err != nil {
		t.Fatalf("prepareRun must resolve ca/cert/key/audit from the invocation dir, not the workdir: %v", err)
	}
	defer auditLog.Close()
	defer ln.Close()

	// The audit trail belongs next to the manifest, not inside the repo.
	if _, err := os.Stat(filepath.Join(cfgDir, "audit.log")); err != nil {
		t.Fatalf("audit log should be created in the invocation dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "audit.log")); err == nil {
		t.Fatalf("audit log leaked into agent.workdir — operators' egress trail must not land in the edited repo")
	}

	// Only the agent tools run inside the workdir.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	gotCwd, _ := filepath.EvalSymlinks(cwd)
	wantCwd, _ := filepath.EvalSymlinks(workDir)
	if gotCwd != wantCwd {
		t.Fatalf("prepareRun should end in the agent workdir %q, got cwd %q", wantCwd, gotCwd)
	}
}

// fix-daemon-loop-keeps-running-after-client-disconnect: runCtx must be tied
// to the conn lifetime so a thin-client disconnect (Ctrl-C on `airtap run`
// closes the mTLS conn) cancels the on-box loop. connContext drains the conn
// in a goroutine and cancels the returned context on the first read error/EOF.
// This test asserts a client-side close cancels the run context promptly —
// without it the loop would keep issuing model calls into a dead conn for up
// to MaxIterations (~40 min of wasted GPU time) and block reconnecting
// operators behind loopMu.
func TestConnContextCancelsOnClientDisconnect(t *testing.T) {
	c1, c2 := net.Pipe() // c1 = daemon side, c2 = client side
	defer c1.Close()
	defer c2.Close()

	ctx, cancel := connContext(context.Background(), c1)
	defer cancel()

	select {
	case <-ctx.Done():
		t.Fatalf("ctx canceled before the client disconnect (false positive)")
	default:
	}

	// Simulate `airtap run` Ctrl-C: the thin client closes its end of the mTLS
	// conn. The daemon-side drain goroutine's io.Copy returns (EOF / read
	// error) and cancels ctx.
	c2.Close()

	select {
	case <-ctx.Done():
		// expected: conn drain saw the close -> cancel
	case <-time.After(2 * time.Second):
		t.Fatalf("ctx not canceled within 2s of client disconnect — the loop would keep running into a dead conn")
	}
}

// Negative case: an idle but OPEN connection must NOT cancel the context
// (no false-positive cancellation that would abort a healthy long run).
func TestConnContextStaysAliveWhileConnOpen(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	ctx, cancel := connContext(context.Background(), c1)
	defer cancel()

	// Conn stays open and idle; ctx must remain alive.
	time.Sleep(150 * time.Millisecond)
	select {
	case <-ctx.Done():
		t.Fatalf("ctx canceled while the conn is still open (false positive — a healthy idle run would be aborted)")
	default:
	}
}

// fix-airtapd-sigterm-blocked-in-accept (v0.5.0): SIGTERM must unblock the
// daemon's accept loop, not hang in ln.Accept until the next inbound connection.
// The prior for-loop checked ctx.Err() only AFTER Accept returned; on a quiet
// box `systemctl stop airtapd` (SIGTERM) hung the daemon because nothing closed
// the listener on ctx.Done. The fix's ctx.Done -> ln.Close goroutine (sync.Once
// guarded) closes the listener so Accept returns net.ErrClosed and the loop
// exits. This uses a plain tcp listener (the ctx->close behavior is
// transport-agnostic) and asserts the loop exits within ~2s of cancel.
func TestAcceptLoopExitsOnContextCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		acceptLoop(ctx, ln, func(net.Conn) {})
		close(done)
	}()

	// Quiet box: no inbound connections. Give the loop time to settle into the
	// blocking Accept, then simulate SIGTERM via ctx cancel.
	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case <-done:
		// expected: ctx.Done closed ln -> Accept returned net.ErrClosed -> loop exited
	case <-time.After(2 * time.Second):
		t.Fatalf("acceptLoop did not exit within 2s of ctx cancel — SIGTERM still blocked in ln.Accept")
	}
}

// fix-plugin-registry-never-consulted (v0.6.0): v0.4.0/v0.5.0 built the
// registry and registered the Aider loader, but the run path never consulted
// it (and AgentCfg had no plugin field, so agent.plugin was silently dropped).
// handleConn must now dispatch the run to a declared plugin instead of the
// built-in ReAct loop. Asserted over net.Pipe with a fake plugin — no TLS,
// aider binary, or live model required.
type fakePlugin struct {
	gotPrompt string
	done      chan struct{}
}

func (f *fakePlugin) Name() string         { return "fake" }
func (f *fakePlugin) Tools() []plugin.Tool { return nil }
func (f *fakePlugin) Run(ctx context.Context, prompt string, _ []plugin.Tool) error {
	f.gotPrompt = prompt
	close(f.done)
	return nil
}

type fakeLoader struct{ p *fakePlugin }

func (l *fakeLoader) Load(name string) (plugin.AgentPlugin, error) {
	if name == "fake" {
		return l.p, nil
	}
	return nil, fmt.Errorf("%w: %s", plugin.ErrUnknownPlugin, name)
}

func TestHandleConnDispatchesToPlugin(t *testing.T) {
	fp := &fakePlugin{done: make(chan struct{})}
	registry := plugin.NewRegistry()
	registry.Register("fake", &fakeLoader{p: fp})

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	// The plugin path never calls loop.Run, so a loop with a nil model client
	// is the correct minimal stand-in (NewLoop(nil, nil, nil, nil) skips the
	// egress install since the proxy is nil).
	loop := agent.NewLoop(nil, nil, nil, nil)
	go handleConn(context.Background(), loop, registry, "fake", c1)

	// Client sends the prompt as the first line.
	if _, err := c2.Write([]byte("fix server.go\n")); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	select {
	case <-fp.done:
		// expected: handleConn resolved the plugin via the registry and called Run
	case <-time.After(2 * time.Second):
		t.Fatalf("plugin Run was not invoked within 2s — the registry is still dead code")
	}
	if fp.gotPrompt != "fix server.go" {
		t.Fatalf("plugin received prompt %q; want %q", fp.gotPrompt, "fix server.go")
	}
}

// An unknown plugin name must surface an error to the client rather than
// silently fall back to the built-in loop (a silent fallback would mask a
// misconfigured manifest).
func TestHandleConnRejectsUnknownPlugin(t *testing.T) {
	registry := plugin.NewRegistry() // nothing registered for "nope"

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	loop := agent.NewLoop(nil, nil, nil, nil)
	go handleConn(context.Background(), loop, registry, "nope", c1)

	if _, err := c2.Write([]byte("anything\n")); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	sc := bufio.NewScanner(c2)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	if !sc.Scan() {
		t.Fatalf("expected an error line from handleConn, got EOF: %v", sc.Err())
	}
	line := sc.Text()
	if !strings.Contains(line, "agent.plugin") || !strings.Contains(line, "nope") || !strings.Contains(line, "unknown") {
		t.Fatalf("error line should mention the unknown plugin; got %q", line)
	}
}

// fix-run-truncates-multiline-prompt: `airtap run` frames the prompt as a JSON
// string so a multi-line task survives the one-line wire framing. v0.8.0 read
// the first line verbatim and drained the rest, so a pasted stack trace or a
// spec file reached the model with every line after the first deleted. This
// asserts the decoded prompt is byte-identical to what the client sent.
func TestHandleConnDecodesMultilinePrompt(t *testing.T) {
	fp := &fakePlugin{done: make(chan struct{})}
	registry := plugin.NewRegistry()
	registry.Register("fake", &fakeLoader{p: fp})

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	loop := agent.NewLoop(nil, nil, nil, nil)
	go handleConn(context.Background(), loop, registry, "fake", c1)

	const want = "line one\nline two\n\n  indented four\n"
	payload, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal prompt: %v", err)
	}
	if _, err := c2.Write(append(payload, '\n')); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	select {
	case <-fp.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("plugin Run was not invoked within 2s")
	}
	if fp.gotPrompt != want {
		t.Fatalf("multi-line prompt truncated or altered:\nwant %q\ngot  %q", want, fp.gotPrompt)
	}
}

// The raw-line fallback: a hand-typed line over `airtap connect` is not a JSON
// string, so it must reach the agent verbatim (the debug surface keeps its
// first-line contract). TestHandleConnDispatchesToPlugin already covers the
// dispatch path; this locks the decode fallback itself.
func TestDecodePromptFallsBackToRawLine(t *testing.T) {
	for _, in := range []string{
		"fix server.go",
		"a line with \"quotes\" inside",
		`{"path":"x"}`, // JSON object, not a JSON string
		`"unterminated`,
	} {
		if got := decodePrompt(in); got != in {
			t.Fatalf("decodePrompt(%q) = %q; want the raw line", in, got)
		}
	}
	if got := decodePrompt(`"multi\nline"`); got != "multi\nline" {
		t.Fatalf("decodePrompt(JSON string) = %q; want %q", got, "multi\nline")
	}
}

// fix-second-run-blocks-forever-on-loop-mutex: with the slot occupied, a second
// client must get an actionable in-band error immediately, not block in a mutex
// whose acquisition ignores its context.
func TestHandleConnRejectsSecondRunWhileBusy(t *testing.T) {
	fp := &fakePlugin{done: make(chan struct{})}
	registry := plugin.NewRegistry()
	registry.Register("fake", &fakeLoader{p: fp})

	// Occupy the single run slot for the duration of the test.
	runSlot <- struct{}{}
	defer func() { <-runSlot }()

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	loop := agent.NewLoop(nil, nil, nil, nil)
	done := make(chan struct{})
	go func() { handleConn(context.Background(), loop, registry, "fake", c1); close(done) }()

	if _, err := c2.Write([]byte("second run\n")); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	// net.Pipe is unbuffered, so the busy line must be drained concurrently or
	// the daemon-side write would block (which is the very hang being tested).
	lineCh := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(c2).ReadString('\n')
		if err != nil {
			lineCh <- "ERR: " + err.Error()
			return
		}
		lineCh <- line
	}()

	select {
	case <-fp.done:
		t.Fatalf("second run dispatched to the plugin while the slot was occupied")
	case <-done:
		// expected: handleConn returned after writing the busy line
	case <-time.After(2 * time.Second):
		t.Fatalf("second run did not fail fast — it is blocking on the run slot")
	}

	var line string
	select {
	case line = <-lineCh:
	case <-time.After(time.Second):
		t.Fatalf("no in-band busy line was written")
	}
	if !strings.Contains(line, "airtap: error:") || !strings.Contains(line, "busy") {
		t.Fatalf("expected an in-band busy error the client turns into exit 1; got %q", line)
	}
}

// errListener always fails Accept, simulating a persistent fd-table error.
type errListener struct{ attempts int32 }

func (l *errListener) Accept() (net.Conn, error) {
	atomic.AddInt32(&l.attempts, 1)
	return nil, errors.New("accept: too many open files")
}
func (l *errListener) Close() error   { return nil }
func (l *errListener) Addr() net.Addr { return &net.TCPAddr{} }

// fix-accept-loop-spins-on-persistent-error: a repeating non-shutdown Accept
// error must back off rather than hot-loop at 100% CPU while flooding the log.
func TestAcceptLoopBacksOffOnPersistentError(t *testing.T) {
	ln := &errListener{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		acceptLoop(ctx, ln, func(net.Conn) {})
		close(done)
	}()

	time.Sleep(120 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("acceptLoop did not exit within 2s of ctx cancel")
	}

	if n := atomic.LoadInt32(&ln.attempts); n > 50 {
		t.Fatalf("acceptLoop made %d immediate retries in 120ms — it is spinning, not backing off", n)
	}
}
