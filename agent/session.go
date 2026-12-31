package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/agent/tools"
	"github.com/gurcuff91/harness/internal/config"
	"github.com/gurcuff91/harness/internal/providers"
	"github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// ── Session ─────────────────────────────────────────────────────────────

// Session is one conversation. It owns:
//   - store: the *store.Session handle — working set in memory, durable via the port
//   - provider + modelID: the LLM for this session (mutable via SwitchModel)
//   - tools: cloned registry with read_skill injected
//   - systemPrompt: built once at creation, immutable
//   - stats: accumulated token usage + cost (always calculated)
//
// All Prompt() calls are serialized via mu.
type Session struct {
	id  string
	cwd string
	// name is the display name, lock-free like modelStr: Rename writes it
	// and a channel reads it from its own goroutine (agent.SessionName, the
	// colleague ping), so a plain string field would be a data race.
	name atomic.Value // string
	// createdAt is write-once at construction (never reassigned afterward,
	// unlike name/thinkingLvl) — safe to read from ANYWHERE, including from
	// inside a tool executor goroutine while promptSync holds s.mu for the
	// whole turn (see SessionInfo's doc comment / the Model()
	// lock-free precedent this mirrors: taking s.mu from inside a tool
	// deadlocks instantly, no timeout, no error).
	createdAt time.Time

	// Dependencies
	agent        *Agent // owning agent — used to unregister on Close (may be nil in tests)
	store        *store.Session
	provider     providers.Provider
	modelID      string
	thinkingLvl  string
	tools        *tools.Registry
	systemPrompt string

	// The summary at the iteration limit holds its tool events here until it has
	// text (see emitTool). Only used by the turn's goroutine, under mu.
	holdTools bool
	holdAll   bool // hold them also after the text: a kept question follows
	heldTools []types.Event

	// Pending reconfiguration (Agent.reconfigureSession): a new prompt/tool
	// set, swapped in by promptSync at the start of the NEXT turn — never
	// mid-turn, since promptSync holds s.mu for the whole turn. Guarded by
	// reconfMu (not s.mu) so it can be queued from anywhere, including while
	// a turn is running. systemPromptVal mirrors systemPrompt lock-free.
	reconfMu        sync.Mutex
	pendingReconfig *sessionReconfig
	systemPromptVal atomic.Value // string
	toolsVal        atomic.Value // *tools.Registry — lock-free mirror of tools
	// hasMemory mirrors Agent.memStore != nil — the same condition that gates
	// the "## Memory" block in buildSystemPrompt. Feeds the compaction
	// checkpoint's reminder (see buildCompactionCheckpoint/
	// memoryCompactionReminder): right after compaction the model's nearest
	// context is a dense summary, not the system prompt, so a reminder that
	// persistent memory is available is easy to lose track of exactly when
	// "lack context about earlier work" is most likely to be true.
	hasMemory bool

	// Stats — accumulated over the session lifetime
	stats           types.SessionStats
	lastInputTokens int // last turn input tokens — used to compute ContextUsage
	// countedMsgs is how many messages the request lastInputTokens counted
	// carried (0 = unknown) — the boundary for estimateInputTokens' delta.
	// sentMsgs is the message count of the request currently in flight;
	// updateStats promotes it to countedMsgs when its usage arrives.
	countedMsgs   int
	sentMsgs      int
	contextWindow int // from model meta, updated on SwitchModel
	pricing       modelPricing

	// pendingDelegatedCost accumulates token/cost accounting handed back by
	// delegated executions (a Subagent call, or Fetch's prompt-condensing
	// sub-agent) — see addDelegatedCost's doc comment for what this
	// represents and why it exists. Stored as atomics (Int64 cents-of-a-
	// millionth-of-a-dollar for the float-valued CostUSD; plain Int64 for
	// token counts) so addDelegatedCost is entirely lock-free: same reasoning
	// as modelStr above — it's called from a Subagent/Fetch tool's executor,
	// which runs INSIDE a turn while promptSync holds s.mu for the whole
	// turn (including parallel tool execution), so taking s.mu there would
	// deadlock exactly like the bug Model() was fixed for (see
	// modelStr's comment, and the subagent-timeout-background project
	// memory). updateStats (which DOES run under s.mu, on the main turn
	// goroutine, never inside a tool) drains and folds this into s.stats on
	// the very next turn — see its own comment for the drain.
	pendingDelegatedInput      atomic.Int64
	pendingDelegatedOutput     atomic.Int64
	pendingDelegatedCacheRead  atomic.Int64
	pendingDelegatedCacheWrite atomic.Int64
	pendingDelegatedCostMicros atomic.Int64 // CostUSD * 1_000_000, to keep this an integer-only atomic

	// Context breakdown lens — set once at construction, never mutated.
	// Byte lengths; ContextBreakdown() divides by the active provider's
	// chars-per-token at query time (Anthropic=6, OpenAI=4).
	sysPromptLen atomic.Int64 // full system prompt byte length
	toolsLen     atomic.Int64 // total JSON byte length of all tool schemas

	handler Handler
	// watchers fans events out to Watch observers (see watch.go).
	watchers watchSet

	// Skills
	skills    []resources.Skill
	readSkill func(string) (content string, dir string, err error)

	mu            sync.Mutex
	maxIterations int
	maxTokens     int

	// maxIterationsVal mirrors maxIterations for lock-free reads, same exact
	// reasoning as modelStr/thinkingStr/statsSnapshot below: server.go's
	// GET /api/sessions/{id}/info (and /{id}) handlers used to read this
	// through Meta()/MaxIterations(), which either takes s.mu directly or
	// (for MaxIterations() specifically) read the plain s.maxIterations
	// field with NO lock at all — a genuine data race under Go's memory
	// model, since SetMaxIterations writes it under s.mu. Written under
	// s.mu in newSession (initial) and SetMaxIterations (on override), read
	// lock-free by MaxIterations(). atomic.Int64 (not atomic.Value)
	// since it's already a plain int — no boxing needed.
	maxIterationsVal atomic.Int64

	// modelFallback is set when the session was reopened on a different model
	// than the one it was saved with (see ModelFallback). Written once in
	// ResumeSession/ForkSession before the session is reachable, never again —
	// so reading it needs no lock.
	modelFallback *ModelFallback

	// missingProfiles: the profiles the session is bound to that were not
	// registered at its last open/reconfigure (see MissingProfiles). Lock-free:
	// read by API handlers while a turn may be running.
	missingProfiles atomic.Value // []string
	// ownDirectives: the text given with SessionWithDirectives, kept so a live
	// reconfiguration (a profile registered or removed) does not drop it. Never
	// persisted; set once when the session opens.
	ownDirectives []string

	// modelStr is the session's active "provider/model" string, stored in an
	// atomic.Value so it can be read lock-free from Model(). The value
	// is written under s.mu (in newSession and SwitchModel — the same lock
	// that guards the individual provider/modelID fields) but reads from
	// Model() don't need s.mu at all, which is the whole point:
	// Model() is called by the Subagent tool's executor, which runs
	// INSIDE a turn (promptSync holds s.mu for the entire turn, including
	// tool execution), so taking s.mu there would deadlock. atomic.Value gives
	// us a safe, consistent snapshot without any lock contention.
	modelStr atomic.Value // string

	// turnOrigin is the origin of the turn running now (set from its prompt
	// echo, cleared at turn_end), lock-free for the same reason as modelStr:
	// the Schedule tool reads it from inside the turn.
	turnOrigin atomic.Value // types.Origin

	// thinkingStr mirrors modelStr's exact reasoning, for the exact same
	// reason: SessionInfo's tool executor needs to read the CURRENT
	// thinking level from inside a tool call (promptSync holds s.mu for the
	// whole turn), so a lock-free snapshot is required — reading
	// s.thinkingLvl directly would be a data race, and taking s.mu to read
	// it safely would deadlock. Written under s.mu in newSession and
	// SwitchThinking (the same lock that guards thinkingLvl itself).
	thinkingStr atomic.Value // string

	// statsSnapshot mirrors modelStr/thinkingStr's exact reasoning, for
	// s.stats (accumulated tokens/cost/context usage): SessionInfo's tool
	// executor needs to read the CURRENT stats from inside a tool call
	// (promptSync holds s.mu for the whole turn), so a lock-free snapshot is
	// required — s.stats itself is only ever safe to read under s.mu.
	// Refreshed via snapshotStatsLocked (caller must hold s.mu) at every
	// point s.stats mutates: newSession (initial), updateStats (every
	// turn), drainPendingDelegatedCost's callers, compactWithTarget (after
	// resetting ContextUsage), and Reset. May lag by up to one turn behind
	// pending delegated cost (Subagent/Fetch) not yet drained — the same
	// staleness window Stats()/Meta() already have for any concurrent
	// reader, not a new one introduced by this snapshot.
	statsSnapshot atomic.Value // types.SessionStats

	// providerNameVal/lastInputTokensVal/contextWindowVal mirror
	// modelStr/maxIterationsVal's exact reasoning, for the three fields
	// ContextBreakdown() reads — found and fixed as a follow-up bug report
	// against GET /api/sessions/{id}/context (the same "documented as a
	// fast read-only snapshot, actually blocks for a whole turn" class as
	// Meta()'s own fix): ContextBreakdown() used to take s.mu just to read
	// s.provider.Name()/s.lastInputTokens/s.contextWindow, and none of the
	// three had a lock-free twin at all, unlike modelStr/thinkingStr/
	// statsSnapshot/maxIterationsVal. Written under s.mu at every point the
	// guarded field mutates (newSession/restore, loadModelMeta —called from
	// both newSession and SwitchModel—, compactWithTarget, updateStats),
	// read lock-free by ContextBreakdown(). providerNameVal is an
	// atomic.Value (string, like modelStr) since a provider's Name() is a
	// string; lastInputTokensVal/contextWindowVal are atomic.Int64 (already
	// plain ints — no boxing needed, same as maxIterationsVal).
	providerNameVal    atomic.Value // string
	lastInputTokensVal atomic.Int64
	contextWindowVal   atomic.Int64

	// Follow-up prompts — separate mutex to avoid deadlock with mu
	followMu      sync.Mutex
	followCond    *sync.Cond // signals when the queue drains (busy → false); lazily created
	followUps     []followUp
	busy          bool
	followCtx     context.Context
	currentCancel context.CancelFunc // cancel the currently executing turn

	// channels are the external conversations this handle listens to (nil =
	// none); set once by attachChannels before the session is registered.
	channels *sessionChannels

	// lifeCtx lives exactly as long as the session handle: Close cancels it.
	// Sub-agents run on a context derived from it (never from a turn's), so
	// they outlive the turn that launched them but not the session. nil only
	// for a bare &Session{} built by a test. closed is set (under followMu)
	// before lifeCancel, so Prompt can refuse once Close began. subs is the
	// live sub-agent registry (session_subagents.go).
	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	closed     bool
	subs       subagentSet
	// tasks is the registry of live background tasks (session_tasks.go): Bash
	// commands run with background:true, killed when the session closes.
	tasks taskSet
}

type followUp struct {
	text   string
	images []types.ImageData
	origin types.Origin // where the prompt came from (kind + attributes); default kind "user"
	// displayText, when non-empty, is what EventReceivedPrompt/EventFollowUpStart
	// echo to frontends INSTEAD of text — see PromptWithDisplayText's doc
	// comment. The model always sees the full `text`; this only affects what
	// gets echoed back to a human.
	displayText string
	// done, when non-nil, receives the turn's final text (or error) once this
	// specific prompt finishes — used by PromptSync. nil for fire-and-forget.
	done chan promptResult
	// queuedAt is when the prompt arrived (UTC), for QueuedPrompts.
	queuedAt time.Time
}

// QueuedPrompt is one prompt waiting behind the running turn (see
// Session.QueuedPrompts). It lives in the types package, which every client
// shares; this is the same type.
type QueuedPrompt = types.QueuedPrompt

// ── Prompt options ────────────────────────────────────────────────────────────

// Origin constants tag where a prompt came from, so frontends can render it
// distinctly (e.g. a scheduled prompt with a clock icon).
const (
	OriginUser = "user"
)

// autoCompactThreshold is the fraction of the context window at which the
// ReAct loop compacts automatically. 0.95 (not a tighter 0.98) leaves a ~5%
// headroom cushion: a single iteration can jump usage by more than 2% in one
// step (a large model response plus several parallel tool results all land at
// once), so a 2% margin could let the NEXT request cross 100% before the
// check runs again — the exact "prompt is too long" overflow seen in the
// field. Checked at the TOP of every iteration (not just after tool results),
// so a turn resuming an already-near-full session compacts BEFORE its first
// request, not after it has already overflowed.
const autoCompactThreshold = 0.95

// PromptOption configures a Prompt / PromptAndWait call.
type PromptOption func(*promptConfig)

type promptConfig struct {
	images      []types.ImageData
	origin      types.Origin
	displayText string
}

// PromptWithImages attaches images to the prompt (vision requests).
func PromptWithImages(images ...types.ImageData) PromptOption {
	return func(c *promptConfig) { c.images = append(c.images, images...) }
}

// PromptWithDisplayText overrides what EventReceivedPrompt/EventFollowUpStart
// echo to frontends, WITHOUT changing what the model actually receives (the
// full `text` argument to Prompt/PromptAndWait is unaffected — this only
// controls the human-facing echo). Built for server.go's generic
// "skill:<name>" command handler: the actual prompt sent to the model is the
// skill's full content (location note + entire SKILL.md body, which can be
// large) plus the user's own text, but a human watching the frontend only
// needs to see "Skill: <name> <their own text>", never the whole skill body
// scrolling past. Left unset (the default), the echo is `text` itself —
// today's behavior for every other caller.
func PromptWithDisplayText(text string) PromptOption {
	return func(c *promptConfig) { c.displayText = text }
}

// OriginAttr is one named attribute of a prompt's origin (see types.Origin).
type OriginAttr struct{ Name, Value string }

// Attr builds an OriginAttr: PromptWithOrigin("slack", Attr("conversation",
// "C1"), Attr("thread", "1.2")).
func Attr(name, value string) OriginAttr { return OriginAttr{Name: name, Value: value} }

// PromptWithOriginUser tags the prompt as user-originated (the default).
func PromptWithOriginUser() PromptOption {
	return func(c *promptConfig) { c.origin = types.Origin{Kind: OriginUser} }
}

