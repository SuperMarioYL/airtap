// Package main implements airtapd, the on-box daemon. It owns the mTLS
// listener, the egress proxy (the sole network egress point of the agent
// process), the audit trail, and the ReAct agent loop. On each accepted
// thin-client connection it reads the prompt as the first line, points
// the loop's progress sink at the connection, and runs the loop — so tool
// calls + diffs stream back over the tunnel to the laptop while the model
// traffic stays local to 127.0.0.1 on the box.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SuperMarioYL/airtap/internal/agent"
	"github.com/SuperMarioYL/airtap/internal/audit"
	"github.com/SuperMarioYL/airtap/internal/egress"
	"github.com/SuperMarioYL/airtap/internal/manifest"
	"github.com/SuperMarioYL/airtap/internal/model"
	"github.com/SuperMarioYL/airtap/internal/plugin"
	"github.com/SuperMarioYL/airtap/internal/tunnel"
	"github.com/rs/zerolog"
)

// log writes structured JSON to stderr so the connection's stdout stream
// (the agent loop progress) is never contaminated by daemon chatter.
var log = zerolog.New(os.Stderr).With().Timestamp().Logger()

// version is the daemon version. Overridden at release time by the goreleaser
// ldflags `-X main.version=<git tag>`; a bare `go build` reports the current
// release. Before v0.8.0 this variable did not exist, so the ldflag the release
// pipeline passed to airtapd was silently a no-op (fix-airtapd-version-surface-
// and-lockstep) and an operator on the box had no way to identify the build.
var version = "0.9.0"

// runSlot serializes loop runs: a one-slot semaphore. The agent Loop holds a
// single output sink set via SetOutput, so concurrent connections would clobber
// each other. It replaces the v0.6.0-v0.8.0 loopMu sync.Mutex, which made a
// second thin client block in Lock() with no context awareness — its Ctrl-C
// cancelled a context that did not exist yet, so it waited forever with a blank
// terminal (fix-second-run-blocks-forever-on-loop-mutex). Acquisition is
// non-blocking: a busy box answers with an in-band error the client turns into a
// non-zero exit. MVP is single-operator, so one slot is the right size.
var runSlot = make(chan struct{}, 1)

// acceptRetry bounds the backoff after a persistent ln.Accept error. Without it
// the v0.8.0 error path logged and continued with zero delay, so a retryable
// condition (EMFILE/ENFILE, an ECONNABORTED storm) spun the daemon at 100% CPU
// and flooded stderr until SIGTERM (fix-accept-loop-spins-on-persistent-error).
const (
	acceptRetryMin = 5 * time.Millisecond
	acceptRetryMax = time.Second
)

