package server

import (
	"bytes"
	"crypto/md5"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"hschat/internal/builtin/sandbox"
	cont "hschat/internal/continue"
	"hschat/internal/engine"
	"hschat/internal/jupyter"
	"hschat/internal/llm"
	"hschat/internal/log"
	"hschat/internal/mcp"
	"hschat/internal/model"
	"hschat/internal/storage"
)

type Server struct {
	// modeMu guards mode: it is read by every request handler (message
	// editing gates, logging) and written by PUT /api/mode, so concurrent
	// requests race on the unsynchronized string otherwise.
	modeMu sync.RWMutex
	mode   string
	mux    *http.ServeMux
	// staticFS holds the embedded web/assets tree. Typed as fs.FS (which
	// embed.FS satisfies) so tests can drive the static handlers against
	// an on-disk tree; production always passes the embed from main.
	staticFS fs.FS
	// indexHTML is web/index.html with the version placeholder already
	// substituted; computed once at startup.
	indexHTML []byte
	// loginHTML is web/login.html, cached once at startup. Nil when the
	// embed is missing (tests); the handler then 404s.
	loginHTML []byte
	// etags memoizes the quoted MD5 ETag per static asset, computed
	// lazily on first request from the bytes actually served (the
	// version-substituted index.html therefore hashes differently from
	// the raw embed). The web tree is frozen into the binary, so content
	// is immutable for the process lifetime and the digest never goes
	// stale. A sync.Map because reads (every hit) vastly outnumber the
	// one-time write per asset.
	etags sync.Map // fs path -> quoted ETag
	// pow is the login proof-of-work: the per-boot salt and
	// powSlotCount+1 independent rolling (n, m, h, challenge) states,
	// one per inbound-IP hash slot plus a shared fallback. Created once
	// in New.
	pow    *powTable
	mcpMgr *mcp.Manager
	engine *engine.StreamEngine
	// gaslight is the unattended-loop controller wired into the engine's
	// run-end hook; held here only so tests can reach it.
	gaslight *gaslighter
}

// New boots the Server from the embedded web/assets tree. The embed.FS
// parameter is the compile-time shape callers (main) have; internally the
// server only needs an fs.FS — newServer accepts any implementation,
// which lets tests exercise the static handlers against real files.
func New(staticFS embed.FS) *Server {
	return newServer(staticFS)
}

func newServer(staticFS fs.FS) *Server {
	if err := log.Init("states.log"); err != nil {
		fmt.Printf("failed to init log: %v\n", err)
	}

	mcpMgr := mcp.NewManager()
	if err := mcpMgr.LoadAndConnect(); err != nil {
		log.Printf("MCP init warning: %v", err)
	}

	// The MCP Manager is the single owner of the app config; the server
	// reads it via mcpMgr.Config() and mutates it via mcpMgr.UpdateConfig().
	cfg := mcpMgr.Config()
	endpoint, apiKey, modelName := cfg.ResolveModel()
	client := llm.NewClient(endpoint, apiKey, modelName)

	// Without the PoW parameters the login endpoint cannot serve anyone;
	// a broken entropy source at boot is fatal, not a warning.
	pow, err := newPowTable()
	if err != nil {
		panic(fmt.Sprintf("init login pow: %v", err))
	}

	s := &Server{
		mode:     "readonly",
		mux:      http.NewServeMux(),
		staticFS: staticFS,
		mcpMgr:   mcpMgr,
		engine:   engine.Init(client, mcpMgr),
		pow:      pow,
	}
	// The server struct owns the boot mode; mirror it into the engine so
	// the two never drift before the first PUT /api/mode. Without this
	// the engine booted with mode "" which gates like writable (invalid
	// tool calls interrupt the run) while every UI surface reports
	// "readonly" — a glitch only masked by toggling modes back and forth.
	s.engine.SetMode(s.mode)
	// Unattended loop: react to every finished run (config re-read per
	// event, so the Preferences toggle is live).
	s.gaslight = newGaslighter(s.engine, mcpMgr)
	s.engine.SetRunEndHook(s.gaslight.onRunEnd)
	if data, err := fs.ReadFile(staticFS, "web/index.html"); err == nil {
		s.indexHTML = bytes.ReplaceAll(data, []byte(versionPlaceholder), []byte(appVersion))
	}
	if data, err := fs.ReadFile(staticFS, "web/login.html"); err == nil {
		s.loginHTML = data
	}
	s.registerRoutes()
	s.maybeIntegrateJupyter()
	return s
}