// PromptWithOrigin says where the prompt came from: a kind — a plain word, a
// frontend's ("acp", "slack"), an SDK consumer's own ("kaiban"), or the
// built-in OriginUser — and named attributes for everything else (Slack: the
// conversation, the thread, the sender). It is stored with the message, echoed
// on EventReceivedPrompt/EventFollowUpStart, and what the model reads as the
// prompt's <origin type="<kind>" …> envelope. An empty kind keeps the default
// (OriginUser); an attribute with an empty name or value is not set. What is
// stored is what the model reads: a key that is not types.ValidOriginKey is
// dropped, values lose control characters and are capped at 200 (cleanOrigin).
func PromptWithOrigin(kind string, attrs ...OriginAttr) PromptOption {
	return func(c *promptConfig) {
		if kind == "" {
			return
		}
		o := types.Origin{Kind: kind}
		for _, a := range attrs {
			if a.Name != "" {
				o = o.With(a.Name, a.Value)
			}
		}
		c.origin = o
	}
}

// OriginAttrsFrom turns an API's origin_attrs object into OriginAttrs, in key
// order (an HTTP or RPC request carries the origin as a kind plus attributes).
func OriginAttrsFrom(m map[string]string) []OriginAttr {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]OriginAttr, 0, len(keys))
	for _, k := range keys {
		out = append(out, Attr(k, m[k]))
	}
	return out
}

// PromptWithOriginValue is PromptWithOrigin for a caller that already holds a
// whole origin (a channel's delivery, a schedule's recorded origin). A zero
// origin keeps the default.
func PromptWithOriginValue(o types.Origin) PromptOption {
	return func(c *promptConfig) {
		if o.Kind != "" {
			c.origin = o.Copy()
		}
	}
}

func buildPromptConfig(opts []PromptOption) promptConfig {
	c := promptConfig{origin: types.Origin{Kind: OriginUser}}
	for _, opt := range opts {
		opt(&c)
	}
	// Every entry (SDK, HTTP, RPC, channels, schedules, sub-agents, tasks) ends
	// here: what is stored and echoed is what the model will read.
	c.origin = cleanOrigin(c.origin)
	if c.origin.Kind == "" {
		c.origin.Kind = OriginUser
	}
	return c
}

type promptResult struct {
	text string
	err  error
}

// modelPricing holds per-million-token rates for cost calculation.
type modelPricing struct {
	InputPrice  float64
	OutputPrice float64
	CacheRead   float64
	CacheWrite  float64
}

// ── Constructor (called by Agent.NewSession) ───────────────────────────

func newSession(storeInst *store.Session,
	provider providers.Provider, modelID, thinkingLvl string,
	toolReg *tools.Registry, tl toolLens, systemPrompt string, pl promptLens,
	maxIterations, maxTokens int,
	skills []resources.Skill, readSkill func(string) (content string, dir string, err error),
	hasMemory bool) *Session {

	meta := storeInst.Meta()
	s := &Session{
		id:            meta.ID,
		cwd:           meta.CWD,
		createdAt:     meta.CreatedAt,
		store:         storeInst,
		provider:      provider,
		modelID:       modelID,
		thinkingLvl:   thinkingLvl,
		tools:         toolReg,
		systemPrompt:  systemPrompt,
		maxIterations: maxIterations,
		maxTokens:     maxTokens,
		stats:         meta.Stats, // restore accumulated stats
		skills:        skills,
		readSkill:     readSkill,
		hasMemory:     hasMemory,
	}
	s.name.Store(meta.Name)
	s.lifeCtx, s.lifeCancel = context.WithCancel(context.Background())
	s.followCond = sync.NewCond(&s.followMu)
	s.systemPromptVal.Store(systemPrompt)
	s.toolsVal.Store(toolReg)
	s.sysPromptLen.Store(int64(pl.total)) // context breakdown lens
	s.toolsLen.Store(int64(tl.totalBytes))
	s.loadModelMeta(modelID)
	s.modelStr.Store(provider.Name() + "/" + modelID)
	s.thinkingStr.Store(thinkingLvl)
	s.maxIterationsVal.Store(int64(maxIterations))
	s.providerNameVal.Store(provider.Name()) // lock-free snapshot for ContextBreakdown()
	s.snapshotStatsLocked()                  // no lock needed yet — s isn't reachable by any other goroutine until newSession returns

	// Restore lastInputTokens from persisted stats so ContextBreakdown() shows
	// meaningful "actual" + "free space" values immediately on resume, without
	// requiring a new turn. lastInputTokens is not persisted directly, but
	// ContextUsage × the window it was measured against gives back the same value
	// that was stored. That window is Stats.ContextWindow — NOT necessarily this
	// session's current one: a session reopened on a different model (the saved
	// model's provider was unavailable, see resolveSessionModel) has a new window,
	// and multiplying the saved ratio by it would shrink or inflate the history
	// (80% of a 1M window is 800k tokens, which is 400% of a 200k one — not 80%).
	// So the token count comes from the saved window, and the ratio is then
	// re-expressed against the current one, so the pre-turn compaction check sees
	// the real pressure on the model that will actually run.
	savedWindow := meta.Stats.ContextWindow
	if savedWindow <= 0 {
		savedWindow = s.contextWindow // an older session that never recorded it
	}
	if meta.Stats.ContextUsage > 0 && savedWindow > 0 {
		s.lastInputTokens = int(meta.Stats.ContextUsage * float64(savedWindow))
		if s.contextWindow > 0 && s.contextWindow != savedWindow {
			s.stats.ContextWindow = s.contextWindow
			s.stats.ContextUsage = float64(s.lastInputTokens) / float64(s.contextWindow)
			s.snapshotStatsLocked()
		}
	}
	s.lastInputTokensVal.Store(int64(s.lastInputTokens)) // lock-free snapshot for ContextBreakdown()

	return s
}

// loadModelMeta updates contextWindow and pricing from the provider (authoritative)
// falling back to the registry chain via provider.ModelMeta().
func (s *Session) loadModelMeta(modelID string) {
	meta := s.provider.ModelMeta(modelID)
	if meta == nil {
		s.contextWindow = 128000
		s.contextWindowVal.Store(int64(s.contextWindow)) // lock-free snapshot for ContextBreakdown()
		return
	}
	s.contextWindow = meta.ContextWindow
	s.contextWindowVal.Store(int64(s.contextWindow)) // lock-free snapshot for ContextBreakdown()
	// (The output ceiling is NOT touched here: it's resolved once at session
	// creation and, on a model switch, by SwitchModel via sessionMaxTokens —
	// taking the catalog value raw here used to undo both the user's
	// AgentOptions.MaxTokens and the default cap.)
	s.pricing = modelPricing{
		InputPrice:  meta.InputPrice,
		OutputPrice: meta.OutputPrice,
		CacheRead:   meta.CacheRead,
		CacheWrite:  meta.CacheWrite,
	}
}

// ── Public methods ──────────────────────────────────────────────────────

// Prompt sends a message to the session. If no turn is active, it starts
// processing immediately; if a turn is running, the message is queued and
// processed when the current turn finishes. Options attach images
// (PromptWithImages) or tag the origin (PromptWithOrigin; default user).
func (s *Session) Prompt(ctx context.Context, text string, opts ...PromptOption) types.PromptStatus {
	c := buildPromptConfig(opts)
	s.followMu.Lock()
	if s.closed {
		// A closed session takes no more work: a late sub-agent reply or a
		// scheduler tick is dropped silently, never starting a turn on a
		// store that is going away.
		s.followMu.Unlock()
		return types.PromptQueued
	}
	s.followUps = append(s.followUps, followUp{text: text, images: c.images, origin: c.origin, displayText: c.displayText, queuedAt: time.Now().UTC()})
	if !s.busy {
		s.busy = true
		s.followCtx = ctx // parent context for all turns
		s.followMu.Unlock()
		go s.drainFollowUps()
		return types.PromptStarted
	}
	s.followMu.Unlock()
	return types.PromptQueued
}

// Stop cancels the currently executing turn. Queued prompts continue normally.
func (s *Session) Stop() {
	s.followMu.Lock()
	if s.currentCancel != nil {
		s.currentCancel()
		s.currentCancel = nil
	}
	s.followMu.Unlock()
}

// FollowUpCount returns the number of messages waiting in the queue.
func (s *Session) FollowUpCount() int {
	s.followMu.Lock()
	defer s.followMu.Unlock()
	return len(s.followUps)
}

// QueuedPrompts lists the prompts waiting behind the running turn, in the order
// they will run (the next one first). The prompt being processed is not in it:
// a prompt leaves the queue when its turn starts. It is a copy, safe to keep,
// and it is a snapshot — the queue may have moved by the time it is read.
// Texts are returned in full (a skill's body, a long message): a caller that
// shows them decides how much.
func (s *Session) QueuedPrompts() []QueuedPrompt {
	s.followMu.Lock()
	defer s.followMu.Unlock()
	out := make([]QueuedPrompt, 0, len(s.followUps))
	for _, f := range s.followUps {
		// f.origin's kind is never empty: buildPromptConfig defaults it to OriginUser.
		out = append(out, QueuedPrompt{Text: f.text, DisplayText: f.displayText, Origin: f.origin.Kind, OriginAttrs: f.origin.Copy().Attrs, Images: len(f.images), QueuedAt: f.queuedAt})
	}
	return out
}

// IsBusy returns whether the session is currently processing a turn.
func (s *Session) IsBusy() bool {
	s.followMu.Lock()
	defer s.followMu.Unlock()
	return s.busy
}

// ErrBusy is returned when a turn is in flight and the operation can't wait for
// it (Compact, Reset, a fork of a busy session).
var ErrBusy = errors.New("session is busy; try again when the current turn finishes")

// reportedErr wraps an error that has ALREADY been emitted as an EventError at
// its point of failure (inside the ReAct for-loop — stream/provider errors,
// store errors saving the assistant message or tool results — see promptSync).
// It exists to prevent a real double-emit bug: those three sites both emit
// locally AND return the error so the turn unwinds; without this wrapper,
// drainFollowUps (which emits EventError for any error a turn returns, so
// requestProgressUpdate's failure — which does NOT emit locally — is reported
// at all) had no way to tell "already told the user" apart from "never told
// the user", and reported the SAME error a second time.
//
// Unwrap() means errors.Is/errors.As (e.g. errorEvent's own ProviderAPIError
// unwrap below) still see straight through the wrapper — wrapping only adds a
// "was this reported already?" bit, it never changes what the error actually
// is.
//
// Deliberately NOT solved by moving the loop's emit calls out to
// drainFollowUps (a single emission point, no wrapper needed): that would
// invert the wire order from error→loop_end to loop_end→error. No client
// today has a loop_end handler to notice, but that's exactly the kind of
// implicit contract change ("here's what actually failed" arriving AFTER
// "this iteration is closed") a future SSE consumer reading the raw event
// order could reasonably depend on. This wrapper keeps the existing order
// (emit right next to its own return, auditable in place) while still
// guaranteeing exactly one EventError per failure.
type reportedErr struct{ err error }

func (r *reportedErr) Error() string { return r.err.Error() }
func (r *reportedErr) Unwrap() error { return r.err }

// reported marks err as already-emitted — call at every site inside the
// for-loop that both s.emit(errorEvent(err)) and returns the error.
func reported(err error) error { return &reportedErr{err} }

// errorEvent builds an EventError from an error, lifting a provider ProviderAPIError's
// structured details into the event so frontends can render them richly.
func errorEvent(err error) types.Event {
	e := types.Event{Type: types.EventError, Message: err.Error()}
	var apiErr *types.ProviderAPIError
	if errors.As(err, &apiErr) {
		e.Message = apiErr.Message
		e.Details = apiErr.Details
	}
	return e
}

// Compact summarizes the conversation and stores a checkpoint, reclaiming
// context. It refuses to run while a turn is active (returns ErrBusy) —
// compacting mid-turn mutates the message history the turn is still using,
// corrupting the conversation. (Automatic compaction runs internally between
// ReAct iterations, where it's safe.)
//
// Events emitted: EventCompactStart, then EventCompactEnd on success or
// EventError on failure. The store is untouched if summary generation fails.
func (s *Session) Compact(ctx context.Context) error {
	if s.IsBusy() {
		return ErrBusy
	}
	return s.compact(ctx)
}

// Reset wipes the session's message history and accumulated stats, returning it
// to a freshly-created state. Identity fields (ID, CWD, Name, Model, Thinking,
// CreatedAt) are preserved — the session is the same entity, just empty.
// Returns ErrBusy if a turn is in flight.
func (s *Session) Reset() error {
	if s.IsBusy() {
		return ErrBusy
	}
	if err := s.store.Reset(); err != nil {
		return err
	}
	// BUG FIX: s.store.Reset() clears Stats on the PERSISTED meta, but the
	// in-memory s.stats/lastInputTokens this Session handle actually reads
	// from (Stats(), ContextBreakdown(), the auto-compact
	// threshold check, …) were never cleared here — found live while wiring
	// SessionInfo's extended stats. A stale s.stats survived Reset() and
	// would resurface on the very next updateStats/persistStatsLocked call
	// (or via delegated cost draining), silently reviving cost/token totals
	// the user just asked to wipe. Reset() runs OUTSIDE a turn (IsBusy()
	// above already guarantees promptSync isn't holding s.mu), so taking the
	// lock here is safe — no deadlock risk.
	s.mu.Lock()
	s.stats = types.SessionStats{}
	s.lastInputTokens = 0
	s.countedMsgs = 0
	s.lastInputTokensVal.Store(0) // lock-free snapshot for ContextBreakdown()
	s.snapshotStatsLocked()
	s.mu.Unlock()
	return nil
}

// Wait blocks until the session's queue is fully drained (no turn in flight and
// nothing queued). It uses condition-variable signaling — no polling. Useful for
// SDK/batch callers that fire several prompts and then wait for all of them:
//
//	s.Prompt(ctx, "task 1")
//	s.Prompt(ctx, "task 2")
//	s.Wait() // returns when both have finished
//
// Events still stream to Subscribe handlers throughout. Wait on an idle session
// returns immediately.
func (s *Session) Wait() {
	s.followMu.Lock()
	for s.busy {
		s.followCond.Wait()
	}
	s.followMu.Unlock()
}