func main() {
	manifestPath := flag.String("manifest", "./airtap.yaml", "path to airtap.yaml EgressManifest")
	certPath := flag.String("cert", "./airtap.crt", "server leaf cert (mTLS)")
	keyPath := flag.String("key", "./airtap.key", "server leaf key (mTLS)")
	showVersion := flag.Bool("version", false, "print the airtapd version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Printf("airtapd %s\n", version)
		return
	}

	m, err := manifest.Load(*manifestPath)
	if err != nil {
		fail(err)
	}
	log.Info().
		Str("addr", m.Box.Addr).
		Str("model", m.Model.Name).
		Str("egress", m.Egress.Mode).
		Msg("airtapd: manifest loaded")

	// Open the daemon's own path-valued resources (audit trail, mTLS listener)
	// while still in the invocation directory, then enter the agent workdir.
	auditLog, ln, err := prepareRun(m, *certPath, *keyPath)
	if err != nil {
		fail(err)
	}
	defer auditLog.Close()
	defer ln.Close()
	log.Info().Str("addr", m.Box.Addr).Msg("airtapd: listening (mTLS)")
	log.Info().Str("workdir", m.Agent.Workdir).Msg("airtapd: agent tools run in workdir")

	// The egress proxy is the sole network egress point. NewLoop wires
	// it into http.DefaultTransport.DialContext below, so the model
	// client's HTTP calls (and any other outbound dial) are gated here.
	proxy := egress.NewProxy(m.Egress.Allow, auditLog)
	client := model.NewClient(m.Model.Endpoint, m.Model.Name)
	loop := agent.NewLoop(m, client, proxy, auditLog)

	// feat-agent-plugin-runtime-wrappers (v0.4.0): register the concrete Aider
	// loader so the plugin spec shipped in v0.3.0 now resolves a real adapter.
	// The host owns the egress/audit/netns moat; the plugin owns the agent workflow.
	registry := plugin.NewRegistry()
	// fix-aider-plugin-ignores-onbox-endpoint (v0.5.0): thread the manifest's
	// on-box model endpoint + name into the Aider loader so the adapter wires
	// aider to 127.0.0.1 behind the egress proxy + netns moat instead of its
	// default cloud endpoint (which the moat blocks on a 数据不出境 box).
	registry.Register("aider", &plugin.AiderLoader{ModelEndpoint: m.Model.Endpoint, ModelName: m.Model.Name})
	log.Info().Str("plugins", "aider").Str("model_endpoint", m.Model.Endpoint).Msg("airtapd: plugin registry loaded")

	// fix-plugin-registry-never-consulted (v0.6.0): v0.4.0/v0.5.0 built the
	// registry and registered the Aider loader, but the run path never
	// consulted it — acceptLoop -> handleConn always ran the built-in loop,
	// and AgentCfg had no plugin field so manifest.agent.plugin was silently
	// dropped by yaml unmarshal. Now the manifest declares agent.plugin;
	// resolve it once at startup so an unknown name fails before the first
	// `airtap run` (not mid-connection). An empty value keeps the built-in loop.
	pluginName := m.Agent.Plugin
	if pluginName != "" {
		if _, err := registry.Load(pluginName); err != nil {
			fail(fmt.Errorf("airtapd: agent.plugin %q: %w", pluginName, err))
		}
		log.Info().Str("plugin", pluginName).Msg("airtapd: plugin resolved — runs dispatch to the plugin instead of the built-in loop")
	} else {
		log.Info().Msg("airtapd: no agent.plugin declared — runs use the built-in ReAct loop")
	}

	// fix-bash-tool-egress-bypass: the bash tool isolates subprocesses in a
	// CLONE_NEWNET netns (loopback-only) so raw-socket tools cannot dial off
	// the box. Surface the CAP_SYS_ADMIN / unprivileged-userns requirement at
	// startup so the operator can fix the kernel BEFORE the first `airtap run`
	// fails closed. airtapd stays up (read/write/list still work); only bash
	// calls fail-closed while netns is unavailable.
	if !agent.NetnsAvailable() {
		log.Warn().
			Str("hint", "grant airtapd CAP_SYS_ADMIN (root) or enable unprivileged userns (/proc/sys/user/max_user_namespaces>0)").
			Msg("airtapd: netns isolation unavailable — bash tool will fail-closed until the box can create a CLONE_NEWNET netns")
	} else {
		log.Info().Msg("airtapd: netns isolation available — bash subprocesses will be loopback-only")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	acceptLoop(ctx, ln, func(c net.Conn) {
		defer c.Close()
		handleConn(ctx, loop, registry, pluginName, c)
	})
}

// prepareRun opens the daemon's own path-valued resources and then enters the
// agent workdir. Order is the whole point: box.ca, egress.audit and the
// -cert/-key flags are paths the operator supplied relative to where airtapd
// was started, so they are opened FIRST; agent.workdir is entered LAST so only
// the agent tools operate inside the repository. v0.7.0 chdir'd first, which
// silently reinterpreted every one of those paths inside the workdir — with the
// shipped examples/airtap.yaml shape (relative ca/audit plus a real workdir) the
// daemon could not start, and the egress audit trail was written into the repo
// the agent edits (fix-daemon-resolves-paths-against-workdir).
func prepareRun(m *manifest.Manifest, certPath, keyPath string) (*audit.Audit, net.Listener, error) {
	auditLog, err := audit.New(m.Egress.Audit)
	if err != nil {
		return nil, nil, err
	}
	ln, err := tunnel.Listen(m.Box.Addr, m.Box.CA, certPath, keyPath)
	if err != nil {
		auditLog.Close()
		return nil, nil, err
	}
	if err := os.Chdir(m.Agent.Workdir); err != nil {
		ln.Close()
		auditLog.Close()
		return nil, nil, fmt.Errorf("airtapd: chdir %s: %w", m.Agent.Workdir, err)
	}
	return auditLog, ln, nil
}

// acceptLoop accepts inbound mTLS connections until ctx is canceled, dispatching
// each to handle. fix-airtapd-sigterm-blocked-in-accept (v0.5.0): the prior
// for-loop blocked in ln.Accept and checked ctx.Err() only AFTER Accept
// returned, so SIGTERM (systemctl stop) could not stop the daemon on a quiet
// box — it hung until the next `airtap run` happened to dial in. A goroutine now
// closes the listener on ctx.Done so Accept returns net.ErrClosed immediately
// and the loop exits. sync.Once guards the close so the signal-driven close and
// the caller's deferred ln.Close() do not race. The two earlier cancellation
// fixes closed the thin-client scanner (fix-run-ctrl-c-blocked-scan) and tied the
// on-box loop runCtx to conn lifetime (fix-daemon-loop-keeps-running-after-
// client-disconnect); this closes the same blocking-on-a-read class one layer
// out, at the daemon accept loop.
//
// fix-accept-loop-spins-on-persistent-error (v0.9.0): a non-shutdown Accept
// error now backs off (5ms doubling to 1s, abortable by ctx) instead of logging
// and continuing with zero delay, so an fd-table or connection-storm error
// degrades to a slow retry rather than a 100%-CPU spin.
func acceptLoop(ctx context.Context, ln net.Listener, handle func(net.Conn)) {
	var closeOnce sync.Once
	closeLn := func() { closeOnce.Do(func() { ln.Close() }) }
	go func() {
		<-ctx.Done()
		closeLn()
	}()
	delay := acceptRetryMin
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				// Signal-driven shutdown (or a listener someone else closed):
				// the drain is complete and there is nothing left to accept.
				return
			}
			log.Error().Err(err).Msg("airtapd: accept")
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			if delay < acceptRetryMax {
				delay *= 2
				if delay > acceptRetryMax {
					delay = acceptRetryMax
				}
			}
			continue
		}
		delay = acceptRetryMin
		go handle(conn)
	}
}

