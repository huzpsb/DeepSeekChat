package server

import (
	"context"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hschat/internal/engine"
	"hschat/internal/log"
	"hschat/internal/mcp"
	"hschat/internal/model"
	"hschat/internal/storage"
)

// gaslightCommandTimeout bounds the dead-key command: /usr/bin/shutdown
// returns immediately, but a misconfigured command must not wedge the (by
// then already finished) run goroutine forever.
const gaslightCommandTimeout = 30 * time.Second

// gaslighter implements the unattended "gaslighting" (a.k.a. looping) mode:
// the user leaves the box alone (e.g. to sleep) and the server keeps an
// agent working. Whenever a run ends and NO other chat is running:
//
//   - the chat never progressed (its last message is still the initial one —
//     the disk view of "the key ran out of money" / a fatal upstream error,
//     since error events are never persisted and the assistant placeholder
//     is rolled back): take the dead-key action — run the configured
//     command (default /usr/bin/shutdown), or, when the command is empty,
//     kill the process itself — stop paying for an idle box;
//   - otherwise: create a fresh chat, set its root dir, send the configured
//     prompt with auto-continue, and let it run. When that run ends the hook
//     fires again — the loop. A fresh chat per round keeps the context from
//     growing without bound.
//
// Interrupted runs never trigger anything: someone is at the keyboard, and
// the only way to stop the loop must be the stop button (or toggling the
// feature off), not "watch it spawn chats forever".
type gaslighter struct {
	// mu serializes the end-of-run evaluations: when two runs finish at
	// the same time, both would observe an empty running set; without
	// the lock both would spawn loop chats. Holding it across the
	// running-set check and the new run's start closes that window.
	mu     sync.Mutex
	engine *engine.StreamEngine
	mgr    *mcp.Manager
	// execCommand runs the dead-key command; overridable in tests.
	execCommand func(ctx context.Context, name string, args ...string) error
	// selfTerminate implements the empty-command dead-key case (the
	// process killing itself); overridable in tests so a stray branch
	// cannot take the test binary down.
	selfTerminate func()
}

func newGaslighter(e *engine.StreamEngine, mgr *mcp.Manager) *gaslighter {
	g := &gaslighter{engine: e, mgr: mgr}
	g.execCommand = g.defaultExecCommand
	g.selfTerminate = g.defaultSelfTerminate
	return g
}