// PromptAndWait enqueues a prompt and blocks until THAT prompt's turn finishes,
// returning its final assistant text (or an error). It's the synchronous
// convenience for SDK callers who want a single request/response; the async
// Prompt + Subscribe model remains the primary API for streaming/UIs. Other
// queued prompts are unaffected. Respects ctx for the turn's execution.
func (s *Session) PromptAndWait(ctx context.Context, text string, opts ...PromptOption) (string, error) {
	c := buildPromptConfig(opts)
	done := make(chan promptResult, 1)
	s.followMu.Lock()
	s.followUps = append(s.followUps, followUp{text: text, images: c.images, origin: c.origin, displayText: c.displayText, done: done, queuedAt: time.Now().UTC()})
	if !s.busy {
		s.busy = true
		s.followCtx = ctx
		s.followMu.Unlock()
		go s.drainFollowUps()
	} else {
		s.followMu.Unlock()
	}
	res := <-done
	return res.text, res.err
}

// Skills returns the discovered skills for this session.
func (s *Session) Skills() []resources.Skill { return s.skills }

// Tools returns the JSON tool definitions (name, description, input schema)
// currently registered for this session — the exact set sent to the
// provider on the next turn, including any MCP tools (namespaced
// mcp__<server>__<tool>) and SDK-supplied AgentOptions.Tools alongside the
// built-ins. Read-only and lock-free: the registry only changes at a turn
// boundary (a profile reconfiguration, see Agent.reconfigureSession), and is
// read here through its atomic mirror; Definitions() returns a fresh copy.
func (s *Session) Tools() []types.ToolDef {
	return s.toolsVal.Load().(*tools.Registry).Definitions()
}

// ReadSkill returns the content of a skill by name plus the absolute directory
// it lives in (for resolving relative paths the skill references).
func (s *Session) ReadSkill(name string) (content string, dir string, err error) {
	if s.readSkill == nil {
		return "", "", fmt.Errorf("no skill reader")
	}
	return s.readSkill(name)
}

// ModelMeta returns the current model's metadata.
func (s *Session) ModelMeta() *types.ModelMeta {
	return s.provider.ModelMeta(s.modelID)
}

// Model returns the session's active model in "provider/model" form,
// reflecting any SwitchModel call that has happened since the session was
// created — unlike a plain string captured once at construction time (the
// bug this exists to fix: the Subagent tool's executor closure in
// agent.go's buildSessionTools used to close over the model string as it
// was when the session was FIRST created, so a later /model change was
// invisible to it — every subsequent sub-agent kept using the original
// model, including one that had since become rate-limited).
//
// Lock-free (reads an atomic.Value snapshot written under s.mu by
// newSession/SwitchModel). This is NOT just an optimization: Model() is
// called by the Subagent tool's executor, which runs INSIDE a turn — and
// promptSync holds s.mu for the entire turn, including tool execution. A
// s.mu.Lock() here would deadlock: the tool goroutine would wait for s.mu
// while promptSync's wg.Wait() waits for the tool goroutine — a circular
// wait confirmed by a real stack trace from a hung process. atomic.Value
// breaks the cycle: the reader needs no lock at all, so it can't block on
// one that the turn already holds. This is the ONLY public accessor for
// the active model string — there is no separate blocking alternative (the
// blocking family is Meta()/syncMeta(), which read this same value as part
// of a fuller snapshot, not a parallel "Model()-but-locked" method).
func (s *Session) Model() string {
	if v := s.modelStr.Load(); v != nil {
		return v.(string)
	}
	return "" // unreachable: modelStr is set in newSession before the session escapes
}

// addDelegatedCost folds token/cost accounting from a delegated execution —
// a Subagent call, or Fetch's prompt-condensing sub-agent — into this
// session's own accumulated totals. The work happened in a separate,
// ephemeral *Session with its own isolated context window (its own
// in-memory store, its own s.stats, discarded on Close()), but the tokens
// were genuinely spent on this session's behalf, so the spend should be
// visible in ITS reported totals rather than vanishing when the ephemeral
// session closes.
//
// Deliberately does NOT touch ContextUsage/ContextWindow, and deliberately
// does NOT write to s.stats or the store directly. ContextUsage is computed
// SOLELY from s.lastInputTokens — the token count of THIS session's own most
// recent provider call (see updateStats) — and a delegated sub-agent's
// tokens were never part of that call, so they must never influence
// auto-compact or the context% shown to the user. Not writing to s.stats
// directly is what makes this lock-free (see pendingDelegatedInput's own
// field comment for why that matters: this is called from inside a tool's
// executor, which runs while promptSync already holds s.mu for the whole
// turn — taking s.mu here would deadlock). Values queue up in the
// pendingDelegated* atomics and are folded into s.stats by updateStats on
// the session's own next turn (drainPendingDelegatedCost).
func (s *Session) addDelegatedCost(delta types.SessionStats) {
	s.pendingDelegatedInput.Add(int64(delta.InputTokens))
	s.pendingDelegatedOutput.Add(int64(delta.OutputTokens))
	s.pendingDelegatedCacheRead.Add(int64(delta.CacheRead))
	s.pendingDelegatedCacheWrite.Add(int64(delta.CacheWrite))
	s.pendingDelegatedCostMicros.Add(int64(delta.CostUSD * 1_000_000))
}

// drainPendingDelegatedCost atomically takes (reads-then-zeros) whatever
// addDelegatedCost has queued up since the last drain, folding it into
// s.stats, and reports whether anything was actually folded in. Callers MUST
// already hold s.mu — this only mutates s.stats, never takes a lock itself,
// so it's safe from updateStats (the main turn goroutine) as well as from
// Stats()/Meta() (see their own comments for why THEY also need to drain).
// Swap-to-zero (not just Load) so a concurrent addDelegatedCost racing this
// drain is never double-counted or dropped: whichever value Swap observes is
// exactly what gets folded in here, and anything added after the Swap starts
// a fresh pending total for the NEXT drain rather than being lost.
func (s *Session) drainPendingDelegatedCost() (changed bool) {
	if in := s.pendingDelegatedInput.Swap(0); in != 0 {
		s.stats.InputTokens += int(in)
		changed = true
	}
	if out := s.pendingDelegatedOutput.Swap(0); out != 0 {
		s.stats.OutputTokens += int(out)
		changed = true
	}
	if cr := s.pendingDelegatedCacheRead.Swap(0); cr != 0 {
		s.stats.CacheRead += int(cr)
		changed = true
	}
	if cw := s.pendingDelegatedCacheWrite.Swap(0); cw != 0 {
		s.stats.CacheWrite += int(cw)
		changed = true
	}
	if cm := s.pendingDelegatedCostMicros.Swap(0); cm != 0 {
		s.stats.CostUSD += float64(cm) / 1_000_000
		changed = true
	}
	return changed
}

// persistStatsLocked writes s.stats to the store's persisted meta. Caller
// must already hold s.mu (the "Locked" suffix documents the requirement,
// not that this function itself takes a lock) — s.store has its own,
// separate internal lock (agent/store.Session.mu), so calling it doesn't
// risk the promptSync/s.mu deadlock class of bug (see modelStr's and
// addDelegatedCost's comments); the requirement here is only that s.stats
// itself isn't read mid-mutation by a concurrent caller.
func (s *Session) persistStatsLocked() {
	meta := s.store.Meta()
	meta.Stats = s.stats
	meta.LastActiveAt = time.Now()
	s.store.UpdateMeta(meta)
}

// snapshotStatsLocked refreshes statsSnapshot from the current s.stats.
// Caller must already hold s.mu (same "Locked" convention as
// persistStatsLocked). Must be called at every point s.stats itself
// mutates, so Stats() never observes a value stale by more than the
// current critical section.
func (s *Session) snapshotStatsLocked() {
	s.statsSnapshot.Store(s.stats)
}

// Stats returns a lock-free snapshot of accumulated token/cost/context
// stats — safe to call from inside a tool executor while promptSync holds
// s.mu for the whole turn (mirrors Model()/Thinking()'s exact pattern; see
// modelStr's doc comment for why taking s.mu here would deadlock instead).
// May lag by up to one turn behind delegated cost (Subagent/Fetch) not yet
// drained — the internal syncStats()/syncMeta() drain-and-persist path
// closes that gap when it runs, but a concurrent lock-free reader can
// always observe a value that's stale by up to one turn; not something new
// introduced by this snapshot. This is the ONLY public accessor for
// accumulated stats — there is no separate blocking alternative exposed by
// the SDK.
func (s *Session) Stats() types.SessionStats {
	v, _ := s.statsSnapshot.Load().(types.SessionStats)
	return v
}

func (s *Session) drainFollowUps() {
	first := true
	for {
		s.followMu.Lock()
		if len(s.followUps) == 0 {
			s.busy = false
			s.currentCancel = nil
			s.followCond.Broadcast() // wake any Wait()/PromptAndWait callers
			s.followMu.Unlock()
			return
		}
		fu := s.followUps[0]
		s.followUps = s.followUps[1:]
		// Create a fresh cancellable context for each turn
		parentCtx := s.followCtx
		ctx, cancel := context.WithCancel(parentCtx)
		s.currentCancel = cancel
		s.followMu.Unlock()

		// promptSync stores the user message and THEN echoes it (see there).
		result, err := s.promptSync(ctx, fu, first)
		first = false

		// Capture whether the turn was cancelled BEFORE releasing ctx below.
		// This ordering is the whole point: cancel() is unconditional (it's
		// this turn's resource cleanup), so reading ctx.Err() AFTER it always
		// reports context.Canceled — our own cancellation, indistinguishable
		// from a user Stop(). The check below used to do exactly that, which
		// made the s.emit(errorEvent(err)) branch DEAD CODE that never ran
		// once: every turn, error or not, looked "cancelled" to it.
		//
		// That silently broke the contract two callers explicitly rely on —
		// requestProgressUpdate's failure path and its empty-summary guard
		// both return their error up here precisely so this is the one place
		// that reports it (they deliberately don't emit themselves, to avoid
		// a duplicate). The result in the field: hitting the max-iteration
		// cap and then failing to produce the summary showed the user NOTHING
		// — no summary, no error, just a turn that ended. (Errors raised
		// INSIDE the ReAct for-loop were unaffected: they emit their own
		// EventError before returning, which is why only this path went
		// silent.)
		wasCancelled := ctx.Err() != nil
		cancel() // always release resources
		// A user Stop() already produced EventStop — staying quiet there is
		// intentional (Stop means stop, nothing more to report). Any OTHER
		// failure must be visible — UNLESS the for-loop already emitted it
		// itself and wrapped it with reported() (see reportedErr's doc
		// comment): this is the single point that reports a turn's error for
		// callers that don't emit locally (requestProgressUpdate's failure
		// path), so it must not blindly re-emit one that already went out.
		var already *reportedErr
		if err != nil && !wasCancelled && !errors.As(err, &already) {
			s.emit(errorEvent(err))
		}
		// If the loop already wrapped err in reported() to steer the emit
		// decision above, unwrap it back to the real underlying error before
		// handing the result to a PromptAndWait caller — that wrapper is an
		// internal bookkeeping detail of THIS function; it has no reason to
		// leak past it. Without this, PromptAndWait callers (including the
		// public SDK — internal/cli.go's client.Ask, server.go's
		// handlePrompt) would receive *reportedErr instead of the real error,
		// which still behaves correctly under errors.Is/errors.As (Unwrap()
		// sees through it) but would silently break any caller doing a plain
		// type assertion (err.(*types.ProviderAPIError)) instead of the
		// idiomatic errors.As — an avoidable footgun for zero benefit, since
		// nothing outside this function needs to know "was this reported".
		if already != nil {
			err = already.Unwrap()
		}
		// Deliver the outcome to a PromptAndWait caller, if any.
		if fu.done != nil {
			fu.done <- promptResult{text: result, err: err}
		}
	}
}

