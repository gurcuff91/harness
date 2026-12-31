package rpc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/agent/memory"
	"github.com/gurcuff91/harness/agent/profiles"
	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/agent/tools"
	colleaguech "github.com/gurcuff91/harness/channels/colleague"
	slackch "github.com/gurcuff91/harness/channels/slack"
	telegramch "github.com/gurcuff91/harness/channels/telegram"
	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/version"
	"github.com/gurcuff91/harness/mcp"
)

// coreOps are `initialize` and the agent/* operations.
func coreOps() []Op {
	return []Op{
		Define("initialize", "Starts the connection: checks the protocol version and builds the agent from the configuration. Must be the first request, once.", opInitialize),
		Define("agent/register_tool", "Registers a tool implemented by the client, for every session opened from now on.", opRegisterTool),
		Define("agent/register_profile", "Registers (or replaces) a profile; sessions bound to it pick it up at their next turn.", opRegisterProfile),
		Define("agent/unregister_profile", "Removes a profile; bound sessions keep the name and lose its directives and tools.", opUnregisterProfile),
		Define("agent/profiles", "Lists the registered profile names.", opProfiles),
		Define("agent/active_sessions", "Lists the ids of the sessions open in this process.", opActiveSessions),
		Define("agent/mcp_status", "Reports the connection state of each configured MCP server.", opMCPStatus),
		afterReply(Define("agent/shutdown", "Replies, then closes every session and the agent and exits.", opShutdown), (*Server).requestStop),
	}
}

func opInitialize(_ context.Context, s *Server, p InitializeParams) (InitializeResult, error) {
	// Received (the reading goroutine) already moved new → initializing when
	// this request arrived; a second `initialize` finds it ready or busy.
	s.mu.Lock()
	if s.state == stateReady || s.initBuilding {
		s.mu.Unlock()
		return InitializeResult{}, rpcErr("conflict", "already initialized")
	}
	s.initBuilding = true
	s.state = stateInitializing
	s.mu.Unlock()

	a, chans, err := s.buildAgent(p.Config)
	if err != nil {
		// The settings and credentials stores are process-global and cannot be
		// swapped once registered: a failure after that point cannot be retried
		// with another configuration, so the process ends right after replying.
		// A failure before any registration stays retryable.
		if s.committedToStores() {
			je := rpcError(err)
			je.After = s.stop
			return InitializeResult{}, je
		}
		s.mu.Lock()
		s.state = stateNew // a failed initialize can be retried
		s.initBuilding = false
		s.mu.Unlock()
		return InitializeResult{}, err
	}
	s.mu.Lock()
	s.agent, s.admin, s.state = a, a.Admin(), stateReady
	s.initBuilding = false
	s.mu.Unlock()
	return InitializeResult{
		ProtocolVersion: ProtocolVersion,
		HarnessVersion:  version.Version,
		Capabilities:    Capabilities{Channels: chans},
	}, nil
}

// kindOf validates a KindConfig against the allowed kinds; def is the kind of
// an omitted field, and pathKinds the ones that take a path.
func kindOf(field string, k *KindConfig, def string, allowed, pathKinds []string) (string, string, error) {
	if k == nil {
		return def, "", nil
	}
	kind := k.Kind
	if kind == "" {
		kind = def
	}
	ok := false
	for _, a := range allowed {
		ok = ok || a == kind
	}
	if !ok {
		return "", "", invalidParams("config.%s.kind %q is not one of: %s", field, k.Kind, strings.Join(allowed, ", "))
	}
	if k.Path != "" {
		has := false
		for _, a := range pathKinds {
			has = has || a == kind
		}
		if !has {
			return "", "", invalidParams("config.%s.path is not accepted by kind %q", field, kind)
		}
	}
	return kind, k.Path, nil
}