// maybeIntegrateJupyter performs the one-time Linux/Jupyter setup: when a
// Jupyter server is running and DsChat has not been registered with
// jupyter-server-proxy yet, it approves all tools (ask_user stays manually
// approved), registers the proxy entry, and restarts Jupyter so the new
// config is picked up. Subsequent startups see the marker in the Jupyter
// config and do nothing.
func (s *Server) maybeIntegrateJupyter() {
	if !jupyter.Detect() {
		log.Printf("[jupyter] no running jupyter process detected; skipping integration")
		return
	}
	needRestart := false

	// The proxy entry only materializes when the jupyter-server-proxy
	// extension is installed in Jupyter's Python environment — stock
	// images often lack it. This check runs even when DsChat is already
	// registered, so a box where an earlier run registered the proxy but
	// the extension was missing still gets fixed on the next start.
	if !jupyter.ExtensionInstalled() {
		if err := jupyter.InstallExtension(); err != nil {
			log.Printf("[jupyter] jupyter-server-proxy missing and auto-install failed: %v", err)
			log.Printf("[jupyter] install it manually, then restart jupyter: <jupyter-python> -m pip install jupyter-server-proxy")
		} else {
			needRestart = true
		}
	}

	if !jupyter.Registered() {
		changed, err := jupyter.Register(s.Port(), s.jupyterIcon())
		if err != nil {
			log.Printf("[jupyter] proxy registration failed: %v", err)
		} else if changed {
			needRestart = true
			if err := s.approveAllTools(); err != nil {
				log.Printf("[jupyter] approve tools failed: %v", err)
			}
		}
	}

	// Jupyter started with an explicit --config file does not load the
	// default config dir (~/.jupyter) at all; bridge it with a
	// load_subconfig line. This runs on every startup, independent of
	// registration state, and intentionally does NOT touch tool
	// approvals. It runs after Register so the bridge target exists.
	if changed, err := jupyter.EnsureSubconfig(); err != nil {
		log.Printf("[jupyter] --config subconfig bridge failed: %v", err)
	} else if changed {
		needRestart = true
	}

	if needRestart {
		if err := jupyter.Restart(); err != nil {
			log.Printf("[jupyter] restart failed: %v", err)
			return
		}
		log.Printf("[jupyter] dschat should now be reachable at <jupyter-url>/proxy/%d/ and the JupyterLab launcher", s.Port())
	}
}

// jupyterIcon extracts the embedded SVG logo next to the Jupyter config so
// the launcher tile can reference it via icon_path. Returns "" on failure.
func (s *Server) jupyterIcon() string {
	data, err := fs.ReadFile(s.staticFS, "assets/dschat.svg")
	if err != nil {
		return ""
	}
	path, err := jupyter.WriteIcon(data, "dschat.svg")
	if err != nil {
		log.Printf("[jupyter] icon write failed: %v", err)
		return ""
	}
	return path
}

// approveAllTools marks every connected tool as approved, except
// AskUser::ask_user, which stays manually approved (interactive by design).
func (s *Server) approveAllTools() error {
	tools := s.mcpMgr.GetTools()
	var approved, manual []string
	for _, t := range tools {
		if !t.Available {
			continue
		}
		full := t.MCPName + "::" + t.ToolName
		if t.MCPName == "AskUser" && t.ToolName == "ask_user" {
			manual = append(manual, full)
		} else {
			approved = append(approved, full)
		}
	}
	return s.mcpMgr.UpdateConfig(func(cfg *model.MCPConfig) error {
		cfg.ApprovedTools = approved
		cfg.ManuallyApprovedTools = manual
		return nil
	})
}

func (s *Server) Port() int {
	if cfg := s.mcpMgr.Config(); cfg.Port > 0 {
		return cfg.Port
	}
	return 5234
}

func (s *Server) Handler() http.Handler {
	// Auth wraps the mux (not the individual routes) so nothing can be
	// reached around it — including SSE endpoints and static files.
	// Deflate sits outermost so every response (auth errors and static
	// assets included) is compressed when the client accepts it; SSE
	// streams opt out inside the middleware.
	return withDeflate(s.authMiddleware(s.mux))
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("GET /api/login/seed", s.handleLoginSeed)
	s.mux.HandleFunc("POST /api/login", s.handleLoginSubmit)
	s.mux.HandleFunc("GET /api/mode", s.handleGetMode)
	s.mux.HandleFunc("PUT /api/mode", s.handleSetMode)
	s.mux.HandleFunc("GET /api/config", s.handleGetConfig)
	s.mux.HandleFunc("PUT /api/config", s.handleSetConfig)
	s.mux.HandleFunc("GET /api/chats", s.handleListChats)
	s.mux.HandleFunc("GET /api/chats/status", s.handleChatsStatus)
	s.mux.HandleFunc("GET /api/chats/search", s.handleSearchChats)
	s.mux.HandleFunc("POST /api/chats", s.handleCreateChat)
	s.mux.HandleFunc("GET /api/chats/{title}", s.handleGetChat)
	s.mux.HandleFunc("DELETE /api/chats/{title}", s.handleDeleteChat)
	s.mux.HandleFunc("POST /api/chats/{title}/dupe", s.handleDupeChat)
	s.mux.HandleFunc("PUT /api/chats/{title}/rename", s.handleRenameChat)
	s.mux.HandleFunc("PUT /api/chats/{title}/rootdir", s.handleSetChatRootDir)
	s.mux.HandleFunc("GET /api/validate/{title}", s.handleValidate)
	s.mux.HandleFunc("POST /api/chat/continue", s.handleContinue)
	s.mux.HandleFunc("GET /api/chat/stream", s.handleStream)
	s.mux.HandleFunc("POST /api/chat/interrupt", s.handleInterrupt)
	s.mux.HandleFunc("GET /api/mcp/tools", s.handleMCPTools)
	s.mux.HandleFunc("PUT /api/mcp/tools", s.handleMCPToolsUpdate)
	s.mux.HandleFunc("POST /api/mcp/reload", s.handleMCPReload)
	s.mux.HandleFunc("DELETE /api/chat/{title}/message/{index}", s.handleDeleteMessage)
	s.mux.HandleFunc("PUT /api/chat/{title}/message/{index}/approve", s.handleApproveToggle)
	s.mux.HandleFunc("PUT /api/chat/{title}/message/{index}", s.handleEditMessage)
	s.mux.HandleFunc("POST /api/chat/{title}/message/{index}", s.handleInsertMessage)
	s.mux.HandleFunc("GET /", s.handleStatic)
	s.mux.HandleFunc("GET /favicon.ico", s.handleFavicon)
	s.mux.HandleFunc("GET /web/", s.handleStatic)
	s.mux.HandleFunc("GET /assets/", s.handleStatic)
}