func (s *Session) promptSync(ctx context.Context, fu followUp, first bool) (retText string, retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyPendingReconfigLocked() // turn boundary: never mid-turn
	text, images := fu.text, fu.images

	var userMsg types.Message
	if len(images) > 0 {
		userMsg = types.NewUserImageMessage(text, images)
	} else {
		userMsg = types.NewUserTextMessage(text)
	}
	if (fu.origin.Kind != "" && fu.origin.Kind != OriginUser) || len(fu.origin.Attrs) > 0 || fu.displayText != "" {
		// Persisted with the message, so a reloaded history knows the origin and shows
		// the same display text the live echo showed (and not the whole prompt), and
		// the request composer can write the <origin> envelope (origin.go). The
		// default kind ("user") is not stored: no kind means the person.
		meta := &types.MessageMeta{Display: fu.displayText, OriginAttrs: fu.origin.Copy().Attrs}
		if fu.origin.Kind != OriginUser {
			meta.Origin = fu.origin.Kind
		}
		userMsg.Meta = meta
	}
	msgIndex, err := s.store.AppendMessage(userMsg)
	if err != nil {
		return "", fmt.Errorf("store user: %w", err)
	}

	// Echo the prompt to clients — AFTER it's stored (and under the same turn
	// lock), so the event's MessageIndex already resolves: a client can fetch
	// the message or its images (GET …/messages/{index}/images/{n}) the moment
	// the event arrives. The immediate (first) prompt gets a ReceivedPrompt
	// event; queued ones get FollowUpStart. Both carry the text, origin and
	// image metadata (never the bytes) so every frontend can render them.
	// echoText is fu.displayText when the caller set one
	// (PromptWithDisplayText) — the MODEL always gets the full text; only the
	// human-facing echo can differ.
	echoText := text
	if fu.displayText != "" {
		echoText = fu.displayText
	}
	echo := types.Event{Type: types.EventFollowUpStart, Output: echoText, Origin: fu.origin.Kind, OriginAttrs: fu.origin.Copy().Attrs, MessageIndex: msgIndex, Images: imageRefs(images)}
	if first {
		echo.Type = types.EventReceivedPrompt
	}
	s.emit(echo)

	// Auto-name session from first prompt (like Claude Code)

	s.emit(types.Event{Type: types.EventTurnStart})

	// Guarantee turn_end is always emitted — even on unexpected early returns
	// (store errors, panics recovered by the runtime). Without this, frontends
	// (TUI spinner, Telegram typing indicator, Slack typing) never stop.
	turnEnded := false
	emitTurnEnd := func() {
		if !turnEnded {
			turnEnded = true
			s.emit(types.Event{Type: types.EventTurnEnd})
		}
	}
	defer emitTurnEnd()

	// The provider may have been unregistered (and possibly registered again)
	// since the last turn — see refreshProviderLocked.
	if err := s.refreshProviderLocked(); err != nil {
		s.emit(errorEvent(err))
		return "", reported(err)
	}

	// Reserve one iteration for the summary call if max iterations is reached mid-task.
	for i := range s.maxIterations - 1 {
		if ctx.Err() != nil {
			s.emit(types.Event{Type: types.EventStop})
			return "", nil // turn_end via defer
		}

		// Auto-compact BEFORE building the request, whenever context usage has
		// crossed the threshold. Placing this at the TOP of the loop (rather
		// than only after tool results, as before) closes two gaps that caused
		// real "prompt is too long" overflows: (1) a turn resuming an
		// already-near-full session used to fire its very first request
		// without any compaction check — the request that overflowed; (2) a
		// text-only iteration (no tool calls) skipped the old end-of-loop
		// check entirely. compact() is a no-op-safe unguarded call here
		// (we're mid-turn/busy, which public Compact would reject, but between
		// requests is the safe point). Its own error is already emitted as
		// EventError; we continue either way — a failed compaction shouldn't
		// abort a turn that might still fit.
		req := s.buildTurnRequest()
		// The trigger accounts for the output the request must reserve, not
		// input alone: a provider that sums input + max_tokens refuses long
		// before the input reaches the window (see needsCompaction).
		if s.stats.ContextUsage >= autoCompactThreshold ||
			needsCompaction(s.contextWindow, estimateInputTokens(s.lastInputTokens, s.countedMsgs, req), s.maxTokens) {
			if s.compact(ctx) == nil { //nolint:errcheck — error already emitted as EventError
				req = s.buildTurnRequest() // rebuilt from the compacted history
			}
		}

		s.emit(types.Event{Type: types.EventLoopStart, Loop: i})

		resp, toolResults, err := s.runStream(ctx, req)
		// Context overflow: the provider refused the request as too large
		// (its tokenizer / limit disagreed with our estimate). Compact ONCE
		// and retry the rebuilt request — a growing session degrades into a
		// compaction, not a failed turn. A second overflow is final.
		if err != nil && ctx.Err() == nil && isContextOverflowError(err) {
			s.emit(types.Event{Type: types.EventRetry, Attempt: 2, MaxAttempts: 2,
				Message: "context too large, compacting and retrying: " + err.Error()})
			if s.compact(ctx) == nil {
				req = s.buildTurnRequest()
				resp, toolResults, err = s.runStream(ctx, req)
			}
		}
		if ctx.Err() != nil {
			// Cancelled by user Stop() — close the loop, emit stop.
			// turn_end is handled by defer emitTurnEnd().
			s.emit(types.Event{Type: types.EventStop})
			s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
			return "", nil
		}
		if err != nil {
			// Provider/stream error — emit error + loop_end.
			// turn_end is handled by defer emitTurnEnd(). reported() marks
			// this err as already told to the user, so drainFollowUps
			// doesn't emit it again (see reportedErr's doc comment).
			s.emit(errorEvent(err))
			s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
			return "", reported(err)
		}

		// An iteration that produced reasoning but no answer and no tool call is not
		// a finished turn: with no tool calls the loop would end here as a success,
		// and the work would be left half done with nothing telling the client.
		// Fail it instead — before it is persisted (a reasoning loop can be tens of
		// thousands of characters, and every later request would replay it) and
		// without a retry (the reasoning already streamed; see ErrReasoningOnly).
		// Same shape as the provider-error exit above: error, loop_end, and
		// turn_end via the defer.
		if len(resp.ToolCalls) == 0 && reasoningOnly(resp.Message) {
			s.emit(errorEvent(ErrReasoningOnly))
			s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
			return "", reported(ErrReasoningOnly)
		}

		if err := s.store.AddMessage(resp.Message); err != nil {
			// Store error — emit error + loop_end so clients close cleanly.
			// turn_end is handled by defer emitTurnEnd().
			storeErr := fmt.Errorf("store assistant: %w", err)
			s.emit(errorEvent(storeErr))
			s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
			return "", reported(storeErr)
		}

		if len(resp.ToolCalls) == 0 {
			// No tool calls — turn is complete. turn_end via defer.
			s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
			return resp.Text, nil
		}

		if len(toolResults) > 0 {
			if err := s.store.AddMessage(types.NewToolResultMessage(toolResults)); err != nil {
				// Store error mid-turn — emit error + loop_end. turn_end via defer.
				storeErr := fmt.Errorf("store tool results: %w", err)
				s.emit(errorEvent(storeErr))
				s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
				return "", reported(storeErr)
			}
		}

		// Ask delivered a question: the turn is over, with no further model call.
		// The answer is an ordinary prompt.
		if q := s.asked(resp, toolResults); q != "" {
			s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
			return withQuestion(resp.Text, q), nil
		}

		// This iteration ran tools and will loop again — close it so LoopStart and
		// LoopEnd stay balanced across iterations. The auto-compact check moved
		// to the TOP of the loop (see the comment there), so the NEXT iteration
		// will compact before its request if this one pushed usage over the
		// threshold — including the very common case of a large tool result
		// landing here.
		s.emit(types.Event{Type: types.EventLoopEnd, Loop: i})
	}

	// Max iterations reached while still executing tools. This is the ONE
	// iteration reserved by "for i := range s.maxIterations - 1" above — it
	// gets its own LoopStart/LoopEnd, exactly like every other iteration in
	// the loop, instead of running requestProgressUpdate's LLM call as a gap
	// between the last real loop_end and turn_end with no loop_start of its
	// own. That asymmetry (a real bug, not just a TUI cosmetic issue) meant
	// clients that re-arm per-turn state on loop_start specifically — the
	// TUI's spinner (re-armed on loop_start after a mid-turn auto-compact
	// turns it off in compact_end, see internal/tui/events.go) and its
	// "(turn/max_iterations)" footer counter (incremented only on
	// loop_start) — never fired for this reserved iteration. If the
	// PREVIOUS iteration's auto-compact (ContextUsage >= autoCompactThreshold)
	// happened to be the very last one before hitting the cap, the spinner
	// was left off with nothing left in the event stream to turn it back on
	// — making the turn look frozen right at the "reached the N-iteration
	// limit" warning even though the summary was still streaming in right
	// behind it.
	//
	// EventMaxIterationsReached fires right after LoopStart (before the
	// summary request) so the TUI's "⚠ reached the N-iteration limit —
	// summarizing progress" arrives as a forewarning, not an afterword.
	//
	// Entry guard, mirroring the one at the top of every for-loop iteration
	// above: if the user already pressed Stop, this reserved iteration must
	// behave like any other — emit EventStop and leave, rather than firing a
	// "summarizing progress" warning it can't honour (the LLM call below
	// would fail on the cancelled ctx immediately). A user Stop stops
	// everything, summary included.
	if ctx.Err() != nil {
		s.emit(types.Event{Type: types.EventStop})
		return "", nil // turn_end via defer
	}

	s.emit(types.Event{Type: types.EventLoopStart, Loop: s.maxIterations - 1})
	s.emit(types.Event{Type: types.EventMaxIterationsReached, MaxIterations: s.maxIterations})
	summary, err := s.requestProgressUpdate(ctx)
	s.emit(types.Event{Type: types.EventLoopEnd, Loop: s.maxIterations - 1})

	// Cancelled MID-summary (Stop pressed while the summary was streaming):
	// same symmetry as the for-loop's post-runStream check — report it as a
	// stop, not as an error, and swallow the ctx error itself.
	if err != nil && ctx.Err() != nil {
		s.emit(types.Event{Type: types.EventStop})
		return "", nil
	}
	// Any other failure propagates up to drainFollowUps, which emits the
	// EventError (it no longer swallows it — see the wasCancelled note
	// there). turn_end is handled by defer emitTurnEnd() on the way out.
	return summary, err
}

// ModelFallback reports whether this session was reopened on a different model
// than the one it was saved with because that model's provider was unavailable —
// nil when it runs on its own model, which is the normal case. It describes the
// reopening (ResumeSession/ForkSession) only: a later SwitchModel does not touch
// it. The session's current model is Model(); this says why it changed.
func (s *Session) ModelFallback() *ModelFallback { return s.modelFallback }

// Subscribe registers an event handler for this session.
func (s *Session) Subscribe(h Handler) {
	s.handler = h
}

// SwitchModel resolves, validates, and switches to a new "provider/model".
// If the new model has a smaller context window than the current usage,
// Compact() is called automatically before switching.
func (s *Session) SwitchModel(ctx context.Context, fullModel string) error {
	provider, modelID, err := providers.Resolve(fullModel)
	if err != nil {
		return err
	}

	if meta := provider.ModelMeta(modelID); meta != nil && meta.ContextWindow > 0 {
		// compactModel/compactModelID: which provider/model actually performs
		// the (potential) compaction below — origin (s.provider/s.modelID,
		// the CURRENT one) or destination (provider/modelID, the one being
		// switched to). Defaults to the destination, matching the ORIGINAL
		// reason this whole mechanism exists (confirmed live with Gus,
		// commit 8c09f06 — undocumented at the time, a collateral change
		// inside an unrelated "Codex context window metadata" commit): a
		// session whose ORIGIN provider had gone stale/exhausted (expired
		// OAuth token, rate-limited, out of quota) used to get permanently
		// stuck on /model — the mandatory compact-before-switch ran against
		// the already-broken origin and failed every time, so there was no
		// way to escape to a working model at all. Compacting with the
		// destination instead means switching TO a healthy model is what
		// unblocks the stuck session.
		//
		// That fix, however, was never conditioned on the destination
		// actually being large enough to hold the compaction itself — if
		// the destination's window is SMALLER than the origin's, asking it
		// to summarize a history that may not even fit ITS OWN window risks
		// producing the exact "prompt is too long" 400 this mechanism
		// exists to prevent (confirmed live: a real session accumulated
		// ~1.2M tokens on a 1.048M-window origin, switched to a 1.000M-window
		// destination, and the compaction-summary call itself overflowed).
		// So: prefer whichever of the two has the LARGER window — that's
		// always safer for holding the full history being summarized. Only
		// fall back to the destination when it's strictly larger (the
		// original stuck-session case: an exhausted origin with a genuinely
		// bigger window doesn't help either, since IT can't complete a
		// request at all right now).
		//
		// Deliberately NO automatic fallback if the chosen (larger) model
		// turns out to be the stale/exhausted origin: compactWithTarget's
		// own error (whatever the provider returns — a real 429/401/expired-
		// token error) propagates straight out of SwitchModel exactly as it
		// did before the destination-compaction fix existed. Silently
		// retrying against the destination here would mask that the origin
		// needs reconnecting/refreshing, and could still fail the exact same
		// "prompt is too long" way if the destination is smaller.
		compactProvider, compactModelID := provider, modelID
		if s.contextWindow > meta.ContextWindow {
			compactProvider, compactModelID = s.provider, s.modelID
		}

		// Two independent triggers for compacting before the switch takes
		// effect, both using compactProvider/compactModelID chosen above:
		//
		// 1. Mandatory (pre-existing): the history literally does not fit
		//    the destination's window at all — the switch would be
		//    impossible without shrinking it first.
		//
		// 2. Preventive (new — the actual fix for the reported bug):
		//    recompute what ContextUsage WOULD be against the destination's
		//    window, using the CURRENT s.lastInputTokens (still the origin's
		//    real token count — accurate regardless of which provider ends
		//    up compacting). s.stats.ContextUsage itself is not touched
		//    here; it's only ever refreshed by updateStats (after a real
		//    turn) or compactWithTarget (after a real compaction), so
		//    leaving it as-is is correct — this is a LOCAL, one-off check
		//    for the switch decision, not a lasting mutation.
		//
		// Without trigger 2, a switch from a bigger-window model to a
		// smaller one could land well past the smaller model's own
		// autoCompactThreshold immediately, with nothing forcing a compact
		// until the FIRST turn on the new model already overflowed — the
		// exact bug reported live (a session sitting at 72% of a
		// 1,048,576-token window switched to a 1,000,000-token model,
		// which put it at ~75.6% there — not yet over threshold in this
		// example, but the same gap that let a since-grown, image-heavy
		// turn overflow before ANY check ran again).
		mandatory := s.lastInputTokens > meta.ContextWindow
		// Preventive also reserves room for the destination's output (input
		// + reserve against the threshold — see needsCompaction).
		explicitMax := 0
		if s.agent != nil {
			explicitMax = s.agent.maxTokens
		}
		preventive := !mandatory && (float64(s.lastInputTokens)/float64(meta.ContextWindow) >= autoCompactThreshold ||
			needsCompaction(meta.ContextWindow, s.lastInputTokens, sessionMaxTokens(explicitMax, meta)))
		if mandatory || preventive {
			if compactErr := s.compactWithTarget(ctx, compactProvider, compactModelID); compactErr != nil {
				// Compact already emitted EventError — just return
				return fmt.Errorf("cannot switch to %s: history (%d tokens) exceeds context window (%d): %w",
					fullModel, s.lastInputTokens, meta.ContextWindow, compactErr)
			}
		}
	}

	s.mu.Lock()
	s.provider = provider
	s.modelID = modelID
	s.loadModelMeta(modelID)
	// Re-resolve the output ceiling for the new model with the same rule as
	// session creation: the agent's explicit AgentOptions.MaxTokens wins,
	// else this model's catalog value capped at defaultMaxOutputTokens.
	agentMax := 0
	if s.agent != nil {
		agentMax = s.agent.maxTokens
	}
	s.maxTokens = sessionMaxTokens(agentMax, provider.ModelMeta(modelID))
	s.modelStr.Store(fullModel)              // update lock-free snapshot for Model()
	s.providerNameVal.Store(provider.Name()) // update lock-free snapshot for ContextBreakdown()
	meta := s.store.Meta()
	meta.Model = fullModel
	s.store.UpdateMeta(meta)
	s.mu.Unlock()
	return nil
}