// handleConn reads the prompt (first line), then dispatches the run: if the
// manifest declared an agent.plugin (fix-plugin-registry-never-consulted,
// v0.6.0) the resolved plugin drives the agent workflow; otherwise the built-in
// ReAct loop runs. Tool calls and the final answer are written back over the
// conn as newline-terminated lines, which the thin client's tui.Stream renders.
func handleConn(ctx context.Context, loop *agent.Loop, registry *plugin.Registry, pluginName string, conn net.Conn) {
	reader := bufio.NewReader(conn)
	prompt, err := reader.ReadString('\n')
	if err != nil {
		log.Error().Err(err).Msg("airtapd: read prompt")
		return
	}
	prompt = decodePrompt(strings.TrimSpace(prompt))
	if prompt == "" {
		// Same in-band sentinel the client turns into a non-zero exit
		// (fix-run-exit-status-hides-failed-run).
		fmt.Fprintln(conn, "airtap: error: empty prompt")
		log.Warn().Msg("airtapd: empty prompt")
		return
	}

	// fix-daemon-loop-keeps-running-after-client-disconnect: tie runCtx to the
	// conn lifetime so a thin-client disconnect (Ctrl-C on `airtap run`)
	// cancels the on-box run promptly instead of leaving it writing into a
	// dead conn. Applies to BOTH paths: the plugin's subprocess is
	// exec.CommandContext(runCtx) and the built-in loop checks ctx.Err() each
	// turn. The drain goroutine reads from r (the prompt reader, whose buffer
	// is empty after the prompt was consumed) so any buffered bytes drain too.
	runCtx, cancel := connContext(ctx, reader)
	defer cancel()

	// fix-second-run-blocks-forever-on-loop-mutex: one run at a time, answered
	// fast. A second thin client must not block in a mutex whose acquisition
	// ignores its context (its Ctrl-C would cancel a context nobody waits on).
	// The busy answer uses the same in-band error prefix, so `airtap run` exits
	// non-zero with an actionable message instead of hanging on a blank terminal.
	select {
	case runSlot <- struct{}{}:
		defer func() { <-runSlot }()
	default:
		fmt.Fprintln(conn, "airtap: error: box busy with another run")
		log.Warn().Msg("airtapd: run rejected — box busy")
		return
	}

	// fix-plugin-registry-never-consulted (v0.6.0): when the manifest declares
	// an agent.plugin, dispatch the run to that plugin (resolved at startup)
	// instead of the built-in ReAct loop. The host still owns the
	// egress/audit/netns moat; the plugin owns the agent workflow. Aider (the
	// only registered plugin) ignores the host tool set and runs its own
	// workflow, so nil is the correct host-tool argument.
	if pluginName != "" {
		p, err := registry.Load(pluginName)
		if err != nil {
			fmt.Fprintf(conn, "airtap: error: agent.plugin %q: %v\n", pluginName, err)
			log.Error().Err(err).Str("plugin", pluginName).Msg("airtapd: plugin resolve")
			return
		}
		// fix-plugin-run-output-discarded (v0.7.0): hand the plugin the conn as
		// its output sink, mirroring loop.SetOutput(conn) below, so the external
		// agent's progress streams to the thin client. v0.6.0 discarded the
		// subprocess's CombinedOutput on success — a plugin run rendered a blank
		// terminal. Plugins without the sink keep the silent-but-working contract.
		if s, ok := p.(interface{ SetOutput(io.Writer) }); ok {
			s.SetOutput(conn)
		}
		log.Info().Str("plugin", pluginName).Msg("airtapd: running plugin")
		if err := p.Run(runCtx, prompt, nil); err != nil {
			fmt.Fprintf(conn, "airtap: error: %v\n", err)
			log.Error().Err(err).Msg("airtapd: plugin")
		}
		return
	}

	// Built-in ReAct loop. Pipe its progress over this connection to the
	// thin-client TUI.
	loop.SetOutput(conn)
	if err := loop.Run(runCtx, prompt); err != nil {
		fmt.Fprintf(conn, "airtap: error: %v\n", err)
		log.Error().Err(err).Msg("airtapd: loop")
	}
}