// onRunEnd is the engine's run-end hook (see StreamEngine.SetRunEndHook).
// It re-reads the live config on every call, so toggling gaslighting (or
// editing its prompt/dir/command) takes effect on the next run end.
func (g *gaslighter) onRunEnd(info engine.RunEndInfo) {
	cfg := g.mgr.Config()
	if !cfg.Gaslighting.Enabled {
		return
	}
	if info.Interrupted {
		log.Printf("[gaslighting] skip title=%q reason=interrupted\n", info.Title)
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	// Only the last one standing reacts: while any other chat is still
	// running, the "unattended" premise does not hold yet — the final
	// chat to finish will do the honours.
	if running := g.engine.RunningChats(); len(running) > 0 {
		log.Printf("[gaslighting] skip title=%q reason=other_chats_running running=%v\n", info.Title, sortedTitles(running))
		return
	}

	if chatNeverProgressed(info.Chat) {
		g.executeDeadKeyCommand(cfg, info.Title)
		return
	}
	g.startLoopChat(cfg)
}

// chatNeverProgressed reports whether the chat's last message is still its
// initial message: not a single assistant or tool message exists, so the
// conversation never got any model output. That is the disk-side signature
// of a first-request failure — an empty wallet, a dead endpoint — because
// errors are never persisted and the failed assistant placeholder is rolled
// back (the memory view of the same run may show an error event; the disk
// view cannot).
func chatNeverProgressed(chat *model.Chat) bool {
	if chat == nil || len(chat.Messages) == 0 {
		return false
	}
	for i := range chat.Messages {
		switch chat.Messages[i].Role {
		case "assistant", "tool":
			return false
		}
	}
	return true
}

// executeDeadKeyCommand takes the dead-key action: a non-empty Command runs
// (argv split on whitespace, no shell — the default "/usr/bin/shutdown" and
// plain "shutdown -h now"-style values work, quoting-aware values do not;
// a deliberate constraint, this knob powers a machine, not a prompt). An
// empty Command makes the process kill itself instead — /usr/bin/shutdown
// needs root and may simply fail; suicide always works.
func (g *gaslighter) executeDeadKeyCommand(cfg model.MCPConfig, title string) {
	gc := cfg.EffectiveGaslighting()
	fields := strings.Fields(gc.Command)
	if len(fields) == 0 {
		log.Printf("[gaslighting] dead_key title=%q command=<empty> action=self_terminate\n", title)
		g.selfTerminate()
		return
	}
	log.Printf("[gaslighting] dead_key title=%q command=%q\n", title, gc.Command)
	ctx, cancel := context.WithTimeout(context.Background(), gaslightCommandTimeout)
	defer cancel()
	if err := g.execCommand(ctx, fields[0], fields[1:]...); err != nil {
		log.Printf("[gaslighting] command_error title=%q err=%q\n", title, err.Error())
	}
}

// defaultSelfTerminate is the go-process suicide: log the reason, flush the
// log, exit. Deliberate termination, so the exit code is 0 — distinct from
// the panic path (1) in main and from a signal death, letting supervisors
// (systemd Restart=on-failure etc.) keep the box down as intended.
func (g *gaslighter) defaultSelfTerminate() {
	log.Close()
	os.Exit(0)
}

func (g *gaslighter) defaultExecCommand(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if len(out) > 0 {
		log.Printf("[gaslighting] command_output=%q\n", truncateForLog(string(out)))
	}
	return err
}

func truncateForLog(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 512 {
		return s
	}
	return s[:512] + "..."
}

// startLoopChat creates the next conversation of the loop and starts it,
// mirroring POST /api/chats + POST /api/chat/continue: system prompt from
// the config, the gaslighting prompt as the run input, the configured base
// dir as root dir (empty = sandbox default), auto-continue on.
func (g *gaslighter) startLoopChat(cfg model.MCPConfig) {
	gc := cfg.EffectiveGaslighting()
	prompt := gc.Prompt
	baseDir := strings.TrimSpace(gc.BaseDir)

	base := time.Now().Format("2006-01-02 150405")
	title := base
	for i := 2; storage.ChatExists(title); i++ {
		title = base + "-" + strconv.Itoa(i)
	}

	var messages []model.Message
	if cfg.DefaultPrompt != "" {
		messages = append(messages, model.Message{
			Role:         "system",
			Content:      cfg.DefaultPrompt,
			SendToServer: true,
		})
	}
	chat := &model.Chat{Title: title, Messages: messages}
	rootDir := baseDir
	if baseDir != "" {
		if !cfg.Sandbox.HasRootDir(baseDir) {
			// Stale entry (root dir removed from the config since): fall
			// back to the default instead of failing the loop.
			log.Printf("[gaslighting] loop_chat root_dir_fallback stale=%q\n", baseDir)
			rootDir = ""
		}
	}
	if rootDir != "" && rootDir != cfg.Sandbox.DefaultRootDir() {
		chat.RootDir = rootDir
	}
	if err := storage.SaveChat(chat); err != nil {
		log.Printf("[gaslighting] loop_chat_create_error err=%q\n", err.Error())
		return
	}
	log.Printf("[gaslighting] loop_chat_created title=%q root_dir=%q prompt_len=%d\n", title, chat.RootDir, len(prompt))
	if err := g.engine.StartInference(title, prompt, true); err != nil {
		log.Printf("[gaslighting] loop_chat_start_error title=%q err=%q\n", title, err.Error())
	}
}

func sortedTitles(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for t := range m {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