// SwitchThinking changes the thinking level for this session. The level is
// validated (off|low|medium|high|xhigh|max) — an invalid value (including
// the empty string) is rejected rather than silently coerced to "off", so a
// caller passing a bad level fails loudly instead of masking a bug.
func (s *Session) SwitchThinking(level string) error {
	if !config.ValidThinkingLevel(level) {
		return fmt.Errorf("%w: %q (want off|low|medium|high|xhigh|max)", config.ErrInvalidThinkingLevel, level)
	}
	s.mu.Lock()
	s.thinkingLvl = level
	s.thinkingStr.Store(level) // lock-free snapshot for Thinking()
	meta := s.store.Meta()
	meta.Thinking = level
	s.store.UpdateMeta(meta)
	s.mu.Unlock()
	return nil
}

// SetMaxIterations overrides this session's per-turn ReAct iteration budget
// (bounded by validateMaxIterations — [1, 1000]), taking effect on the very
// next turn and persisted so it survives a resume (see newSession's restore
// logic, which prefers meta.MaxIterations over the owning Agent's own
// default whenever it's set). Mirrors SwitchThinking's exact shape: validate
// first (no session state touched on a bad value), mutate s.maxIterations
// under s.mu (the same lock promptSync holds for the whole turn — this is
// what makes reading s.maxIterations inside the ReAct loop's `for i := range
// s.maxIterations - 1` race-free without any separate lock-free snapshot,
// unlike Model()/Thinking(): nothing reads max_iterations from
// INSIDE a tool executor mid-turn, only server.go's HTTP handlers, which
// never run while promptSync holds s.mu), then persist to the store.
func (s *Session) SetMaxIterations(n int) error {
	if err := validateMaxIterations(n); err != nil {
		return err
	}
	s.mu.Lock()
	s.maxIterations = n
	s.maxIterationsVal.Store(int64(n)) // lock-free snapshot for MaxIterations()
	meta := s.store.Meta()
	meta.MaxIterations = n
	s.store.UpdateMeta(meta)
	s.mu.Unlock()
	return nil
}

// Thinking returns the session's active thinking level, reflecting any
// SwitchThinking call made after the session (and its tools, including
// SessionInfo's closure) were built. Lock-free — see thinkingStr's doc
// comment for why (mirrors Model() exactly).
func (s *Session) Thinking() string {
	if v := s.thinkingStr.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// Compact summarizes the conversation via LLM and stores a checkpoint.
//
// Events emitted:
//   - EventCompactStart always
//   - EventCompactEnd{Output: summary} on success
//   - EventError{Output: msg} on failure (no EventCompactEnd)
//
// compact does the actual summarize-and-checkpoint work, unsynchronized. The
// auto-compaction path calls it directly between ReAct iterations (inside the
// turn), where it's safe; external callers go through the public Compact, which
// guards against running mid-turn.
func (s *Session) compact(ctx context.Context) error {
	return s.compactWithTarget(ctx, s.provider, s.modelID)
}

// compactWithTarget compacts using an explicit provider/model pair. This is
// important for SwitchModel: the destination model must perform the summary
// call before the session's active model is mutated, otherwise an exhausted
// source provider can make the destination switch impossible.
func (s *Session) compactWithTarget(ctx context.Context, provider providers.Provider, modelID string) error {
	s.emit(types.Event{Type: types.EventCompactStart})

	// Generate compaction summary — store is untouched until this succeeds
	summary, err := s.generateCompactionSummary(ctx, provider, modelID)
	if err != nil {
		s.emit(types.Event{Type: types.EventError, Message: fmt.Sprintf("compact failed: %v", err)})
		return fmt.Errorf("compact: %w", err)
	}

	// Commit checkpoint — append-only, no data lost. The persisted checkpoint
	// gets the memory nudge appended (when memory is enabled for this session);
	// the event below keeps the LLM's summary as-is so the UI shows a clean
	// summary, not the internal reminder.
	checkpoint := buildCompactionCheckpoint(summary, s.hasMemory)
	if err := s.store.AddCompactionSummary(checkpoint); err != nil {
		s.emit(types.Event{Type: types.EventError, Message: fmt.Sprintf("compact checkpoint failed: %v", err)})
		return fmt.Errorf("compact: checkpoint: %w", err)
	}

	// Compaction shrinks the ACTIVE context, not the session's lifetime usage.
	// Reset only the context-usage gauge (and the last-turn input it's derived
	// from); the accumulated input/output token totals are historical — they
	// already happened and drive cost/stats, so they must be preserved.
	s.lastInputTokens = 0
	s.countedMsgs = 0
	s.lastInputTokensVal.Store(0) // lock-free snapshot for ContextBreakdown()
	s.stats.ContextUsage = 0
	s.snapshotStatsLocked()
	meta := s.store.Meta()
	meta.Stats = s.stats
	s.store.UpdateMeta(meta)

	s.emit(types.Event{Type: types.EventCompactEnd, Summary: summary})

	// Publish the reset context gauge immediately, rather than leaving clients
	// showing the pre-compaction figure until the NEXT turn happens to emit
	// one. EventTokens is reused for this on purpose (instead of adding stats
	// fields to compact_end): it's already the one event that carries usage,
	// every client already handles it, and the values below are exactly what
	// was just persisted — live context zeroed, session history untouched.
	s.emit(types.Event{
		Type: types.EventTokens,
		Tokens: types.TokenUsage{
			Input:         0, // context was just reclaimed
			ContextUsage:  0,
			ContextWindow: s.contextWindow,
			TotalInput:    s.stats.InputTokens,
			TotalOutput:   s.stats.OutputTokens,
			CacheRead:     s.stats.CacheRead,
			CacheWrite:    s.stats.CacheWrite,
			CostUSD:       s.stats.CostUSD,
		},
	})
	return nil
}

// generateCompactionSummary makes a focused LLM call to summarize the full conversation
// for use as a compaction checkpoint. Uses no tools and a dedicated system prompt.
// The result is stored internally — NOT streamed to the frontend.
// Retries up to 3 times with exponential backoff to handle transient token
// refresh failures or network errors during compact.
func (s *Session) generateCompactionSummary(ctx context.Context, provider providers.Provider, modelID string) (string, error) {
	// Strip inline images from the history before sending to the compaction
	// model: the LLM only needs text to produce a summary, and providers like
	// Anthropic reject requests with many large images (>2000px) when they appear
	// together in a single request (error: "image dimensions exceed max allowed
	// size for many-image requests"). Replacing each image part with a placeholder
	// text preserves the conversational structure without triggering the limit.
	history := withOrigins(stripImages(withoutEmptyAssistant(s.store.Messages())))

	// Emergency prune: if the history to summarize is ITSELF already too large
	// for the model's window, the summary request would fail with the very
	// same "prompt is too long" overflow it exists to fix — the rescue
	// mechanism dying of the disease it treats (seen in the field: two
	// consecutive compaction attempts both 400'd at >1M tokens). Drop whole
	// turns oldest-first until the history fits the budget, so this request
	// essentially always succeeds. A notice records how many turns were
	// dropped so the summary doesn't pretend continuity it no longer has.
	chars := approxSize(history)
	if budget := s.compactionCharBudget(); chars > budget {
		var dropped int
		history, dropped = pruneOldestTurns(history, budget)
		if dropped > 0 {
			notice := types.NewUserTextMessage(fmt.Sprintf(
				"[Note: %d earlier conversation turn(s) were omitted here because the "+
					"context grew too large to compact in full. Summarize what remains.]", dropped))
			history = append([]types.Message{notice}, history...)
		}
	}

	// Append a user message asking for the summary. Besides making the request
	// explicit, it guarantees the conversation ends with a user turn — required by
	// providers that reject assistant-message prefill (e.g. Claude subscription),
	// since the working set may otherwise end on an assistant message.
	messages := append(history, types.NewUserTextMessage(compactRequestPrompt))
	req := &types.Request{
		SystemPrompt: compactSystemPrompt,
		Model:        modelID,
		Messages:     messages,
		Tools:        nil, // no tools — pure text
		MaxTokens:    4096,

		SafetyIdentifier: s.agent.safetyIdentifier(),
		// ThinkingLevel was missing entirely here since the day this
		// feature was introduced (a plain oversight, not a deliberate
		// "summaries don't need thinking" decision — nothing ever
		// documented that intent). An empty ThinkingLevel is interpreted
		// downstream as "off", which used to be harmless (legacy models
		// silently accept {"type":"disabled"}) but is fatal against
		// adaptive-only models (they reject "disabled" outright — see
		// BuildAnthropicThinkingFromMeta's own fix). Thinking() (the
		// lock-free accessor, not the raw s.thinkingLvl field) so the
		// session's own configured level is used — same as every
		// regular-turn request already does — without racing
		// SwitchThinking's write: generateCompactionSummary can run either
		// from inside promptSync (which holds s.mu) or from the public
		// Compact() (which does NOT — only checks IsBusy()), so this must
		// stay lock-free, mirroring Model()'s exact reasoning.
		ThinkingLevel: s.Thinking(),
	}

	const maxAttempts = 3
	backoff := 2 * time.Second
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 2
		}

		var summaryText string
		_, err := provider.CompleteStream(ctx, req, func(se types.StreamEvent) {
			if se.Type == types.StreamTextDelta {
				summaryText += se.Delta
			}
		})
		if err == nil {
			return summaryText, nil
		}
		lastErr = err
		// A "prompt is too long" / context-overflow error is DETERMINISTIC:
		// retrying the identical oversized request cannot succeed, it just
		// burns the backoff (and, on a subscription, quota). The prune above
		// should prevent ever reaching it, but if it somehow still overflows,
		// stop immediately rather than hammer the same doomed request twice
		// more. Transient errors (network, 429, token refresh) fall through
		// to the retry, which is what the backoff loop is actually for.
		if isContextOverflowError(err) {
			return "", err
		}
	}

	// All attempts exhausted — return the last error.
	return "", lastErr
}

// compactionCharsPerToken is deliberately conservative. The emergency prune
// measures history in characters but providers enforce context windows in
// tokens; using one fixed ratio avoids treating a token measurement from a
// different request, model, or image mix as if it described the history being
// compacted. A value of 2.0 leaves enough margin for dense code/JSON and for
// the compaction system/user prompts while still preserving the newest turns.
const compactionCharsPerToken = 2.0

// compactionCharBudget returns the CHARACTER budget for the emergency prune in
// generateCompactionSummary, targeting autoCompactThreshold (0.95) of the
// model's context window. The budget intentionally uses a fixed conservative
// chars-per-token ratio: currentChars excludes image payloads and
// lastInputTokens may describe a different request or model, so calibrating
// one from the other can produce an unsafe budget.
func (s *Session) compactionCharBudget() int {
	window := s.contextWindow
	if window <= 0 {
		window = 128000 // conservative default when unknown
	}
	budgetTokens := autoCompactThreshold * float64(window)
	return int(budgetTokens * compactionCharsPerToken)
}

// approxSize is a cheap, provider-agnostic estimate of a history's size in
// characters. It does NOT need to be exact — pruneOldestTurns only needs a
// consistent, monotonic measure to decide "keep dropping or does it fit now".
func approxSize(msgs []types.Message) int {
	n := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			n += len(p.Text)
			if p.ToolCall != nil {
				n += len(p.ToolCall.Name) + len(p.ToolCall.Input)
			}
			if p.ToolResult != nil {
				n += len(p.ToolResult.Output)
			}
			if p.Thinking != nil {
				n += len(p.Thinking.Content)
			}
			// Images are already stripped to placeholders before this runs;
			// their base64 payload doesn't count here.
		}
	}
	return n
}

// turnStarts returns the indices where each conversation turn begins, oldest
// first. A turn begins at a "real" user message — a user prompt, NOT a
// user-role message that only carries tool_results (those belong to the
// assistant turn that requested them). This is the boundary that keeps a
// tool_call and its matching tool_result together: dropping is only ever done
// on these boundaries, never mid-turn, so a request can never be left with a
// tool_use whose tool_result was pruned (or vice versa), which every provider
// rejects.
func turnStarts(msgs []types.Message) []int {
	var starts []int
	for i, m := range msgs {
		if m.Role == types.RoleUser && !isToolResultOnly(m) {
			starts = append(starts, i)
		}
	}
	return starts
}

// isToolResultOnly reports whether a user-role message consists solely of
// tool_result parts (i.e. it's the frontend of tool outputs back to the
// model, not a fresh human prompt). Such a message continues the assistant's
// turn; it does not start a new one.
func isToolResultOnly(m types.Message) bool {
	if m.Role != types.RoleUser || len(m.Parts) == 0 {
		return false
	}
	for _, p := range m.Parts {
		if p.ToolResult == nil {
			return false
		}
	}
	return true
}

// pruneOldestTurns drops whole turns from the front (oldest first) until the
// remaining history fits budget characters, returning the kept slice and how
// many turns were dropped. It NEVER drops the last turn — a single turn is the
// indivisible minimum (see the design note: an extreme case where even one
// turn exceeds the budget is left to fail rather than split a turn or truncate
// tool output, which would be a lot of machinery for a case that shouldn't
// happen on a real 1M-window model). Turns are the atomic unit precisely so a
// tool_call and its tool_result are never separated.
func pruneOldestTurns(msgs []types.Message, budget int) (kept []types.Message, dropped int) {
	starts := turnStarts(msgs)
	if len(starts) <= 1 {
		return msgs, 0 // one turn (or none) — indivisible, nothing to prune
	}
	idx := 0
	for idx < len(starts)-1 { // always keep at least the last turn intact
		if approxSize(msgs[starts[idx]:]) <= budget {
			break
		}
		idx++
	}
	return msgs[starts[idx]:], idx
}

// isContextOverflowError reports whether err is a deterministic
// prompt-too-long / context-window-exceeded error, as opposed to a transient
// failure worth retrying. Matched on message substrings because providers
// don't share a typed error for this (Anthropic: "prompt is too long",
// OpenAI: "maximum context length", plus the generic "context ... exceed"
// wording). Retrying one of these against the same oversized request can
// never succeed.
func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "prompt is too long") ||
		strings.Contains(msg, "maximum context length") ||
		strings.Contains(msg, "context length exceeded") ||
		strings.Contains(msg, "context_length_exceeded") ||
		(strings.Contains(msg, "context") && strings.Contains(msg, "exceed")) ||
		(strings.Contains(msg, "token") && strings.Contains(msg, "maximum"))
}