// buildAgent turns the configuration into a running agent. The stores it
// opens belong to the agent (Close releases them); on failure nothing is left
// open.
func (s *Server) buildAgent(cfg Config) (*agent.Agent, []string, error) {
	// Validate everything before opening anything.
	storeKind, storePath, err := kindOf("store", cfg.Store, "file", []string{"file", "ephemeral"}, []string{"file"})
	if err != nil {
		return nil, nil, err
	}
	memKind, memPath, err := kindOf("memory", cfg.Memory, "", []string{"sqlite", "client"}, []string{"sqlite"})
	if err != nil {
		return nil, nil, err
	}
	settingsKind, settingsPath, err := kindOf("settings", cfg.Settings, "file", configKinds, []string{"file"})
	if err != nil {
		return nil, nil, err
	}
	credsKind, credsPath, err := kindOf("credentials", cfg.Credentials, "file", configKinds, []string{"file"})
	if err != nil {
		return nil, nil, err
	}
	resKind := "" // omitted: nothing is discovered
	if cfg.Resources != nil && cfg.Resources.Kind != "" {
		resKind = cfg.Resources.Kind
		if resKind != "file" && resKind != "client" {
			return nil, nil, invalidParams("config.resources.kind %q is not one of: file, client", cfg.Resources.Kind)
		}
	}
	if cfg.ThinkingLevel != "" && !validThinking(cfg.ThinkingLevel) {
		return nil, nil, invalidParams("config.thinking_level %q is not one of: off, low, medium, high, xhigh", cfg.ThinkingLevel)
	}
	for name, srv := range cfg.MCPServers {
		if err := srv.Validate(); err != nil {
			return nil, nil, errInvalid("config.mcp_servers.%s: %v", name, err)
		}
	}
	chans, names, err := buildChannels(cfg.Channels)
	if err != nil {
		return nil, nil, err
	}
	toolList, err := s.bridgeTools(cfg.Tools)
	if err != nil {
		return nil, nil, err
	}
	profs := make(map[string]profiles.Profile, len(cfg.Profiles))
	for name, pc := range cfg.Profiles {
		pr, err := s.profileOf(name, pc)
		if err != nil {
			return nil, nil, err
		}
		profs[name] = pr
	}

	// Everything is valid: the process-global stores are registered now, BEFORE
	// the agent is built (building it reads settings, and a client store is
	// asked for them while `initialize` is still pending).
	if err := s.registerConfigStores(settingsKind, settingsPath, credsKind, credsPath); err != nil {
		return nil, nil, err
	}

	opts := agent.AgentOptions{
		ThinkingLevel:   cfg.ThinkingLevel,
		SystemPrompt:    cfg.SystemPrompt,
		Directives:      cfg.Directives,
		MaxIterations:   cfg.MaxIterations,
		MaxTokens:       cfg.MaxTokens,
		Profiles:        profs,
		Tools:           toolList,
		DisallowedTools: cfg.DisallowedTools,
		MCPServers:      cfg.MCPServers,
		EnableScheduler: cfg.EnableScheduler,
		EnableWebSearch: cfg.EnableWebSearch,
		EnableAsk:       cfg.EnableAsk,
		Terminal:        cfg.Terminal,
		Channels:        chans,
	}
	var closers []func()
	fail := func(err error) (*agent.Agent, []string, error) {
		for _, c := range closers {
			c()
		}
		return nil, nil, err
	}
	switch storeKind {
	case "ephemeral":
		opts.Store = store.NewInMemoryStore()
	default:
		fs, err := store.NewFileStore(storePath)
		if err != nil {
			return fail(errInvalid("config.store: %v", err))
		}
		opts.Store = fs
		closers = append(closers, func() { fs.Close() })
	}
	switch memKind {
	case "client":
		// Per agent, nothing global: the agent owns it and its Close is a no-op.
		opts.Memory = clientMemory{conn: s.conn, timeout: clientStoreTimeout, logger: s.logger}
	case "sqlite":
		m, err := memory.OpenSQLite(memPath)
		if err != nil {
			return fail(errInvalid("config.memory: %v", err))
		}
		opts.Memory = m
		closers = append(closers, func() { m.Close() })
	}
	// Omitted = discover nothing, exactly as agent.New does; "file" reads the
	// project's AGENTS.md, SYSTEM.md and skills from each session's cwd, "client"
	// asks the client (resources/load).
	switch resKind {
	case "file":
		opts.ResourceLoader = resources.File()
	case "client":
		opts.ResourceLoader = clientResources{conn: s.conn, timeout: clientStoreTimeout, logger: s.logger}
	}
	return agent.New(opts), names, nil
}

func validThinking(l string) bool {
	switch l {
	case "off", "low", "medium", "high", "xhigh":
		return true
	}
	return false
}