func (s *Server) writeJSON(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// getMode returns the current global mode under the read lock.
func (s *Server) getMode() string {
	s.modeMu.RLock()
	defer s.modeMu.RUnlock()
	return s.mode
}

// setMode updates the global mode under the write lock.
func (s *Server) setMode(mode string) {
	s.modeMu.Lock()
	s.mode = mode
	s.modeMu.Unlock()
}

func (s *Server) writeError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *Server) handleGetMode(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, map[string]any{"mode": s.getMode()})
}

func (s *Server) handleSetMode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}
	if req.Mode != "readonly" && req.Mode != "writable" && req.Mode != "sudo" {
		s.writeError(w, "invalid mode", http.StatusBadRequest)
		return
	}
	s.setMode(req.Mode)
	s.engine.SetMode(req.Mode)
	s.writeJSON(w, map[string]string{"mode": s.getMode()})
}

// configResponse is the single read interface for provider config. It
// returns providers in full — endpoint and API key included. The sandbox
// can be pointed at "." by an approved model anyway, so ./config.json can
// never be confidential; masking keys in the UI would be security theater.
func (s *Server) configResponse() map[string]any {
	cfg := s.mcpMgr.Config()
	providers := make([]model.ModelProvider, 0, len(cfg.ModelProviders))
	providers = append(providers, cfg.ModelProviders...)
	rootDirs := cfg.Sandbox.RootDirs
	if len(rootDirs) == 0 {
		rootDirs = []string{"./agent"}
	}
	gc := cfg.EffectiveGaslighting()
	return map[string]any{
		"root_dirs": rootDirs,
		"provider":  cfg.Provider,
		"model":     cfg.Model,
		"providers": providers,
		// The effective provider name (empty config means the deepseek
		// default) so the selector shows what check_picture will
		// actually use; the model is the raw config value — empty falls
		// back to the provider's first model at call time.
		"check_picture": map[string]string{
			"provider": effectiveCheckPictureProvider(&cfg),
			"model":    cfg.CheckPicture.Model,
		},
		// Gaslighting (unattended loop); empty prompt/command values are
		// resolved to the shipped defaults both here and at use time.
		"gaslighting": map[string]any{
			"enabled":  gc.Enabled,
			"prompt":   gc.Prompt,
			"base_dir": gc.BaseDir,
			"command":  gc.Command,
		},
	}
}

func effectiveCheckPictureProvider(cfg *model.MCPConfig) string {
	if cfg.CheckPicture.Provider != "" {
		return cfg.CheckPicture.Provider
	}
	return model.DefaultCheckPictureProvider
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, s.configResponse())
}

// refreshLLMClient rebuilds the engine's LLM client from the current
// config; call after any mutation that can change provider/model/key.
func (s *Server) refreshLLMClient() {
	cfg := s.mcpMgr.Config()
	endpoint, apiKey, modelName := cfg.ResolveModel()
	s.engine.SetClient(llm.NewClient(endpoint, apiKey, modelName))
}