// ID returns the session's unique identifier.
func (s *Session) ID() string { return s.id }

// CWD returns the session's working directory — immutable for the
// session's lifetime, so safe to call lock-free from anywhere, including
// from inside a tool executor (see createdAt's doc comment for why that
// matters).
func (s *Session) CWD() string { return s.cwd }

// SystemPrompt returns the full system prompt this session sends — base
// prompt, skills, project context, and every directive (agent-wide plus this
// session's own, see SessionWithDirectives). Built once when the session is
// created/resumed and immutable afterwards, so it's lock-free like CWD().
func (s *Session) SystemPrompt() string { return s.systemPromptVal.Load().(string) }

// refreshProviderLocked re-resolves the session's provider by NAME at a turn
// boundary. Providers registered from code can be unregistered and
// registered again while sessions run (admin.UnregisterProvider): a
// session adopts the provider now registered under its name (new
// URL/headers — e.g. a rotated API key), and fails the turn with a clear
// ErrProviderNotFound if none is. Built-in and settings.json providers never
// change, so for them this is a cheap no-op. Caller holds s.mu.
func (s *Session) refreshProviderLocked() error {
	name := s.provider.Name()
	current := providers.Find(name)
	if current == nil {
		return fmt.Errorf("%w: %q was unregistered — register it again or switch model", providers.ErrNotFound, name)
	}
	if current == s.provider {
		return nil
	}
	s.provider = current
	s.loadModelMeta(s.modelID)
	if current.ModelMeta(s.modelID) == nil && len(current.Models()) == 0 {
		_, _ = providers.WaitModels(context.Background(), current)
	}
	return nil
}

// imageRefs describes images without their payload (decoded byte size from
// the base64 length, no decode needed).
func imageRefs(images []types.ImageData) []types.ImageRef {
	if len(images) == 0 {
		return nil
	}
	refs := make([]types.ImageRef, len(images))
	for i, img := range images {
		refs[i] = types.ImageRef{MimeType: img.MimeType, Bytes: base64.StdEncoding.DecodedLen(len(img.Base64)) - strings.Count(img.Base64[max(0, len(img.Base64)-2):], "=")}
	}
	return refs
}

// sessionReconfig is a rebuilt system prompt + tool registry waiting for the
// next turn boundary (see Agent.reconfigureSession).
type sessionReconfig struct {
	systemPrompt string
	pl           promptLens
	tools        *tools.Registry
	tl           toolLens
}

// queueReconfig stores r to be applied at the next turn boundary, replacing
// any reconfiguration still pending. If the session is idle it's applied
// right away (there's no turn to wait for).
func (s *Session) queueReconfig(r *sessionReconfig) {
	s.reconfMu.Lock()
	s.pendingReconfig = r
	s.reconfMu.Unlock()
	if s.mu.TryLock() { // idle (no turn holds s.mu): apply now
		s.applyPendingReconfigLocked()
		s.mu.Unlock()
	}
}

// applyPendingReconfigLocked swaps in a pending reconfiguration. Caller holds
// s.mu (promptSync at the start of a turn, or queueReconfig when idle).
func (s *Session) applyPendingReconfigLocked() {
	s.reconfMu.Lock()
	r := s.pendingReconfig
	s.pendingReconfig = nil
	s.reconfMu.Unlock()
	if r == nil {
		return
	}
	s.systemPrompt = r.systemPrompt
	s.systemPromptVal.Store(r.systemPrompt)
	s.sysPromptLen.Store(int64(r.pl.total))
	s.tools = r.tools
	s.toolsVal.Store(r.tools)
	s.toolsLen.Store(int64(r.tl.totalBytes))
}

// CreatedAt returns when the session was created — immutable for the
// session's lifetime, so safe to call lock-free from anywhere, including
// from inside a tool executor (see the field's own doc comment for why
// that matters: promptSync holds s.mu for the whole turn, and a tool that
// takes s.mu deadlocks instantly with no timeout).
func (s *Session) CreatedAt() time.Time { return s.createdAt }

// Name returns the session's display name.
func (s *Session) Name() string {
	n, _ := s.name.Load().(string)
	return n
}

// MaxIterations returns the max ReAct iterations allowed per turn for this
// session (AgentOptions.MaxIterations, default 50), reflecting any
// SetMaxIterations call made after the session was built. Exposed
// read-only so clients (e.g. the TUI footer) can show progress like
// "(3/25)" without duplicating the limit.
//
// Lock-free (atomic.Int64, mirroring Model()/Thinking()/Stats()' exact
// pattern) — written under s.mu in newSession (initial) and
// SetMaxIterations (on override), read here with no lock. This used to be
// a THIN WRAPPER over a since-removed CurrentMaxIterations(), which in
// turn replaced an even older implementation that read the plain
// s.maxIterations field directly with NO lock at all — a genuine data
// race against SetMaxIterations' write under s.mu, found and fixed
// alongside GET /api/sessions/{id}/info's own s.mu-blocking bug. Model()/
// Thinking()/Stats() already solved this class of problem for their own
// fields; MaxIterations was the one left reading through an unguarded
// field access. This is the ONLY public accessor for the iteration
// budget — there is no separate blocking alternative.
func (s *Session) MaxIterations() int { return int(s.maxIterationsVal.Load()) }

// Rename sets a friendly display name.
func (s *Session) Rename(name string) error {
	s.name.Store(name)
	meta := s.store.Meta()
	meta.Name = name
	return s.store.UpdateMeta(meta)
}

// syncStats returns a snapshot of the accumulated session stats, first
// draining any delegated cost (Subagent/Fetch condensing) that finished in
// the BACKGROUND after this session's last turn already ended — nothing
// else would ever fold it into s.stats otherwise (updateStats only runs
// during a turn). Persists the drained total too, so syncMeta()/a resumed
// session's disk state doesn't lag behind what this call just reported.
//
// Unexported and used ONLY by agent.go, right before discarding an
// ephemeral sub-agent session (folding its final spend into the parent via
// addDelegatedCost) — the one place harness itself needs the drain-and-
// persist side effect. Takes s.mu, so it must never be called from inside a
// tool executor (that's what Stats() — the lock-free accessor — is for;
// see its own doc comment). Not part of the SDK's public surface: an
// external caller has no way to trigger the drain this exists for in the
// first place (pendingDelegatedCost is only ever fed by harness's own
// built-in Subagent/Fetch tools), so there was never a reason to expose it.
func (s *Session) syncStats() types.SessionStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drainPendingDelegatedCost() {
		s.persistStatsLocked()
		s.snapshotStatsLocked()
	}
	return s.stats
}

// ContextBreakdown is a token-count estimate of how the model's context window
// is used by this session, broken into three components (S/T/C):
//   - System: the full system prompt (base + skills + agents.md + directives)
//   - Tools: all tool schemas sent to the model (built-in + MCP)
//   - Conversation: the working-set messages (post-compaction checkpoint)
//
// Estimates use the provider's wire format and the correct chars-per-token
// divisor for the active tokenizer family (Anthropic=6, OpenAI=4).
// Only LastRealTotal and ContextWindow come from the actual provider response.
type ContextBreakdown struct {
	System       int `json:"system"`       // estimated tokens for the full system prompt
	Tools        int `json:"tools"`        // estimated tokens for all tool schemas
	Conversation int `json:"conversation"` // estimated tokens for the working-set messages

	EstimatedTotal int `json:"estimated_total"` // System + Tools + Conversation
	LastRealTotal  int `json:"last_real_total"` // actual input tokens from last model turn (0 if none yet)
	ContextWindow  int `json:"context_window"`  // model context window (tokens)
	FreeSpace      int `json:"free_space"`      // ContextWindow − LastRealTotal (0 if none yet)
}

// ContextBreakdown returns how the model's context window is used.
//
// S (System) and T (Tools) are estimated from stored byte lengths using the
// provider's chars-per-token divisor (Anthropic=6, OpenAI=4) — computed once
// at session creation from the actual text/JSON, never re-measured.
//
// C (Conversation) is derived as (actual - S - T) from the provider-reported
// token count, not estimated from local messages. This makes it exact by
// definition and naturally accounts for everything the model received that we
// cannot enumerate locally: cached thinking blocks, pre-compaction history,
// protocol overhead.
//
// LastRealTotal and ContextWindow come directly from the provider response.
func (s *Session) ContextBreakdown() ContextBreakdown {
	// Lock-free reads (providerNameVal/lastInputTokensVal/contextWindowVal)
	// instead of s.mu — this endpoint used to block for the entire
	// duration of a running turn (s.mu is the same lock promptSync holds
	// from turn_start to turn_end), a real bug reported against
	// GET /api/sessions/{id}/context, the same class as Meta()'s own fix.
	// See providerNameVal's doc comment for the full rationale.
	provName, _ := s.providerNameVal.Load().(string)
	lastReal := int(s.lastInputTokensVal.Load())
	ctxWin := int(s.contextWindowVal.Load())

	// Derive tokenizer family from the current provider — always reflects the
	// active model even after SwitchModel, no extra stored field needed.
	family := llm.FamilyForProvider(provName)
	cpt := family.CharsPerToken()

	// S — system prompt: stored as total bytes, divide by family divisor.
	system := int(s.sysPromptLen.Load()) / cpt

	// T — tools: all tool schemas (built-in + MCP) stored as total JSON bytes.
	tools := int(s.toolsLen.Load()) / cpt

	// C — conversation: derived from the actual provider-reported total rather
	// than estimated locally. This is intentional: the model's actual token
	// count includes cached context (thinking blocks, pre-compaction history)
	// that we cannot enumerate from the local working set. Deriving C as
	// (actual - S - T) makes it exact by definition and absorbs all cache.
	// Falls back to 0 if no turn has happened yet (lastReal == 0).
	conv := 0
	if lastReal > 0 {
		conv = lastReal - system - tools
		if conv < 0 {
			conv = 0
		}
	}

	estimated := system + tools + conv

	free := 0
	if ctxWin > 0 && lastReal > 0 {
		free = ctxWin - lastReal
	}

	return ContextBreakdown{
		System:         system,
		Tools:          tools,
		Conversation:   conv,
		EstimatedTotal: estimated,
		LastRealTotal:  lastReal,
		ContextWindow:  ctxWin,
		FreeSpace:      free,
	}
}

// MessagesWindow returns a window of the complete history — everything from an
// absolute index, or from just after the k-th-to-last compaction checkpoint —
// plus the absolute index of the first message returned and the full log's
// length, without materializing what precedes the window when the store
// supports it. See store.MessageWindow.
func (s *Session) MessagesWindow(w store.MessageWindow) (msgs []types.Message, from, total int, err error) {
	return s.store.MessagesWindow(w)
}

// AllMessages returns the complete conversation history including pre-compaction messages.
// Use this for display purposes. The LLM only sees store.Messages() (from last compact offset).
func (s *Session) AllMessages() []types.Message {
	return s.store.AllMessages()
}

// syncMeta returns the full session metadata from the store (id, cwd, name,
// model, thinking, stats, timestamps), first draining any delegated cost
// (Subagent/Fetch condensing) that finished in the background after this
// session's last turn — see syncStats()'s doc comment for why this matters.
//
// Unexported: takes s.mu up front purely to drain pendingDelegatedCost, so
// it must never be called from inside a tool executor OR from any caller
// that might race a running turn (it would simply queue behind s.mu for as
// long as the turn takes — confirmed live as a real bug against
// GET /api/sessions/{id}/info before this was privatized: a request against
// a busy session blocked 9.9s–60s+ depending on the turn, an actual
// regression against that endpoint's own documented "fast, read-only
// snapshot" contract). Meta() (the lock-free accessor every external caller
// should use instead) exists precisely so nobody outside harness's own
// internals needs this. Currently has no caller left outside its own
// package's tests — kept as the one place that pairs "read full metadata"
// with "drain+persist any pending delegated cost" in a single locked
// section, in case a future internal need (e.g. a fork/rename path that
// also wants a freshly-drained snapshot) arises without re-deriving this
// logic.
func (s *Session) syncMeta() store.SessionMeta {
	s.mu.Lock()
	if s.drainPendingDelegatedCost() {
		s.persistStatsLocked()
		s.snapshotStatsLocked()
	}
	s.mu.Unlock()

	m := s.store.Meta()
	// Always inject current context window so it's available before the first turn
	if s.contextWindow > 0 && m.Stats.ContextWindow == 0 {
		m.Stats.ContextWindow = s.contextWindow
	}
	return m
}

// Meta returns a session-metadata snapshot WITHOUT ever taking s.mu — the
// lock promptSync holds for the entire duration of a running turn. This is
// the SDK's public, always-safe way to read session metadata: safe to call
// from anywhere, including from inside a tool executor (see Model()'s doc
// comment for why that distinction matters) or an HTTP handler that might
// be racing a running turn (GET /api/sessions/{id}/info and
// GET /api/sessions/{id} are built on exactly this).
//
// This is NOT simply syncMeta() with the lock removed — Model/Thinking/
// Stats/MaxIterations are overwritten with their own dedicated lock-free
// accessors (the same atomic.Value/atomic.Int64 snapshots Model() et al.
// already use so the Subagent tool's executor can read live session state
// from inside a running turn), so a caller mid-turn sees the CURRENT
// values, not whatever was last persisted before this turn started.
// s.store.Meta() itself is still called to get the fields that only ever
// live in the store (ID, CWD, Name, CreatedAt, LastActiveAt, CompactOffset,
// CompactCount) — this takes the store.Session's OWN mutex, a short-lived
// lock never held for an entire turn (the same one AllMessages() already
// takes this way), not agent.Session's s.mu.
//
// One trade-off, accepted deliberately: pendingDelegatedCost (Subagent/
// Fetch cost accounting from a delegated execution that finished in the
// background) is NOT drained here. Draining requires s.mu
// (drainPendingDelegatedCost mutates s.stats, which is only ever safe to
// touch under that lock) — exactly the blocking this exists to avoid.
// Stats() already carries this same staleness window for any concurrent
// reader (see its own doc comment), so this isn't a new gap.
func (s *Session) Meta() store.SessionMeta {
	m := s.store.Meta()
	m.Model = s.Model()
	m.Thinking = s.Thinking()
	m.Stats = s.Stats()
	m.MaxIterations = s.MaxIterations()
	if s.contextWindow > 0 && m.Stats.ContextWindow == 0 {
		m.Stats.ContextWindow = s.contextWindow
	}
	return m
}