// channelOptions reads the options of one channel: only the names in allowed
// (with their JSON type checked) are accepted; anything else is an `invalid`
// error naming the channel and the option, never ignored (a typo would
// otherwise turn a feature off without a word).
func channelOptions(c ChannelConfig, allowed map[string]string) (map[string]any, error) {
	for k, v := range c.Options {
		kind, ok := allowed[k]
		if !ok {
			names := make([]string, 0, len(allowed))
			for n := range allowed {
				names = append(names, n)
			}
			sort.Strings(names)
			have := "it has no options"
			if len(names) > 0 {
				have = "its options: " + strings.Join(names, ", ")
			}
			return nil, invalidParams("config.channels: %s has no option %q (%s)", c.Type, k, have)
		}
		if kind == "bool" {
			if _, isBool := v.(bool); !isBool {
				return nil, invalidParams("config.channels: %s option %q must be true or false, not %v", c.Type, k, v)
			}
		}
	}
	return c.Options, nil
}

// buildChannels registers the channels asked for, with the credentials the CLI
// reads (a Slack login, a Telegram token): one whose credentials are missing is
// an `invalid` error naming it. The same type twice is an error too (two
// entries with different options would be ambiguous).
func buildChannels(cfgs []ChannelConfig) ([]agent.Channel, []string, error) {
	var out []agent.Channel
	var got []string
	seen := map[string]bool{}
	for _, c := range cfgs {
		n := c.Type
		if seen[n] {
			return nil, nil, invalidParams("config.channels: %q appears twice", n)
		}
		seen[n] = true
		switch n {
		case "colleagues":
			opts, err := channelOptions(c, map[string]string{"auto_join": "bool"})
			if err != nil {
				return nil, nil, err
			}
			var copts []colleaguech.Option
			if auto, _ := opts["auto_join"].(bool); auto {
				copts = append(copts, colleaguech.WithAutoJoin())
			}
			out = append(out, colleaguech.New(copts...))
		case "slack":
			if _, err := channelOptions(c, nil); err != nil {
				return nil, nil, err
			}
			creds, err := slackch.LoadCredentials()
			if err != nil || creds == nil || creds.Workspace == "" || creds.XoxC == "" {
				return nil, nil, errInvalid("config.channels: slack is not available: no Slack login (run harness slack login)")
			}
			out = append(out, slackch.New(creds.Workspace, creds.XoxC, creds.XoxD))
		case "telegram":
			if _, err := channelOptions(c, nil); err != nil {
				return nil, nil, err
			}
			token := telegramch.ResolveToken("")
			if token == "" {
				return nil, nil, errInvalid("config.channels: telegram is not available: no bot token (set %s or run harness telegram token)", telegramch.TokenEnv)
			}
			out = append(out, telegramch.New(token))
		default:
			return nil, nil, invalidParams("config.channels: unknown channel type %q (allowed: slack, telegram, colleagues)", n)
		}
		got = append(got, n)
	}
	if got == nil {
		got = []string{}
	}
	return out, got, nil
}

// profileOf builds a profile whose tools are bridged to the client.
func (s *Server) profileOf(name string, pc ProfileConfig) (profiles.Profile, error) {
	if strings.TrimSpace(name) == "" {
		return profiles.Profile{}, errInvalid("a profile needs a name")
	}
	ts, err := s.bridgeTools(pc.Tools)
	if err != nil {
		return profiles.Profile{}, fmt.Errorf("profile %q: %w", name, err)
	}
	pr := profiles.Profile{Directives: pc.Directives}
	if len(ts) > 0 {
		pr.Tools = func() []tools.Tool { return ts }
	}
	return pr, nil
}

// RegisterToolParams are the params of agent/register_tool.
type RegisterToolParams struct {
	Tool ToolDecl `json:"tool"`
}

func opRegisterTool(_ context.Context, s *Server, p RegisterToolParams) (Empty, error) {
	if err := validateToolDecl(p.Tool); err != nil {
		return Empty{}, err
	}
	s.Agent().RegisterTool(s.bridgeTool(p.Tool))
	return Empty{}, nil
}

// RegisterProfileParams are the params of agent/register_profile.
type RegisterProfileParams struct {
	Name    string        `json:"name"`
	Profile ProfileConfig `json:"profile"`
}

func opRegisterProfile(_ context.Context, s *Server, p RegisterProfileParams) (Empty, error) {
	pr, err := s.profileOf(p.Name, p.Profile)
	if err != nil {
		return Empty{}, err
	}
	if err := s.Agent().RegisterProfile(p.Name, pr); err != nil {
		return Empty{}, errInvalid("%v", err)
	}
	return Empty{}, nil
}