func (s *Server) handleSetConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RootDirs             *[]string              `json:"root_dirs"`
		Provider             *string                `json:"provider"`
		Model                *string                `json:"model"`
		Providers            *[]model.ModelProvider `json:"providers"`
		CheckPictureProvider *string                `json:"check_picture_provider"`
		CheckPictureModel    *string                `json:"check_picture_model"`
		GaslightingEnabled   *bool                  `json:"gaslighting_enabled"`
		GaslightingPrompt    *string                `json:"gaslighting_prompt"`
		GaslightingBaseDir   *string                `json:"gaslighting_base_dir"`
		GaslightingCommand   *string                `json:"gaslighting_command"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}

	// Validate + normalize a provider list replacement up front (pure, no
	// config mutation). An empty list is allowed: the user may delete all
	// providers and re-add them via the UI.
	var providers []model.ModelProvider
	if req.Providers != nil {
		providers = make([]model.ModelProvider, 0, len(*req.Providers))
		seen := map[string]bool{}
		for _, p := range *req.Providers {
			name := strings.TrimSpace(p.Name)
			if name == "" {
				s.writeError(w, "provider name cannot be empty", http.StatusBadRequest)
				return
			}
			if seen[name] {
				s.writeError(w, fmt.Sprintf("duplicate provider %q", name), http.StatusBadRequest)
				return
			}
			seen[name] = true
			endpoint := strings.TrimSpace(p.Endpoint)
			if endpoint == "" {
				s.writeError(w, fmt.Sprintf("provider %q: endpoint cannot be empty", name), http.StatusBadRequest)
				return
			}
			var models []string
			seenModel := map[string]bool{}
			for _, m := range p.Models {
				m = strings.TrimSpace(m)
				if m == "" || seenModel[m] {
					continue
				}
				seenModel[m] = true
				models = append(models, m)
			}
			providers = append(providers, model.ModelProvider{
				Name:     name,
				Endpoint: endpoint,
				APIKey:   p.APIKey,
				Models:   models,
			})
		}
	}

	// Validate + compute root dirs up front (pure, no config mutation), and
	// apply the runtime switch before saving so a SetRootDir failure leaves
	// both config and disk untouched.
	var dirs []string
	if req.RootDirs != nil {
		seen := map[string]bool{}
		for _, d := range *req.RootDirs {
			d = strings.TrimSpace(d)
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			dirs = append(dirs, d)
		}
		if len(dirs) == 0 {
			s.writeError(w, "root_dirs cannot be empty", http.StatusBadRequest)
			return
		}
		for _, d := range dirs {
			if err := sandbox.ValidateRootDir(d); err != nil {
				s.writeError(w, fmt.Sprintf("invalid root dir %q: %v", d, err), http.StatusBadRequest)
				return
			}
		}
		if err := s.mcpMgr.SetRootDir(dirs[0]); err != nil {
			s.writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	// Mutate + persist atomically under the Manager's write lock. valErr
	// distinguishes a client-caused validation failure (400) from a save
	// failure (500).
	var valErr error
	err := s.mcpMgr.UpdateConfig(func(cfg *model.MCPConfig) error {
		// Provider list replacement goes first so the provider/model
		// selection below is resolved against the new list.
		if req.Providers != nil {
			cfg.ModelProviders = providers
			p := cfg.FindProvider(cfg.Provider)
			if p == nil {
				if len(cfg.ModelProviders) > 0 {
					p = &cfg.ModelProviders[0]
					cfg.Provider = p.Name
				} else {
					cfg.Provider = ""
					cfg.Model = ""
				}
			}
			if p != nil {
				valid := false
				for _, m := range p.Models {
					if m == cfg.Model {
						valid = true
						break
					}
				}
				if !valid {
					if len(p.Models) > 0 {
						cfg.Model = p.Models[0]
					} else {
						cfg.Model = ""
					}
				}
			}

			// The replacement can also orphan the check_picture
			// selection; reset it to the registry default instead of
			// leaving a dangling name that would fail at call time.
			if cfg.CheckPicture.Provider != "" && cfg.FindProvider(cfg.CheckPicture.Provider) == nil {
				cfg.CheckPicture = model.CheckPictureConfig{}
			}
		}

		if req.CheckPictureProvider != nil {
			name := strings.TrimSpace(*req.CheckPictureProvider)
			if name == "" {
				// Empty resets to the default (deepseek) selection.
				cfg.CheckPicture = model.CheckPictureConfig{}
			} else {
				p := cfg.FindProvider(name)
				if p == nil {
					valErr = fmt.Errorf("unknown check_picture provider")
					return valErr
				}
				cfg.CheckPicture.Provider = p.Name
				// Keep the model if still valid for the new provider,
				// else clear it (call time falls back to first model).
				valid := false
				for _, m := range p.Models {
					if m == cfg.CheckPicture.Model {
						valid = true
						break
					}
				}
				if !valid {
					cfg.CheckPicture.Model = ""
				}
			}
		}

		if req.CheckPictureModel != nil {
			providerName := cfg.CheckPicture.Provider
			if providerName == "" {
				providerName = model.DefaultCheckPictureProvider
			}
			p := cfg.FindProvider(providerName)
			valid := *req.CheckPictureModel == "" // empty clears: first-model fallback
			if !valid && p != nil {
				for _, m := range p.Models {
					if m == *req.CheckPictureModel {
						valid = true
						break
					}
				}
			}
			if !valid {
				valErr = fmt.Errorf("unknown check_picture model")
				return valErr
			}
			cfg.CheckPicture.Model = *req.CheckPictureModel
		}

		if req.Provider != nil {
			p := cfg.FindProvider(*req.Provider)
			if p == nil {
				valErr = fmt.Errorf("unknown provider")
				return valErr
			}
			cfg.Provider = p.Name
			valid := false
			for _, m := range p.Models {
				if m == cfg.Model {
					valid = true
					break
				}
			}
			if !valid && len(p.Models) > 0 {
				cfg.Model = p.Models[0]
			}
		}

		if req.Model != nil {
			p := cfg.SelectedProvider()
			valid := false
			if p != nil {
				for _, m := range p.Models {
					if m == *req.Model {
						valid = true
						break
					}
				}
			}
			if !valid {
				valErr = fmt.Errorf("unknown model")
				return valErr
			}
			cfg.Model = *req.Model
		}

		if req.RootDirs != nil {
			cfg.Sandbox.RootDirs = dirs
		}

		if req.GaslightingEnabled != nil {
			cfg.Gaslighting.Enabled = *req.GaslightingEnabled
		}
		if req.GaslightingPrompt != nil {
			prompt := strings.TrimSpace(*req.GaslightingPrompt)
			if prompt == "" {
				// Empty prompt resets to the shipped default (same rule
				// the loader applies — empty always MEANS default).
				prompt = model.DefaultGaslightingPrompt
			}
			cfg.Gaslighting.Prompt = prompt
		}
		if req.GaslightingBaseDir != nil {
			dir := strings.TrimSpace(*req.GaslightingBaseDir)
			if dir != "" && !cfg.Sandbox.HasRootDir(dir) {
				valErr = fmt.Errorf("gaslighting base dir not in configured root dirs")
				return valErr
			}
			// "" = the sandbox default root dir (resolved at loop time,
			// so adding root dirs later needs no config touch-up).
			cfg.Gaslighting.BaseDir = dir
		}
		if req.GaslightingCommand != nil {
			// Stored verbatim: an empty command is the deliberate
			// "process self-termination" selector (see gaslighter), not
			// a missing value to reset to the default.
			cfg.Gaslighting.Command = strings.TrimSpace(*req.GaslightingCommand)
		}
		return nil
	})
	if valErr != nil {
		s.writeError(w, valErr.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	s.refreshLLMClient()
	cfg := s.mcpMgr.Config()
	log.Printf("[server] config_updated root_dirs=%q provider=%q model=%q providers=%d gaslighting=%v\n", cfg.Sandbox.RootDirs, cfg.Provider, cfg.Model, len(cfg.ModelProviders), cfg.Gaslighting.Enabled)
	s.writeJSON(w, s.configResponse())
}

func (s *Server) handleListChats(w http.ResponseWriter, _ *http.Request) {
	chats, err := storage.ListChats()
	if err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	running := s.engine.RunningChats()
	cfg := s.mcpMgr.Config()
	defaultRoot := cfg.Sandbox.DefaultRootDir()
	summaries := make([]model.ChatSummary, 0, len(chats))
	for _, c := range chats {
		summaries = append(summaries, model.ChatSummary{
			Title:   c.Title,
			Running: running[c.Title],
			// resolve "empty = default" so summaries carry the base the
			// chat actually runs in, ready for grouping/filtering
			RootDir:  effectiveRootDir(c.RootDir, defaultRoot),
			UserMsgs: countUserMessages(c.Messages),
		})
	}
	s.writeJSON(w, summaries)
}

// effectiveRootDir maps the stored root dir to the one the chat runs in:
// the storage convention is "empty = configured default".
func effectiveRootDir(stored, defaultRoot string) string {
	if stored == "" {
		return defaultRoot
	}
	return stored
}

// countUserMessages counts role=user messages; used by the frontend to
// tell human conversations (>= 2) from unattended loop chats (<= 1).
func countUserMessages(messages []model.Message) int {
	n := 0
	for _, m := range messages {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

// handleSearchChats implements GET /api/chats/search?q=<text>&tool=<0|1>,
// a case-insensitive full-text search over all chats. tool=1 additionally
// searches tool results and tool call arguments. Per chat at most
// DefaultMaxHitsPerChat hits are returned; when there are more, the later
// hits are kept (see storage.SearchChats).
func (s *Server) handleSearchChats(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		s.writeError(w, "missing q", http.StatusBadRequest)
		return
	}
	includeTool := r.URL.Query().Get("tool") == "1" || r.URL.Query().Get("tool") == "true"
	results := storage.SearchChats(query, includeTool, storage.DefaultMaxHitsPerChat)
	if results == nil {
		results = []model.ChatSearchResult{}
	}
	log.Printf("[server] chat_search q=%q tool=%v results=%d\n", query, includeTool, len(results))
	s.writeJSON(w, map[string]any{
		"query":        query,
		"include_tool": includeTool,
		"results":      results,
	})
}

func (s *Server) handleCreateChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RootDir string `json:"root_dir"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	req.RootDir = strings.TrimSpace(req.RootDir)

	cfg := s.mcpMgr.Config()
	var messages []model.Message
	if cfg.DefaultPrompt != "" {
		messages = append(messages, model.Message{
			Role:         "system",
			Content:      cfg.DefaultPrompt,
			SendToServer: true,
		})
	}
	chat := &model.Chat{
		Title:    time.Now().Format("2006-01-02 150405"),
		Messages: messages,
	}
	if req.RootDir != "" {
		if !cfg.Sandbox.HasRootDir(req.RootDir) {
			// Stale dir inherited from a chat whose project was deleted:
			// fall back to the default instead of failing the creation.
			log.Printf("[http] create_chat root_dir_fallback stale=%q\n", req.RootDir)
		} else if req.RootDir == cfg.Sandbox.DefaultRootDir() {
			chat.RootDir = ""
		} else {
			chat.RootDir = req.RootDir
		}
	}
	if err := storage.SaveChat(chat); err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, chat)
}