// Close flushes and closes the store, and removes the session from its agent's
// active set (so the scheduler no longer routes prompts to it).
//
// Order: (1) the session is marked closed (Prompt now drops) and its life
// context is cancelled, which unwinds every live sub-agent; (2) Close waits
// (bounded) for those sub-agents to finish their cleanup, so each one's
// subagent_stop reaches the handler, channels and watchers while they still
// exist and Subagents() is empty; (3) channels stop, the session leaves its
// agent, the watchers are closed, the store is closed.
func (s *Session) Close() error {
	s.shutdownSubagents()
	s.shutdownTasks()
	s.closeChannels()
	if s.agent != nil {
		s.agent.unregisterSession(s.id)
	}
	s.watchers.closeAll()
	return s.store.Close()
}

// ── Internals ───────────────────────────────────────────────────────────

// pendingToolCall holds a tool call collected during streaming, ready for parallel execution.
type pendingToolCall struct {
	toolID   string
	toolName string
	toolArgs json.RawMessage
}

// runStream is one ReAct iteration: stream LLM → collect tool calls → execute all in parallel.
func (s *Session) runStream(ctx context.Context, req *types.Request) (*types.Response, []types.ToolResult, error) {
	var (
		hadThinking  bool
		hadText      bool
		pendingCalls []pendingToolCall
		// emitted is set the moment this attempt surfaces CONTENT to clients
		// (a text/thinking delta or a tool call) — after that a retry could
		// duplicate or contradict what they already rendered, so the error is
		// final. Usage/done events don't count: they render nothing (an empty
		// completion still sends them, and must stay retryable).
		emitted bool
	)

	var resp *types.Response
	var err error
	for attempt := 1; ; attempt++ {
		s.sentMsgs = len(req.Messages) // what this request's usage report will count
		resp, err = s.provider.CompleteStream(ctx, req, func(se types.StreamEvent) {
			switch se.Type {
			case types.StreamThinkingDelta, types.StreamTextDelta, types.StreamToolStart,
				types.StreamToolDelta, types.StreamToolEnd:
				emitted = true
			}
			s.handleStreamEvent(se, &hadThinking, &hadText, &pendingCalls)
		})
		// A stream that completed cleanly but produced NOTHING (no text, no
		// reasoning, no tool call) is a failed attempt, not a final answer:
		// persisting it stored {"role":"assistant","parts":null} and ended
		// the turn silently mid-task. Treat it as transient (re-asking with
		// the same history usually yields a real reply).
		if err == nil && (resp == nil || !resp.Message.HasContent()) {
			err = ErrEmptyResponse
		}
		if err == nil || emitted || ctx.Err() != nil || !isTransientNetworkError(err) || attempt >= llmMaxAttempts {
			break
		}
		// Transient network failure before anything streamed: retry on a new
		// connection (the provider transport discards a dead one), telling
		// clients so it's visible rather than a silent stall.
		s.emit(types.Event{Type: types.EventRetry, Attempt: attempt + 1, MaxAttempts: llmMaxAttempts, Message: err.Error()})
		select {
		case <-ctx.Done():
		case <-time.After(llmRetryBackoff(attempt)):
		}
		if ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return resp, nil, err
	}
	if held := s.heldTools; len(held) > 0 {
		s.heldTools = nil
		if s.holdTools {
			return resp, nil, errNoSummary
		}
		for _, e := range held {
			s.emit(e)
		}
	}
	return s.runPendingTools(ctx, resp, pendingCalls, req.Tools)
}

// errNoSummary: at the iteration limit, the model called a tool without writing
// the summary. Nothing of that answer was shown nor run.
var errNoSummary = errors.New("tool call without a summary")

// dropToolCalls removes an answer's tool calls, never shown nor run.
func dropToolCalls(resp *types.Response) {
	resp.ToolCalls = nil
	parts := resp.Message.Parts[:0:0]
	for _, p := range resp.Message.Parts {
		if p.ToolCall == nil {
			parts = append(parts, p)
		}
	}
	resp.Message.Parts = parts
}

// emitTool emits an event of a tool call the model is streaming, or holds it
// while the summary at the iteration limit has no text yet (see
// requestProgressUpdate): a question shown before the summary cannot be taken
// back.
func (s *Session) emitTool(e types.Event) {
	if s.holdTools {
		s.heldTools = append(s.heldTools, e)
		return
	}
	s.emit(e)
}

// handleStreamEvent translates one provider stream event into session events
// (runStream's callback body).
func (s *Session) handleStreamEvent(se types.StreamEvent, hadThinkingP, hadTextP *bool, pendingCallsP *[]pendingToolCall) {
	hadThinking, hadText, pendingCalls := *hadThinkingP, *hadTextP, *pendingCallsP
	defer func() { *hadThinkingP, *hadTextP, *pendingCallsP = hadThinking, hadText, pendingCalls }()
	{
		switch se.Type {
		case types.StreamThinkingDelta:
			s.emit(types.Event{Type: types.EventStreamThinkingDelta, Delta: se.Delta})
			hadThinking = true

		case types.StreamTextDelta:
			if hadThinking && !hadText {
				s.emit(types.Event{Type: types.EventStreamThinkingEnd})
				hadThinking = false
			}
			s.emit(types.Event{Type: types.EventStreamTextDelta, Delta: se.Delta})
			hadText = true
			if !s.holdAll && strings.TrimSpace(se.Delta) != "" {
				s.holdTools = false // the summary is there: its question may follow
			}

		case types.StreamToolStart:
			if hadThinking {
				s.emit(types.Event{Type: types.EventStreamThinkingEnd})
				hadThinking = false
			}
			if hadText {
				s.emit(types.Event{Type: types.EventStreamTextEnd})
				hadText = false
			}
			s.emitTool(types.Event{Type: types.EventToolStart, ToolID: se.ToolID, ToolName: se.ToolName})

		case types.StreamToolDelta:
			s.emitTool(types.Event{Type: types.EventToolArgsDelta, ToolID: se.ToolID, ToolName: se.ToolName, Delta: se.Delta})

		case types.StreamToolEnd:
			// Emit tool_call event (args finalized) then queue for parallel execution
			if len(se.ToolArgs) > 0 {
				s.emitTool(types.Event{Type: types.EventToolCall, ToolID: se.ToolID, ToolName: se.ToolName, ToolArgs: string(se.ToolArgs)})
				pendingCalls = append(pendingCalls, pendingToolCall{
					toolID:   se.ToolID,
					toolName: se.ToolName,
					toolArgs: se.ToolArgs,
				})
			}

		case types.StreamUsage:
			if hadThinking {
				s.emit(types.Event{Type: types.EventStreamThinkingEnd})
				hadThinking = false
			}
			s.updateStats(se)

		case types.StreamDone:
			if hadText {
				s.emit(types.Event{Type: types.EventStreamTextEnd})
				hadText = false
			}

		case types.StreamError:
			// Do NOT emit EventError here — runStream returns this same error
			// to promptSync, which emits EventError via errorEvent(err). Emitting
			// here too produces a duplicate error message in the TUI.
		}
	}
}

// maxSummaryCorrections is how many answers without a summary, at the iteration
// limit, get another request.
const maxSummaryCorrections = 2

// errToolWithheld is what the model gets for a tool the request did not offer.
var errToolWithheld = errors.New("not run: the tool calls of this turn are used up. Write the answer you were asked for, without this tool")

// withheld reports whether a call names a tool the session has but THIS request
// did not offer: it must not run. It happens at the iteration limit, where the
// request offers Ask at most and a model with a history full of Bash calls
// makes one more (MiniMax, 6 of 24 runs).
func (s *Session) withheld(name string, offered []types.ToolDef) bool {
	for _, d := range offered {
		if d.Name == name {
			return false
		}
	}
	return s.tools.Get(name).Def.Name != ""
}

// runPendingTools executes all tool calls collected from one stream in
// parallel, emitting results as they complete.
func (s *Session) runPendingTools(ctx context.Context, resp *types.Response, pendingCalls []pendingToolCall, offered []types.ToolDef) (*types.Response, []types.ToolResult, error) {
	if len(pendingCalls) == 0 {
		return resp, nil, nil
	}

	var (
		wg            sync.WaitGroup
		resultsMu     sync.Mutex
		streamResults []types.ToolResult
	)

	for _, call := range pendingCalls {
		call := call // capture
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			// The tool's ctx carries the session (agent.SessionID), as a
			// channel's Listen ctx does for SessionName.
			toolCtx := context.WithValue(ctx, sessionCtxKey{}, s)
			var (
				output  string
				images  []types.ImageData
				execErr error
			)
			if s.withheld(call.toolName, offered) {
				execErr = errToolWithheld
			} else {
				output, images, execErr = s.tools.Run(toolCtx, call.toolName, call.toolArgs)
			}
			dur := time.Since(start)
			// If ctx was cancelled (Stop), skip emitting — EventStop handles it
			if ctx.Err() != nil {
				return
			}
			isErr := execErr != nil
			// A failing tool may return an empty output with the message carried in
			// execErr (e.g. MCP tools do `return "", err`). Providers reject a
			// tool_result that is is_error=true with empty content (Anthropic 400),
			// so surface the error text as the output.
			if isErr && output == "" {
				output = execErr.Error()
			}
			// Safety-net truncation for tools we don't control (e.g. MCP servers).
			// Built-in tools already truncate with their own head/tail strategy and
			// are no-ops here (already within limits). Prevents a giant tool result
			// from blowing the model's context; the full output is saved to a temp
			// file and the model is told where to find it.
			output = tools.ApplyTruncation(call.toolName, output, true)
			s.emit(types.Event{Type: types.EventToolResult, ToolID: call.toolID, ToolName: call.toolName, Output: output, Duration: dur, IsError: isErr})
			resultsMu.Lock()
			streamResults = append(streamResults, types.ToolResult{ID: call.toolID, Output: output, Images: images, IsErr: isErr})
			resultsMu.Unlock()
		}()
	}
	wg.Wait() // wait for ALL tools before next ReAct iteration

	return resp, streamResults, nil
}

// updateStats accumulates token counts, calculates cost and context%, then emits EventTokens.
// Called on StreamUsage. Must be called while mu is held (we're inside Prompt's lock).
func (s *Session) updateStats(se types.StreamEvent) {
	// Fold in whatever delegated cost (Subagent/Fetch condensing) queued up
	// since the last turn — see addDelegatedCost's doc comment. Harmless
	// no-op when nothing is pending.
	s.drainPendingDelegatedCost()

	// Accumulate
	s.stats.InputTokens += se.InputTokens
	s.stats.OutputTokens += se.OutputTokens
	s.stats.CacheRead += se.CacheRead
	s.stats.CacheWrite += se.CacheWrite

	// Cost for this turn (per million tokens)
	turnCost := (float64(se.InputTokens)*s.pricing.InputPrice +
		float64(se.OutputTokens)*s.pricing.OutputPrice +
		float64(se.CacheRead)*s.pricing.CacheRead +
		float64(se.CacheWrite)*s.pricing.CacheWrite) / 1_000_000
	s.stats.CostUSD += turnCost

	// Context usage = (fresh input + cache reads + cache writes) / context window.
	//
	// All three count because all three were sent to the model as context on
	// this request — they're just billed differently. Anthropic's own field
	// name says it outright: cache_creation_input_tokens (our CacheWrite) is
	// INPUT that was additionally written to the cache.
	//
	// CacheWrite was missing here, and it was not a cosmetic bug: on a turn
	// that (re)writes the cache — the norm right after a compaction, a model
	// switch, or any system-prompt change — Anthropic reports nearly the whole
	// context as cache_creation and only a handful of fresh input tokens. A
	// real field report showed 2 fresh + 0 read + 827.6k written on a 1M
	// window: this formula produced 0.0002% (footer read "0.0%") while the
	// true occupancy was 82.8%, matching the 82.7% persisted from the turn
	// before — the context had not shrunk at all, the accounting had lost it.
	//
	// Because ContextUsage >= autoCompactThreshold is what triggers the
	// mid-turn auto-compact (see promptSync), under-counting here meant the guard could stay silent
	// while the real context ran to the window limit — losing the turn to a
	// provider overflow error instead of compacting in time.
	s.lastInputTokens = se.InputTokens + se.CacheRead + se.CacheWrite
	s.lastInputTokensVal.Store(int64(s.lastInputTokens)) // lock-free snapshot for ContextBreakdown()
	s.countedMsgs = s.sentMsgs                           // the delta boundary: messages this count covers
	s.stats.ContextWindow = s.contextWindow              // persist current model's context window
	if s.contextWindow > 0 {
		s.stats.ContextUsage = float64(s.lastInputTokens) / float64(s.contextWindow)
	}

	// Persist stats to store
	s.persistStatsLocked()
	s.snapshotStatsLocked()

	// Emit enriched EventTokens to handler
	s.emit(types.Event{
		Type: types.EventTokens,
		Tokens: types.TokenUsage{
			// Live context: raw tokens for ACP's usage_update{used,size}, the
			// same number as a ratio for the TUI footer's "%/window".
			Input:         s.lastInputTokens, // fresh + cache read + cache write
			ContextUsage:  s.stats.ContextUsage,
			ContextWindow: s.contextWindow,
			// Session history: the SAME values SessionStats persists, so a
			// client that loaded stats on resume keeps seeing that semantic
			// (per-turn values here used to silently replace the session
			// totals a resuming footer had just loaded).
			TotalInput:  s.stats.InputTokens,
			TotalOutput: s.stats.OutputTokens,
			CacheRead:   s.stats.CacheRead,
			CacheWrite:  s.stats.CacheWrite,
			CostUSD:     s.stats.CostUSD,
		},
	})
}