// decodePrompt decodes the first line of the run protocol. `airtap run` frames
// the task as a JSON string (json.Marshal) so newlines -- a pasted stack trace, a
// spec file, `airtap run "$(cat report.md)"` -- survive the single-line wire
// framing instead of being truncated to their first line
// (fix-run-truncates-multiline-prompt). A hand-typed line over `airtap connect`
// is not a JSON string and is returned verbatim, so the raw debug surface keeps
// its first-line contract.
func decodePrompt(line string) string {
	if !strings.HasPrefix(line, `"`) {
		return line
	}
	var s string
	if err := json.Unmarshal([]byte(line), &s); err != nil {
		return line
	}
	return s
}

// connContext returns a context derived from parent that is canceled as soon
// as the client connection closes (the drain goroutine's io.Copy returns on
// the first read error / EOF). This binds the loop's runCtx to conn lifetime
// so a thin-client disconnect cancels the on-box loop promptly instead of
// leaving it writing into a dead conn (fix-daemon-loop-keeps-running-after-
// client-disconnect). It reads from r (the prompt reader, whose buffer is
// empty after the prompt was consumed) so any buffered bytes are drained too.
func connContext(parent context.Context, r io.Reader) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		_, _ = io.Copy(io.Discard, r) // blocks until the client closes / EOFs
		cancel()
	}()
	return ctx, cancel
}

// fail logs a fatal error and exits. Used for startup-time failures where
// continuing would leave the daemon in a broken state.
func fail(err error) {
	log.Fatal().Err(err).Msg("airtapd")
}