func (s *Server) handleGetChat(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	chat, savedPos, running, err := s.engine.ReadChatConsistent(title)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusNotFound)
		return
	}
	cfg := s.mcpMgr.Config()
	// root_dir is echoed verbatim, in whatever form the user configured
	// the entry ("./cvpr", "../../cvpr" or an absolute path alike):
	// resolving entries, checking liveness and picking fallbacks is a
	// runtime-only concern of the sandbox (ResolveLiveRootDir) and must
	// not leak into transport or persistence — an entry that died after
	// the folder (or machine) moved is still the chat's configured entry,
	// and only execution falls back to the default. The one adjustment is
	// the storage convention "empty = configured default", so the frontend
	// selector always receives an entry it can offer.
	rootDir := effectiveRootDir(chat.RootDir, cfg.Sandbox.DefaultRootDir())
	s.writeJSON(w, map[string]any{
		"title":        chat.Title,
		"root_dir":     rootDir,
		"messages":     chat.Messages,
		"context_size": chat.ContextSize,
		"saved_pos":    savedPos,
		"running":      running,
	})
}

func (s *Server) handleDeleteChat(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	if s.engine.IsInferencingWith(title) {
		s.writeError(w, "chat is currently being processed", http.StatusConflict)
		return
	}
	if err := storage.DeleteChat(title); err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.engine.DropSession(title)
	s.writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleDupeChat(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	chat, err := storage.DupeChat(title)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, chat)
}