// requestProgressUpdate makes a final LLM call when max iterations is reached.
// Asks the model to summarize progress and check with the user on next steps.
// The response IS streamed to the frontend via EventStreamTextDelta.
func (s *Session) requestProgressUpdate(ctx context.Context) (string, error) {
	// Inject summary request into history. Mark it as system-generated so
	// frontends that replay history (e.g. the TUI on resume) can render it
	// as a notice instead of as a user message the human never typed.
	//
	// With the Ask tool, the model writes the summary and asks with it how to go
	// on: the only tool of this request. Without it, a text-only request.
	prompt, summaryTools := maxIterationsPrompt, []types.ToolDef(nil)
	if s.agent.askEnabled() {
		prompt, summaryTools = maxIterationsAskPrompt, []types.ToolDef{tools.Ask().Def}
	}
	msg := types.NewUserTextMessage(prompt)
	msg.Meta = &types.MessageMeta{IsSystemGenerated: true}
	if err := s.store.AddMessage(msg); err != nil {
		return "", err
	}

	// LLM call with no tools (Ask at most) — a text response.
	//
	// Strip inline images from the history first, for exactly the reason
	// generateCompactionSummary already does (see its own comment): a summary
	// only needs TEXT, and Anthropic rejects a request whose history carries
	// several large images together with
	//   "At least one of the image dimensions exceed max allowed size for
	//    many-image requests: 2000 pixels" (HTTP 400).
	// stripImages replaces every image with a "[image: <mime>]" placeholder,
	// preserving the conversational structure (and the fact that an image was
	// there) without shipping any base64 payload. The on-disk store is never
	// modified — this only shapes the wire payload.
	//
	// This path is MORE exposed to the limit than any other, which is why it
	// was the one failing in the field: the ReAct loop above uses
	// stripOldTurnImages, which deliberately PRESERVES the current turn's
	// images so the model can see what was just shared. After ~120 iterations
	// the "current turn" can have accumulated many of them, and this final
	// call used to send every single one at full size.
	//
	// corrections are the answers without a summary and what the model was told:
	// part of the next request only, never stored nor shown.
	var corrections []types.Message
	// kept is a question asked without a summary: it is shown after the summary,
	// which is then requested with no tool to call.
	var kept *types.ToolCall
	buildSummaryReq := func() *types.Request {
		req := &types.Request{
			SystemPrompt: s.systemPrompt,
			Model:        s.modelID,
			Messages:     append(withOrigins(stripImages(withoutEmptyAssistant(s.store.Messages()))), corrections...),
			Tools:        summaryTools,

			SafetyIdentifier: s.agent.safetyIdentifier(),
		}
		req.MaxTokens = requestMaxTokens(s.maxTokens, s.contextWindow, estimateInputTokens(s.lastInputTokens, s.countedMsgs, req))
		return req
	}
	req := buildSummaryReq()
	compactedOnce := false

	// Retry the summary call, same 3-attempts-with-backoff shape
	// generateCompactionSummary already uses (see its loop) — and for the same
	// reason: this is a single, unrepeatable LLM call at the very end of a
	// long turn, so a transient failure (OAuth token refresh landing mid-call,
	// a 429, a dropped connection) permanently costs the user the ONLY report
	// of ~120 iterations of work. It used to have no retry at all, which is
	// exactly how a summary went missing in the field while the
	// "reached the N-iteration limit" warning had already been shown.
	//
	// A retry is safe here even though this call STREAMS to the frontend
	// (unlike generateCompactionSummary, which accumulates silently): a
	// failed attempt emits at most a partial text run, and the frontends
	// append streamed deltas into the live block, so a retry continues in the
	// same block rather than corrupting state. Losing the summary entirely is
	// strictly worse than a rare duplicated fragment.
	const maxSummaryAttempts = 3
	var (
		resp    *types.Response
		results []types.ToolResult
		lastErr error
	)
	for attempt := 0; attempt < maxSummaryAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(llmRetryBackoff(attempt)): // 2s, 4s
			}
		}
		var err error
		// A tool call is held until the summary has text. After the last
		// correction it goes through: a question alone is better than an error.
		// With a question already kept, no other call is shown nor run.
		mayCorrect := len(corrections) < 2*maxSummaryCorrections
		s.holdTools, s.holdAll, s.heldTools = mayCorrect || kept != nil, kept != nil, nil
		resp, results, err = s.runStream(ctx, req)
		s.holdTools, s.holdAll, s.heldTools = false, false, nil
		if errors.Is(err, errNoSummary) && kept != nil && (!mayCorrect || strings.TrimSpace(resp.Text) != "") {
			dropToolCalls(resp)
			err = nil
		}
		if errors.Is(err, errNoSummary) {
			tell := toolWithoutSummary
			if c, ok := s.questionIn(resp); ok && kept == nil {
				kept, summaryTools, tell = &c, nil, askKeptForSummary
			}
			told := make([]types.ToolResult, 0, len(resp.ToolCalls))
			for _, c := range resp.ToolCalls {
				told = append(told, types.ToolResult{ID: c.ID, Output: tell, IsErr: true})
			}
			corrections = append(corrections, resp.Message, types.NewToolResultMessage(told))
			req = buildSummaryReq()
			attempt = -1 // a new request, with its own attempts
			continue
		}
		if err == nil {
			lastErr = nil
			break
		}
		lastErr = err
		// A cancelled ctx (user Stop) is final — retrying can't succeed and
		// would just burn the backoff waiting. Surface it immediately.
		if ctx.Err() != nil {
			return "", err
		}
		// Context overflow: retrying the same request can't succeed —
		// compact ONCE and retry the rebuilt (smaller) one; a second
		// overflow is final.
		if isContextOverflowError(err) {
			if compactedOnce {
				return "", err
			}
			compactedOnce = true
			s.emit(types.Event{Type: types.EventRetry, Attempt: attempt + 2, MaxAttempts: maxSummaryAttempts,
				Message: "context too large, compacting and retrying: " + err.Error()})
			if cerr := s.compact(ctx); cerr != nil {
				return "", err
			}
			req = buildSummaryReq()
		}
	}
	if lastErr != nil && kept != nil {
		// The summary failed, the question did not: it still says how to go on.
		resp, results, lastErr = &types.Response{Message: types.NewAssistantToolCallMessage("", "", "", nil)}, nil, nil
	}
	if lastErr != nil {
		return "", lastErr
	}

	// Guard against providers that return an empty response when asked for a
	// progress summary (e.g. some OpenAI-compatible endpoints ignore Tools:nil
	// or fail to emit content deltas). Returning an error lets drainFollowUps
	// emit EventError so the user sees something instead of a silent stop.
	// Checked BEFORE storing: an empty assistant message must never be
	// persisted (it used to land as {"role":"assistant","parts":null}).
	if kept != nil && s.asked(resp, results) == "" {
		c := *kept
		s.emit(types.Event{Type: types.EventToolStart, ToolID: c.ID, ToolName: c.Name})
		s.emit(types.Event{Type: types.EventToolCall, ToolID: c.ID, ToolName: c.Name, ToolArgs: string(c.Input)})
		_, res, err := s.runPendingTools(ctx, resp, []pendingToolCall{{toolID: c.ID, toolName: c.Name, toolArgs: c.Input}}, []types.ToolDef{tools.Ask().Def})
		if err != nil {
			return "", err
		}
		if len(res) > 0 { // none when the turn was stopped meanwhile
			resp.ToolCalls = append(resp.ToolCalls, c)
			resp.Message.Parts = append(resp.Message.Parts, types.ContentPart{ToolCall: &c})
			results = append(results, res...)
		}
	}
	// A question alone is an answer: the person is told how to go on.
	question := s.asked(resp, results)
	if resp.Text == "" && question == "" {
		return "", fmt.Errorf("model returned an empty summary; conversation capped at %d iterations", s.maxIterations)
	}

	if err := s.store.AddMessage(resp.Message); err != nil {
		return "", err
	}
	// A call without its result would be an orphan the next request replays.
	if len(results) > 0 {
		if err := s.store.AddMessage(types.NewToolResultMessage(results)); err != nil {
			return "", err
		}
	}
	if question != "" {
		return withQuestion(resp.Text, question), nil
	}
	return resp.Text, nil
}

func (s *Session) emit(e types.Event) {
	switch e.Type {
	case types.EventReceivedPrompt, types.EventFollowUpStart:
		s.turnOrigin.Store(e.PromptOrigin())
	case types.EventTurnEnd:
		s.turnOrigin.Store(types.Origin{})
	}
	if s.channels != nil {
		s.channels.tap(e)
	}
	if s.handler != nil {
		s.handler(e)
	}
	s.watchers.deliver(e)
}

// stripOldTurnImages strips inline images from all turns except the current one.
//
// "Current turn" = all messages after the last assistant message that has no
// tool_calls (i.e. the terminal response of the previous turn). Everything
// before that boundary already had its images processed by the model in a
// previous request — sending them again wastes tokens and, for providers like
// Anthropic, triggers a 400 when multiple large images exceed 2000px.
//
// Images in the current turn are always preserved so the model can analyse
// whatever was just shared (pasted screenshot, Read tool result, etc.).
//
// The on-disk store is never modified — this only affects the wire payload.
// buildTurnRequest assembles a ReAct iteration's request from the CURRENT
// history, with max_tokens bounded by the room left in the window (see
// requestMaxTokens). Images are stripped from all turns but the current one
// (providers like Anthropic reject many large images across the history; the
// current turn keeps them so the model sees what was just shared). Caller
// holds s.mu.
func (s *Session) buildTurnRequest() *types.Request {
	req := &types.Request{
		SystemPrompt:  s.systemPrompt,
		Model:         s.modelID,
		Messages:      withOrigins(stripOldTurnImages(withoutEmptyAssistant(s.store.Messages()))),
		Tools:         s.tools.Definitions(),
		ThinkingLevel: s.thinkingLvl,
		// Resolved per request (see Agent.safetyIdentifier); never stored.
		SafetyIdentifier: s.agent.safetyIdentifier(),
	}
	req.MaxTokens = requestMaxTokens(s.maxTokens, s.contextWindow, estimateInputTokens(s.lastInputTokens, s.countedMsgs, req))
	return req
}

// withoutEmptyAssistant drops assistant messages with no content from a
// request's history. Older versions could persist one ({"parts":null});
// they stay in the store (so absolute message indices never shift) but must
// never be replayed — several providers reject an empty assistant turn.
func withoutEmptyAssistant(msgs []types.Message) []types.Message {
	out := msgs[:0:0]
	for _, m := range msgs {
		if m.Role == types.RoleAssistant && !m.HasContent() {
			continue
		}
		out = append(out, m)
	}
	return out
}

func stripOldTurnImages(msgs []types.Message) []types.Message {
	// Find the boundary: scan backward for the last assistant message without
	// tool_calls. Everything after that index is the current turn.
	boundary := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role != types.RoleAssistant {
			continue
		}
		hasToolCall := false
		for _, p := range m.Parts {
			if p.ToolCall != nil {
				hasToolCall = true
				break
			}
		}
		if !hasToolCall {
			boundary = i + 1 // current turn starts after this message
			break
		}
	}

	if boundary == 0 {
		// No previous terminal assistant message found — everything is the
		// current turn (first turn ever, or all messages are tool calls).
		// Nothing to strip.
		return msgs
	}

	result := make([]types.Message, len(msgs))
	copy(result, msgs) // keep current-turn messages (boundary..end) intact
	for i := 0; i < boundary; i++ {
		result[i] = stripImagesFromMessage(msgs[i])
	}
	return result
}

// stripImages returns a copy of msgs with all inline image parts replaced by a
// short placeholder text. Used by generateCompactionSummary to avoid provider
// errors when many large images are present in a single request (e.g. Anthropic
// rejects requests with multiple images exceeding 2000px in any dimension).
// ToolResult images are replaced with "[image omitted]" in the output string.
func stripImages(msgs []types.Message) []types.Message {
	result := make([]types.Message, len(msgs))
	for i, m := range msgs {
		result[i] = stripImagesFromMessage(m)
	}
	return result
}

// stripImagesFromMessage returns a copy of msg with all inline images replaced
// by a short placeholder text. The on-disk representation is never touched.
func stripImagesFromMessage(m types.Message) types.Message {
	stripped := types.Message{Role: m.Role, Meta: m.Meta}
	for _, p := range m.Parts {
		switch {
		case p.Image != nil:
			// Top-level image part (user message with pasted image).
			mime := p.Image.MimeType
			if mime == "" {
				mime = "image"
			}
			stripped.Parts = append(stripped.Parts, types.ContentPart{
				Text: "[image: " + mime + "]",
			})
		case p.ToolResult != nil && len(p.ToolResult.Images) > 0:
			// Tool result carrying inline images (e.g. Read tool on an image file).
			// Keep the text output, replace images with a per-image placeholder.
			tr := *p.ToolResult
			placeholder := ""
			for _, img := range tr.Images {
				mime := img.MimeType
				if mime == "" {
					mime = "image"
				}
				placeholder += "[image: " + mime + "] "
			}
			tr.Images = nil
			if tr.Output != "" {
				tr.Output = tr.Output + " " + placeholder
			} else {
				tr.Output = placeholder
			}
			stripped.Parts = append(stripped.Parts, types.ContentPart{ToolResult: &tr})
		default:
			stripped.Parts = append(stripped.Parts, p)
		}
	}
	return stripped
}

// ── Input channels ──────────────────────────────────────────────────────

// attachChannels starts the listeners of sc for this session (nil = none).
func (s *Session) attachChannels(sc *sessionChannels) error {
	if sc == nil {
		return nil
	}
	s.channels = sc
	if err := sc.start(s); err != nil {
		s.channels = nil
		return err
	}
	return nil
}

// closeChannels stops listening and releases the claims. Idempotent.
func (s *Session) closeChannels() {
	s.channels.close()
}

// Channels lists the conversations this session listens to (type, id and a
// readable name). Empty when it listens to none.
func (s *Session) Channels() []ChannelInfo { return s.channels.infos() }

// hasChannels reports whether every requested conversation is already bound
// to this live session (so asking for it again is a no-op, not a rebind).
func (s *Session) hasChannels(reqs []types.InputChannel) bool {
	if s.channels == nil || s.agent == nil {
		return false
	}
	for _, r := range reqs {
		ch := s.agent.channelOf(strings.TrimSpace(r.Type))
		if ch == nil {
			return false
		}
		id, err := ch.Resolve(context.Background(), strings.TrimSpace(r.Ref))
		if err != nil {
			return false
		}
		if s.channels.boundTo(ch.Type(), id) == nil {
			return false
		}
	}
	return true
}