// ProfileNameParams are the params of agent/unregister_profile.
type ProfileNameParams struct {
	Name string `json:"name"`
}

func opUnregisterProfile(_ context.Context, s *Server, p ProfileNameParams) (Empty, error) {
	s.Agent().UnregisterProfile(p.Name)
	return Empty{}, nil
}

// NamesResult is the result of agent/profiles.
type NamesResult struct {
	Names []string `json:"names"`
}

func opProfiles(_ context.Context, s *Server, _ Empty) (NamesResult, error) {
	n := s.Agent().ProfileNames()
	if n == nil {
		n = []string{}
	}
	sort.Strings(n)
	return NamesResult{Names: n}, nil
}

// IDsResult is the result of agent/active_sessions.
type IDsResult struct {
	IDs []string `json:"ids"`
}

func opActiveSessions(_ context.Context, s *Server, _ Empty) (IDsResult, error) {
	ids := s.Agent().ActiveSessions()
	if ids == nil {
		ids = []string{}
	}
	return IDsResult{IDs: ids}, nil
}

// MCPStatusResult is the result of agent/mcp_status.
type MCPStatusResult struct {
	Statuses []mcp.Status `json:"statuses"`
}

func opMCPStatus(_ context.Context, s *Server, _ Empty) (MCPStatusResult, error) {
	st := s.Agent().MCPStatuses()
	if st == nil {
		st = []mcp.Status{}
	}
	return MCPStatusResult{Statuses: st}, nil
}

func opShutdown(_ context.Context, _ *Server, _ Empty) (Empty, error) { return Empty{}, nil }

// configKinds are the kinds of the settings and credentials fields.
var configKinds = []string{"file", "ephemeral", "client"}

// registerSettingsStore and registerCredentialsStore are what registers the
// process-global stores (tests replace them: the real ones refuse once the
// process has read its settings).
var (
	registerSettingsStore    = agent.SetSettingsStore
	registerCredentialsStore = agent.SetCredentialsStore
)

// registerConfigStores registers the settings and credentials stores the
// configuration chose. "file" without a path leaves the process default
// (~/.harness files) alone. Both stores are built before either is
// registered, so a bad path registers nothing. Once one is registered the
// connection is committed to it (see opInitialize).
func (s *Server) registerConfigStores(settingsKind, settingsPath, credsKind, credsPath string) error {
	ss, err := s.configStore("settings", settingsKind, settingsPath)
	if err != nil {
		return err
	}
	cs, err := s.configStore("credentials", credsKind, credsPath)
	if err != nil {
		return err
	}
	if ss != nil {
		if err := registerSettingsStore(ss); err != nil {
			return storeRegistrationError("settings", err)
		}
		s.markStoresRegistered()
	}
	if cs != nil {
		if err := registerCredentialsStore(cs); err != nil {
			return storeRegistrationError("credentials", err)
		}
		s.markStoresRegistered()
	}
	// A client store is asked once now: the managers read settings leniently, so
	// without this a client that never answers would start an agent on empty
	// settings instead of failing initialize.
	for _, st := range []configstore.SettingsStore{ss, cs} {
		if p, ok := st.(*clientStore); ok {
			if err := p.probe(); err != nil {
				return err
			}
		}
	}
	return nil
}

// configStore builds the store of one domain; nil means "leave the process
// default". The two ports have the same method set, so one value serves both.
func (s *Server) configStore(domain, kind, path string) (configstore.SettingsStore, error) {
	switch kind {
	case "client":
		return newClientStore(s.conn, domain, s.logger), nil
	case "ephemeral":
		return configstore.NewInMemoryStore(), nil
	}
	if path == "" {
		return nil, nil
	}
	fs, err := configstore.NewFileStore(path, 0600)
	if err != nil {
		return nil, errInvalid("config.%s: %v", domain, err)
	}
	return fs, nil
}

func storeRegistrationError(domain string, err error) error {
	if errors.Is(err, configstore.ErrAlreadyInitialized) {
		return rpcErr("conflict", "a %s store was already in use in this process; it must be registered before anything reads %s", domain, domain)
	}
	return errInvalid("config.%s: %v", domain, err)
}

func (s *Server) markStoresRegistered() {
	s.mu.Lock()
	s.storesRegistered = true
	s.mu.Unlock()
}

// committedToStores reports whether a process-global store was registered.
func (s *Server) committedToStores() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.storesRegistered
}