func (s *Server) handleRenameChat(w http.ResponseWriter, r *http.Request) {
	oldTitle := r.PathValue("title")
	if s.engine.IsInferencingWith(oldTitle) {
		s.writeError(w, "chat is currently being processed", http.StatusConflict)
		return
	}
	var req struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Title == "" {
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}
	if err := storage.RenameChat(oldTitle, req.Title); err != nil {
		code := http.StatusInternalServerError
		if strings.Contains(err.Error(), "already exists") {
			code = http.StatusConflict
		}
		s.writeError(w, err.Error(), code)
		return
	}
	s.engine.DropSession(oldTitle)
	s.writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleSetChatRootDir(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	var req struct {
		RootDir string `json:"root_dir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.RootDir) == "" {
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}
	req.RootDir = strings.TrimSpace(req.RootDir)

	cfg := s.mcpMgr.Config()
	if !cfg.Sandbox.HasRootDir(req.RootDir) {
		s.writeError(w, "root dir not in configured list", http.StatusBadRequest)
		return
	}
	if s.engine.IsInferencingWith(title) {
		s.writeError(w, "chat is currently being processed", http.StatusConflict)
		return
	}
	chat, err := storage.GetChat(title)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusNotFound)
		return
	}
	if req.RootDir == cfg.Sandbox.DefaultRootDir() {
		chat.RootDir = ""
	} else {
		chat.RootDir = req.RootDir
	}
	if err := storage.SaveChat(chat); err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[server] chat_rootdir_updated title=%q root_dir=%q\n", title, req.RootDir)
	s.writeJSON(w, map[string]any{"ok": true, "root_dir": req.RootDir})
}

func (s *Server) handleValidate(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	chat, err := storage.GetChat(title)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusNotFound)
		return
	}
	lookup := func(name string) bool {
		return s.mcpMgr.ToolExists(name)
	}
	errors := cont.ValidateChat(chat, lookup, s.mcpMgr.IsToolApproved)
	s.writeJSON(w, map[string]any{
		"valid":  len(errors) == 0,
		"errors": errors,
	})
}

func (s *Server) handleContinue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title        string `json:"title"`
		Input        string `json:"input"`
		AutoContinue bool   `json:"auto_continue"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Printf("[server] continue_bad_request err=%q\n", err.Error())
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}
	if req.Title == "" {
		s.writeError(w, "missing title", http.StatusBadRequest)
		return
	}
	log.Printf("[server] continue_request title=%q input_len=%d auto_continue=%v mode=%s\n", req.Title, len(req.Input), req.AutoContinue, s.getMode())

	if err := s.engine.StartInference(req.Title, req.Input, req.AutoContinue); err != nil {
		log.Printf("[server] continue_start_error title=%q err=%q\n", req.Title, err.Error())
		if err.Error() == "chat is currently being processed" {
			s.writeError(w, err.Error(), http.StatusConflict)
		} else {
			s.writeError(w, err.Error(), http.StatusNotFound)
		}
		return
	}
	log.Printf("[server] continue_started title=%q\n", req.Title)
	s.writeJSON(w, map[string]bool{"ok": true})
}

// handleChatsStatus is the global running-state SSE endpoint. On connect it
// sends a snapshot of all currently running chats, then a new snapshot on
// every running-state change of any chat:
//
//	event: status
//	data: {"running": {"title A": true, ...}}
//
// Clients use it to keep the sidebar running markers of ALL chats (not just
// the subscribed one) in sync without polling.
func (s *Server) handleChatsStatus(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeError(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()
	running, version := s.engine.RunningChatsSnapshot()
	for {
		data, _ := json.Marshal(map[string]any{"running": running})
		log.Printf("[server] chats_status running=%v\n", running)
		fmt.Fprintf(w, "event: status\ndata: %s\n\n", data)
		flusher.Flush()
		running, version, ok = s.engine.WaitStatusChange(ctx, version)
		if !ok {
			return
		}
	}
}

// handleStream is the reentrant SSE subscription endpoint. A client (fresh
// page, refreshed page, or extra tab) connects here and receives:
//  1. a "sync" event {gen, saved_pos, running, errors?} ("errors" re-delivers
//     the run's error events, which are never persisted and could otherwise
//     be missed when saved_pos already covers them)
//  2. a replay of all not-yet-persisted events of the current run
//  3. live events as the run progresses
//  4. an "idle" event when the run finishes (or immediately if idle)
//
// On a new run (gen change) the sequence restarts from step 1.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	title := r.URL.Query().Get("title")
	if title == "" {
		s.writeError(w, "missing title", http.StatusBadRequest)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeError(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	log.Printf("[server] stream_open title=%q\n", title)
	defer log.Printf("[server] stream_closed title=%q\n", title)

	reader := s.engine.Subscribe(title)
	ctx := r.Context()
	for {
		res, ok := reader.Wait(ctx)
		if !ok {
			return
		}
		if res.Reset {
			payload := map[string]any{
				"gen":       res.Gen,
				"saved_pos": res.SavedPos,
				"running":   res.Running,
			}
			// Error events are never persisted, so saved_pos may already
			// cover them; re-deliver them with the sync so the client always
			// learns why a run failed.
			if len(res.Errors) > 0 {
				payload["errors"] = res.Errors
			}
			data, _ := json.Marshal(payload)
			log.Printf("[server] stream_sync title=%q gen=%d saved_pos=%d running=%v errors=%d\n", title, res.Gen, res.SavedPos, res.Running, len(res.Errors))
			fmt.Fprintf(w, "event: sync\ndata: %s\n\n", data)
			flusher.Flush()
			continue
		}
		for _, evt := range res.Events {
			data, _ := json.Marshal(evt)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evt.Type, data)
		}
		if len(res.Events) > 0 {
			flusher.Flush()
		}
		if res.Idle {
			data, _ := json.Marshal(map[string]any{"gen": res.Gen})
			log.Printf("[server] stream_idle title=%q gen=%d\n", title, res.Gen)
			fmt.Fprintf(w, "event: idle\ndata: %s\n\n", data)
			flusher.Flush()
		}
	}
}

func (s *Server) handleInterrupt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title string `json:"title"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	log.Printf("[server] interrupt_request title=%q\n", req.Title)
	accepted := false
	if req.Title != "" {
		accepted = s.engine.RequestInterrupt(req.Title)
	}
	s.writeJSON(w, map[string]any{
		"ok":       true,
		"accepted": accepted,
	})
}

func (s *Server) handleMCPTools(w http.ResponseWriter, _ *http.Request) {
	tools := s.mcpMgr.GetTools()
	if tools == nil {
		tools = []mcp.ToolStatus{}
	}
	s.writeJSON(w, tools)
}

func (s *Server) handleMCPToolsUpdate(w http.ResponseWriter, r *http.Request) {
	var updates map[string]string
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}
	for fullName, status := range updates {
		mcpName, toolName := mcp.SplitToolName(fullName)
		if err := s.mcpMgr.SetToolStatus(mcpName, toolName, status); err != nil {
			s.writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	s.writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleMCPReload(w http.ResponseWriter, _ *http.Request) {
	if err := s.mcpMgr.Reload(); err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Reload re-read the config from disk; rebuild the LLM client so
	// provider/model/key edits take effect as well. Otherwise the UI would
	// show the new provider (GET /api/config reads the fresh config) while
	// inference silently keeps using the old endpoint.
	s.refreshLLMClient()
	cfg := s.mcpMgr.Config()
	log.Printf("[server] mcp_reloaded provider=%q model=%q\n", cfg.Provider, cfg.Model)
	s.writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	idx, err := strconv.Atoi(r.PathValue("index"))
	if err != nil {
		log.Printf("[server] delete_message_bad_index title=%q raw_index=%q\n", title, r.PathValue("index"))
		s.writeError(w, "invalid index", http.StatusBadRequest)
		return
	}
	log.Printf("[server] delete_message_request title=%q idx=%d mode=%s\n", title, idx, s.getMode())

	if s.engine.IsInferencingWith(title) {
		log.Printf("[server] delete_message_reject title=%q idx=%d reason=inferencing_same_chat\n", title, idx)
		s.writeError(w, "chat is currently being processed", http.StatusConflict)
		return
	}

	chat, err := storage.GetChat(title)
	if err != nil {
		log.Printf("[server] delete_message_load_error title=%q idx=%d err=%q\n", title, idx, err.Error())
		s.writeError(w, err.Error(), http.StatusNotFound)
		return
	}
	log.Printf("[server] delete_message_loaded title=%q idx=%d messages=%d last=%s target=%s\n", title, idx, len(chat.Messages), describeServerLastMessage(chat), describeServerMessage(chat, idx))

	if s.getMode() == "readonly" && idx != len(chat.Messages)-1 {
		log.Printf("[server] delete_message_reject title=%q idx=%d reason=readonly_non_last messages=%d\n", title, idx, len(chat.Messages))
		s.writeError(w, "readonly mode", http.StatusForbidden)
		return
	}

	delMode := s.getMode()
	if delMode == "readonly" {
		delMode = "writable"
	}

	errors, err := cont.DeleteMessage(chat, idx, delMode)
	if err != nil {
		log.Printf("[server] delete_message_error title=%q idx=%d err=%q\n", title, idx, err.Error())
		s.writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	log.Printf("[server] delete_message_after title=%q idx=%d del_mode=%s messages=%d last=%s validation_errors=%d\n", title, idx, delMode, len(chat.Messages), describeServerLastMessage(chat), len(errors))

	if err := storage.SaveChat(chat); err != nil {
		log.Printf("[server] delete_message_save_error title=%q idx=%d err=%q\n", title, idx, err.Error())
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("[server] delete_message_saved title=%q idx=%d messages=%d last=%s\n", title, idx, len(chat.Messages), describeServerLastMessage(chat))

	if errors != nil {
		s.writeJSON(w, map[string]any{"ok": true, "errors": errors})
	} else {
		s.writeJSON(w, map[string]bool{"ok": true})
	}
}

func (s *Server) handleApproveToggle(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	idx, err := strconv.Atoi(r.PathValue("index"))
	if err != nil {
		s.writeError(w, "invalid index", http.StatusBadRequest)
		return
	}

	if s.engine.IsInferencingWith(title) {
		s.writeError(w, "chat is currently being processed", http.StatusConflict)
		return
	}

	chat, err := storage.GetChat(title)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusNotFound)
		return
	}

	if idx < 0 || idx >= len(chat.Messages) {
		s.writeError(w, "index out of range", http.StatusBadRequest)
		return
	}

	if chat.Messages[idx].Role != "assistant" {
		s.writeError(w, "only assistant messages can be approved", http.StatusBadRequest)
		return
	}

	chat.Messages[idx].Approved = !chat.Messages[idx].Approved

	if err := storage.SaveChat(chat); err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, map[string]any{"ok": true, "approved": chat.Messages[idx].Approved})
}

func (s *Server) handleEditMessage(w http.ResponseWriter, r *http.Request) {
	if s.getMode() == "readonly" {
		s.writeError(w, "readonly mode", http.StatusForbidden)
		return
	}
	title := r.PathValue("title")
	idx, err := strconv.Atoi(r.PathValue("index"))
	if err != nil {
		s.writeError(w, "invalid index", http.StatusBadRequest)
		return
	}

	if s.engine.IsInferencingWith(title) {
		s.writeError(w, "chat is currently being processed", http.StatusConflict)
		return
	}

	var newMsg model.Message
	if err := json.NewDecoder(r.Body).Decode(&newMsg); err != nil {
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}

	chat, err := storage.GetChat(title)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusNotFound)
		return
	}

	errors, err := cont.EditMessage(chat, idx, &newMsg, s.getMode(), s.mcpMgr.ToolExists)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := storage.SaveChat(chat); err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if errors != nil {
		s.writeJSON(w, map[string]any{"ok": true, "errors": errors})
	} else {
		s.writeJSON(w, map[string]bool{"ok": true})
	}
}

func (s *Server) handleInsertMessage(w http.ResponseWriter, r *http.Request) {
	title := r.PathValue("title")
	idx, err := strconv.Atoi(r.PathValue("index"))
	if err != nil {
		s.writeError(w, "invalid index", http.StatusBadRequest)
		return
	}

	if s.engine.IsInferencingWith(title) {
		s.writeError(w, "chat is currently being processed", http.StatusConflict)
		return
	}

	var newMsg model.Message
	if err := json.NewDecoder(r.Body).Decode(&newMsg); err != nil {
		s.writeError(w, "invalid body", http.StatusBadRequest)
		return
	}

	chat, err := storage.GetChat(title)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusNotFound)
		return
	}

	insertMode := s.getMode()
	if s.getMode() == "readonly" {
		if !isReadonlyAskUserInsert(chat, idx, &newMsg) {
			s.writeError(w, "readonly mode", http.StatusForbidden)
			return
		}
		insertMode = "writable"
	}

	errors, err := cont.InsertMessage(chat, idx, &newMsg, insertMode)
	if err != nil {
		s.writeError(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := storage.SaveChat(chat); err != nil {
		s.writeError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if errors != nil {
		s.writeJSON(w, map[string]any{"ok": true, "errors": errors})
	} else {
		s.writeJSON(w, map[string]bool{"ok": true})
	}
}

func isReadonlyAskUserInsert(chat *model.Chat, idx int, msg *model.Message) bool {
	if chat == nil || msg == nil || idx != len(chat.Messages) || len(chat.Messages) == 0 {
		return false
	}
	if msg.Role != "tool" || msg.Name != "ask_user" || msg.ToolCallID == "" || !msg.SendToServer {
		return false
	}

	origIdx := len(chat.Messages) - 1
	for origIdx >= 0 && chat.Messages[origIdx].Role == "tool" {
		if chat.Messages[origIdx].ToolCallID == msg.ToolCallID {
			return false
		}
		origIdx--
	}
	if origIdx < 0 || chat.Messages[origIdx].Role != "assistant" {
		return false
	}

	for _, tc := range chat.Messages[origIdx].ToolCalls {
		if tc.ID == msg.ToolCallID && tc.Function.Name == "ask_user" {
			return true
		}
	}
	return false
}

func describeServerLastMessage(chat *model.Chat) string {
	if chat == nil || len(chat.Messages) == 0 {
		return "none"
	}
	return describeServerMessage(chat, len(chat.Messages)-1)
}

func describeServerMessage(chat *model.Chat, idx int) string {
	if chat == nil || idx < 0 || idx >= len(chat.Messages) {
		return "none"
	}
	msg := chat.Messages[idx]
	return fmt.Sprintf("idx=%d role=%s content_len=%d reasoning_len=%d tool_calls=%d tool_call_id=%q name=%q send=%v approved=%v", idx, msg.Role, len(msg.Content), len(msg.ReasoningContent), len(msg.ToolCalls), msg.ToolCallID, msg.Name, msg.SendToServer, msg.Approved)
}

// staticMimeTypes covers asset extensions that neither the OS mime
// table (Windows registry) nor Go's builtin table knows — verified for
// .woff2, which otherwise falls through to content sniffing and comes
// out as application/octet-stream. Fonts load same-origin either way,
// but serving the proper type keeps devtools and caches honest.
var staticMimeTypes = map[string]string{
	".woff2": "font/woff2",
	".woff":  "font/woff",
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == "/" {
		path = "web/index.html"
	} else {
		path = path[1:]
	}

	if path == "web/index.html" && s.indexHTML != nil {
		s.writeStatic(w, r, path, "text/html; charset=utf-8", s.indexHTML)
		return
	}

	data, err := fs.ReadFile(s.staticFS, path)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	ext := filepath.Ext(r.URL.Path)
	contentType := mime.TypeByExtension(ext)
	if contentType == "" {
		contentType = staticMimeTypes[ext]
	}
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	s.writeStatic(w, r, path, contentType, data)
}

func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(s.staticFS, "assets/favicon.ico")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s.writeStatic(w, r, "assets/favicon.ico", "image/x-icon", data)
}

// writeStatic serves an immutable embedded asset with ETag revalidation
// (RFC 7232 conditional GET). Cache-Control: no-cache lets the browser
// store the asset but forces every reuse through a conditional request,
// so an unchanged asset costs one tiny 304 round-trip instead of a full
// re-download, while a rebuilt binary (new content, new MD5) is picked
// up immediately — safe because asset URLs are not fingerprinted.
func (s *Server) writeStatic(w http.ResponseWriter, r *http.Request, key, contentType string, data []byte) {
	etag := s.etagFor(key, data)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Write(data)
}

// etagFor returns the quoted ETag for a static asset, hashing data with
// MD5 on its first request and memoizing the digest per key afterwards.
// The asset bytes are embedded (frozen at build time), so the one-time
// lazy hash is valid for the whole process lifetime: warm requests pay a
// map lookup, cold ones a single MD5 pass. Concurrent first requests for
// the same key may each hash and race the Store; the data is identical,
// so the winner is indistinguishable.
func (s *Server) etagFor(key string, data []byte) string {
	if v, ok := s.etags.Load(key); ok {
		return v.(string)
	}
	sum := md5.Sum(data)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	s.etags.Store(key, etag)
	return etag
}

// etagMatches implements the If-None-Match comparison of RFC 7232 §2.3
// against an ETag this server generated itself. The weak comparison is
// used (W/ prefixes ignored): for byte-immutable embedded assets a weak
// match always implies byte equality, so serving 304 is safe. The header
// may carry a comma-separated list of candidate tags, or "*" which
// matches any current representation.
func etagMatches(ifNoneMatch, etag string) bool {
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}
	etag = strings.TrimPrefix(etag, "W/")
	for _, cand := range strings.Split(ifNoneMatch, ",") {
		cand = strings.TrimPrefix(strings.TrimSpace(cand), "W/")
		if cand == etag {
			return true
		}
	}
	return false
}
