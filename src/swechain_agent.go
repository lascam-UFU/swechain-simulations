// swechain_agent.go
//
// Finite-State SWE Agent Runtime
// JSON-only, one-call-per-state, bbolt-backed memory + journaling, jscan+jsonparser parsing
// ------------------------------------------------------------------------------------------------
//
// All knobs come from agent.json (no ad-hoc env flags).
// - globals: { model, provider_url_env, provider_api_key_env, default_mcphost_config, logging.base_dir, system_prompt, mcphost{max_steps, extra_args} }
// - state_healing: { initial_backoff_ms, max_backoff_ms, max_retries, call_timeout_ms, max_tokens }
// - memory: <initial memory object> (used once if DB has no memory yet)
// - states[]: each with read_memory (view) + write_memory{target, allow[], mode} + prompts{current_state, next_state}
// - initial_state
//
// Build:
//
//	go build -o bin/swechain_agent ./src/swechain_agent.go
//
// Example run (your requested shape):
//
//	go run ./src/swechain_agent.go \
//	  -agent agent_101 \
//	  -spec ./config/agent.json \
//	  -trial ./trials/001 \
//	  -db ./runs/state/agent_101.bbolt \
//	  -agent-data "$(jq -c '.agents[100]' data/500_specialist/trial_001.json)"
//
// This also works under trial.go (it can pass -spec/-db/-trial/etc.).
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/charmbracelet/log"
	"github.com/looplab/fsm"
	"github.com/romshark/jscan/v2"
	bolt "go.etcd.io/bbolt"
)

/* =========================
   Config structures
========================= */

type AgentConfig struct {
	Globals      Globals        `json:"globals"`
	StateHealing StateHealing   `json:"state_healing"`
	Memory       map[string]any `json:"memory"`
	States       []StateSpec    `json:"states"`
	Initial      string         `json:"initial_state"`
}

type Globals struct {
	Model                    string  `json:"model"` // env var NAME or literal model id. If env var exists, its value wins.
	ProviderURLEnv           string  `json:"provider_url_env"`
	ProviderKeyEnv           string  `json:"provider_api_key_env"`
	DefaultMCPHostConfigPath string  `json:"default_mcphost_config"`
	Logging                  Logging `json:"logging"`
	SystemPrompt             string  `json:"system_prompt"`
	MCPHost                  MCPHost `json:"mcphost"`
}

type MCPHost struct {
	MaxSteps  int    `json:"max_steps"`  // -> --max-steps
	ExtraArgs string `json:"extra_args"` // appended as-is
}

type Logging struct {
	BaseDir string `json:"base_dir"`
}

// Retry policy: Full-jitter exponential backoff + caps
type StateHealing struct {
	InitialBackoffMs int `json:"initial_backoff_ms"`
	MaxBackoffMs     int `json:"max_backoff_ms"`
	MaxRetries       int `json:"max_retries"`
	CallTimeoutMs    int `json:"call_timeout_ms"`
	MaxTokens        int `json:"max_tokens"`
}

type StateSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	MaxLoops    int             `json:"max_loops"`
	ReadMemory  []string        `json:"read_memory"`
	WriteMemory WriteMemorySpec `json:"write_memory"`
	Prompts     Prompts         `json:"prompts"`
}

type WriteMemorySpec struct {
	Target string   `json:"target"` // e.g. "wallet" or "bids" (dot path allowed)
	Allow  []string `json:"allow"`  // keys within target allowed to be written
	Mode   string   `json:"mode"`   // "merge" (supported)
}

type Prompts struct {
	CurrentState CurrentStatePrompt `json:"current_state"`
	NextState    NextStatePrompt    `json:"next_state"`
}

type CurrentStatePrompt struct {
	Persona        string           `json:"persona"`
	Instructions   string           `json:"instructions"`
	StateLogic     string           `json:"state_logic"`
	SuggestedTools []string         `json:"suggested_tools"`
	FewShot        []FewShotExample `json:"few_shot"`
}

type FewShotExample struct {
	Situation string         `json:"situation"`
	ModelJSON map[string]any `json:"model_json"`
}

type NextStatePrompt struct {
	Allowed     []string `json:"allowed"`
	Fallback    string   `json:"fallback"`
	HandoffHint string   `json:"handoff_hint"`
}

/* =========================
   CLI
========================= */

type cliArgs struct {
	title, agentID, specPath, agentData, agentDataFile string
	dbPath, trialID                                    string
	strictConfig                                       bool

	// FSM visualization (looplab/fsm.Visualize)
	fsmDotOut          string
	fsmPdfOut          string
	fsmMode            string // "events" or "allowed"
	fsmIncludeFallback bool
	fsmStripLabels     bool

	// Graphviz clarity/layout knobs (forwarded to dot)
	fsmEngine        string // dot|neato|fdp|sfdp|twopi|circo
	fsmRankdir       string // LR|TB|RL|BT (for dot)
	fsmNodesep       string // inches
	fsmRanksep       string // inches
	fsmOverlap       string // false|scale|prism|...
	fsmSplines       string // true|ortho|polyline|false
	fsmConcentrate   string // true|false
	fsmNodeShape     string // box|ellipse|circle|...
	fsmNodeFont      string
	fsmNodeFontSize  string
	fsmEdgeFont      string
	fsmEdgeFontSize  string
	fsmEdgeMinLen    string
	fsmLabelDistance string
	fsmArrowSize     string

	// Optional unflatten pre-pass
	fsmUseUnflatten bool
	fsmUnflattenL   string
	fsmUnflattenC   string
}

func parseFlags() (*cliArgs, error) {
	a := &cliArgs{}
	flag.StringVar(&a.title, "t", "agent_min", "Title (unused; default agent id)")
	flag.StringVar(&a.agentID, "agent", "", "Agent/User ID (default: from -t)")
	flag.StringVar(&a.specPath, "spec", "./config/agent.json", "Path to JSON FSM spec")
	flag.StringVar(&a.dbPath, "db", "", "Path to bbolt DB file (default: runs/state/<agent>.bbolt)")
	flag.StringVar(&a.trialID, "trial", "", "Optional trial/session tag (stored in DB meta)")
	flag.StringVar(&a.agentData, "agent-data", "", "Inline agent data (JSON)")
	flag.StringVar(&a.agentDataFile, "agent-data-file", "", "Path to agent data JSON file")
	flag.BoolVar(&a.strictConfig, "strict-config", false, "Disallow unknown fields in the agent spec")

	// FSM viz flags
	flag.StringVar(&a.fsmDotOut, "fsm-dot-out", "", "Emit FSM DOT (path). If set, the agent will output a DOT diagram and exit.")
	flag.StringVar(&a.fsmPdfOut, "fsm-pdf-out", "", "Render FSM PDF (path) using Graphviz. If set, the agent will render a PDF and exit.")
	flag.StringVar(&a.fsmMode, "fsm-mode", "events", "FSM topology: events (fully connected like runtime) | allowed (only prompts.next_state.allowed)")
	flag.BoolVar(&a.fsmIncludeFallback, "fsm-include-fallback", true, "In allowed mode, include fallback edges as transitions")
	flag.BoolVar(&a.fsmStripLabels, "fsm-strip-labels", false, "Strip edge labels from DOT before rendering (declutter)")

	flag.StringVar(&a.fsmEngine, "fsm-engine", "dot", "Graphviz engine: dot|neato|fdp|sfdp|twopi|circo")
	flag.StringVar(&a.fsmRankdir, "fsm-rankdir", "LR", "Graphviz rank direction (dot): LR|TB|RL|BT")
	flag.StringVar(&a.fsmNodesep, "fsm-nodesep", "0.8", "Graphviz nodesep (inches)")
	flag.StringVar(&a.fsmRanksep, "fsm-ranksep", "1.0", "Graphviz ranksep (inches)")
	flag.StringVar(&a.fsmOverlap, "fsm-overlap", "false", "Graphviz overlap handling (e.g., false|scale|prism)")
	flag.StringVar(&a.fsmSplines, "fsm-splines", "true", "Graphviz edge splines: true|ortho|polyline|false")
	flag.StringVar(&a.fsmConcentrate, "fsm-concentrate", "true", "Graphviz concentrate (merge parallel edges)")
	flag.StringVar(&a.fsmNodeShape, "fsm-node-shape", "box", "Graphviz node shape (box|ellipse|circle|record|...)")
	flag.StringVar(&a.fsmNodeFont, "fsm-node-font", "Helvetica", "Graphviz node font")
	flag.StringVar(&a.fsmNodeFontSize, "fsm-node-fontsize", "10", "Graphviz node font size")
	flag.StringVar(&a.fsmEdgeFont, "fsm-edge-font", "Helvetica", "Graphviz edge font")
	flag.StringVar(&a.fsmEdgeFontSize, "fsm-edge-fontsize", "9", "Graphviz edge font size")
	flag.StringVar(&a.fsmEdgeMinLen, "fsm-edge-minlen", "1", "Graphviz edge minimum length (ranks)")
	flag.StringVar(&a.fsmLabelDistance, "fsm-labeldistance", "1.4", "Graphviz edge label distance")
	flag.StringVar(&a.fsmArrowSize, "fsm-arrowsize", "0.7", "Graphviz arrow size")

	flag.BoolVar(&a.fsmUseUnflatten, "fsm-unflatten", false, "Run DOT through unflatten before rendering (dot only)")
	flag.StringVar(&a.fsmUnflattenL, "fsm-unflatten-levels", "3", "unflatten -l value")
	flag.StringVar(&a.fsmUnflattenC, "fsm-unflatten-c", "8", "unflatten -c value")

	return a, flag.CommandLine.Parse(os.Args[1:])
}

/* =========================
   Runner
========================= */

type Runner struct {
	cfg     AgentConfig
	agentID string
	runID   string
	runTS   int64
	trialID string

	log *log.Logger

	machine     *fsm.FSM
	stateByName map[string]*StateSpec
	loopsIn     map[string]int

	db *bolt.DB // durable memory + journal

	// Host resolution (from agent.json + env indirection)
	resolvedModel string
	resolvedURL   string
	resolvedKey   string

	seq uint64
}

func (r *Runner) nextSeq() uint64 { r.seq++; return r.seq }

/* =========================
   Buckets
========================= */

var (
	bktMeta    = []byte("meta")
	bktMemory  = []byte("memory")
	bktAgent   = []byte("agent")
	bktJournal = []byte("journal")
)

/* =========================
   main
========================= */

func main() {
	console := log.New(os.Stdout)
	console.SetLevel(log.InfoLevel)
	console.SetReportTimestamp(false)
	console.SetPrefix("AGENT")

	args, err := parseFlags()
	if err != nil {
		console.Error("flag_parse_error", "err", err)
		os.Exit(2)
	}

	agentID := args.agentID
	if agentID == "" {
		agentID = args.title
	}

	agentData := args.agentData
	if agentData == "" && strings.TrimSpace(args.agentDataFile) != "" {
		if b, rerr := os.ReadFile(args.agentDataFile); rerr == nil {
			agentData = string(b)
		} else {
			console.Error("read agent-data-file", "err", rerr)
			os.Exit(1)
		}
	}

	cfg, perr := loadConfig(args.specPath, args.strictConfig)
	if perr != nil {
		console.Error("parse config", "err", perr)
		os.Exit(1)
	}
	if strings.TrimSpace(cfg.Initial) == "" {
		console.Error("initial_state_missing", "hint", "set initial_state in agent.json")
		os.Exit(1)
	}

	// If visualization flags are set, generate diagram and exit early (no DB/run).
	if strings.TrimSpace(args.fsmDotOut) != "" || strings.TrimSpace(args.fsmPdfOut) != "" {
		if err := emitFSMDiagramViaLooplab(cfg, *args); err != nil {
			console.Error("fsm_visualize_error", "err", err)
			os.Exit(1)
		}
		return
	}

	// DB path default if not provided
	if strings.TrimSpace(args.dbPath) == "" {
		base := expandBase(cfg.Globals.Logging.BaseDir)
		_ = os.MkdirAll(filepath.Join(base, "state"), 0o755)
		args.dbPath = filepath.Join(base, "state", sanitize(agentID)+".bbolt")
	}

	r, rerr := NewRunner(cfg, agentID, args.trialID, args.dbPath, agentData, console)
	if rerr != nil {
		console.Error("init runner", "err", rerr)
		os.Exit(1)
	}
	defer r.Close()

	if err := r.Run(context.Background()); err != nil && !errors.Is(err, context.Canceled) {
		console.Error("run error", "err", err)
		os.Exit(1)
	}
}

/* =========================
   FSM visualize (looplab/fsm)
========================= */

// emitFSMDiagramViaLooplab builds a temporary FSM and emits DOT/PDF using looplab/fsm.Visualize and Graphviz.
func emitFSMDiagramViaLooplab(cfg AgentConfig, a cliArgs) error {
	stateNames := make([]string, 0, len(cfg.States))
	byName := map[string]StateSpec{}
	for _, st := range cfg.States {
		stateNames = append(stateNames, st.Name)
		byName[st.Name] = st
	}
	var events []fsm.EventDesc

	switch strings.ToLower(strings.TrimSpace(a.fsmMode)) {
	case "events", "":
		// Fully connected events (matches runtime)
		for _, dst := range stateNames {
			events = append(events, fsm.EventDesc{
				Name: "to_" + dst,
				Src:  append([]string{}, stateNames...),
				Dst:  dst,
			})
		}
	case "allowed":
		for _, src := range stateNames {
			st := byName[src]
			seen := map[string]struct{}{}
			for _, dst := range st.Prompts.NextState.Allowed {
				dst = strings.TrimSpace(dst)
				if dst == "" {
					continue
				}
				if _, ok := seen[dst]; ok {
					continue
				}
				seen[dst] = struct{}{}
				events = append(events, fsm.EventDesc{
					Name: src + "_to_" + dst,
					Src:  []string{src},
					Dst:  dst,
				})
			}
			if a.fsmIncludeFallback {
				fb := strings.TrimSpace(st.Prompts.NextState.Fallback)
				if fb != "" {
					events = append(events, fsm.EventDesc{
						Name: src + "_fallback_to_" + fb,
						Src:  []string{src},
						Dst:  fb,
					})
				}
			}
		}
	default:
		return fmt.Errorf("unknown -fsm-mode=%q (use events|allowed)", a.fsmMode)
	}

	m := fsm.NewFSM(cfg.Initial, events, fsm.Callbacks{})
	dot := fsm.Visualize(m)
	if a.fsmStripLabels {
		dot = removeEdgeLabels(dot)
	}

	// Write DOT if requested
	if path := strings.TrimSpace(a.fsmDotOut); path != "" {
		if err := os.WriteFile(path, []byte(dot), 0o644); err != nil {
			return fmt.Errorf("write DOT: %w", err)
		}
	}

	// Render PDF if requested
	if path := strings.TrimSpace(a.fsmPdfOut); path != "" {
		if err := renderDOTtoPDF(dot, a); err != nil {
			return err
		}
	}

	// If neither path was valid (shouldn't happen), do nothing.
	return nil
}

var reEdgeLabel = regexp.MustCompile(`(?i)\blabel\s*=\s*\"[^"]*\"`)

func removeEdgeLabels(dot string) string {
	return reEdgeLabel.ReplaceAllString(dot, "")
}

func renderDOTtoPDF(dot string, a cliArgs) error {
	// Optional unflatten (better rank spacing) then dot with clarity args
	in := []byte(dot)
	var err error
	if a.fsmUseUnflatten {
		in, err = runCmd("unflatten", []string{"-l", a.fsmUnflattenL, "-c", a.fsmUnflattenC}, in)
		if err != nil {
			return fmt.Errorf("unflatten failed: %w", err)
		}
	}
	args := []string{
		"-K" + a.fsmEngine,
		"-Grankdir=" + a.fsmRankdir,
		"-Goverlap=" + a.fsmOverlap,
		"-Gsplines=" + a.fsmSplines,
		"-Gconcentrate=" + a.fsmConcentrate,
		"-Gnodesep=" + a.fsmNodesep,
		"-Granksep=" + a.fsmRanksep,
		"-Nshape=" + a.fsmNodeShape,
		"-Nfontname=" + a.fsmNodeFont,
		"-Nfontsize=" + a.fsmNodeFontSize,
		"-Efontname=" + a.fsmEdgeFont,
		"-Efontsize=" + a.fsmEdgeFontSize,
		"-Eminlen=" + a.fsmEdgeMinLen,
		"-Elabeldistance=" + a.fsmLabelDistance,
		"-Earrowsize=" + a.fsmArrowSize,
		"-Tpdf", "-o", strings.TrimSpace(a.fsmPdfOut),
	}
	_, err = runCmd("dot", args, in)
	if err != nil {
		return fmt.Errorf("dot render failed: %w", err)
	}
	return nil
}

func runCmd(cmd string, args []string, stdin []byte) ([]byte, error) {
	c := exec.Command(cmd, args...)
	c.Stdin = bytes.NewReader(stdin)
	var out bytes.Buffer
	c.Stdout = &out
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

/* =========================
   Runner initialization
========================= */

func NewRunner(cfg AgentConfig, agentID, trialID, dbPath, agentData string, console *log.Logger) (*Runner, error) {
	resolveModel := func(m string) string {
		if v := os.Getenv(strings.TrimSpace(m)); v != "" {
			return v
		}
		return m
	}
	resolvedModel := resolveModel(cfg.Globals.Model)
	resolvedURL := os.Getenv(cfg.Globals.ProviderURLEnv)
	resolvedKey := os.Getenv(cfg.Globals.ProviderKeyEnv)

	// Open bbolt DB
	db, err := bolt.Open(dbPath, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open bbolt: %w", err)
	}
	// Ensure buckets
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bktMeta, bktMemory, bktAgent, bktJournal} {
			if _, e := tx.CreateBucketIfNotExists(name); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init buckets: %w", err)
	}

	runTS := time.Now().Unix()
	runID := fmt.Sprintf("%s_%d", sanitize(agentID), runTS)

	r := &Runner{
		cfg:           cfg,
		agentID:       agentID,
		trialID:       trialID,
		runID:         runID,
		runTS:         runTS,
		log:           console,
		machine:       nil, // set below
		stateByName:   map[string]*StateSpec{},
		loopsIn:       map[string]int{},
		db:            db,
		resolvedModel: resolvedModel,
		resolvedURL:   resolvedURL,
		resolvedKey:   resolvedKey,
	}

	// Seed RNG for jitter
	rand.Seed(r.runTS + int64(os.Getpid()))

	// Initialize meta
	_ = r.withUpdate(func(tx *bolt.Tx) error {
		meta := tx.Bucket(bktMeta)
		_ = meta.Put([]byte("agent_id"), []byte(agentID))
		_ = meta.Put([]byte("start_ts"), []byte(fmt.Sprint(runTS)))
		if trialID != "" {
			_ = meta.Put([]byte("trial_id"), []byte(trialID))
		}
		_ = meta.Put([]byte("db_path"), []byte(dbPath))
		return nil
	})

	// Initialize memory from config if absent
	mem := map[string]any{}
	ok, _ := r.dbGetJSON(bktMemory, "root", &mem)
	if !ok {
		if cfg.Memory == nil {
			cfg.Memory = map[string]any{}
		}
		_ = r.dbSetJSON(bktMemory, "root", cfg.Memory)
	}

	// FSM
	stateNames := make([]string, 0, len(cfg.States))
	for i := range cfg.States {
		st := &cfg.States[i]
		if st.MaxLoops <= 0 {
			st.MaxLoops = 1
		}
		r.stateByName[st.Name] = st
		stateNames = append(stateNames, st.Name)
	}
	if _, ok := r.stateByName[cfg.Initial]; !ok {
		_ = db.Close()
		return nil, fmt.Errorf("initial_state %q not found in spec", cfg.Initial)
	}

	var events []fsm.EventDesc
	for _, dst := range stateNames {
		events = append(events, fsm.EventDesc{Name: "to_" + dst, Src: append([]string{}, stateNames...), Dst: dst})
	}
	r.machine = fsm.NewFSM(cfg.Initial, events, fsm.Callbacks{})

	// Save agent_data (optional)
	r.ingestAgentData(agentData)

	// Journal boot
	r.journalAppend(map[string]any{
		"type":   "ingest",
		"schema": "swechain.agent.v1",
		"run_id": r.runID,
		"agent":  agentID,
		"trial":  trialID,
		"view":   r.briefView(),
		"host":   map[string]any{"model": r.resolvedModel, "provider_env_url": cfg.Globals.ProviderURLEnv, "url_is_set": r.resolvedURL != "", "key_is_set": r.resolvedKey != "", "config_path": cfg.Globals.DefaultMCPHostConfigPath, "mcphost": cfg.Globals.MCPHost},
		"ts":     time.Now().Unix(),
		"seq":    r.nextSeq(),
	})
	return r, nil
}

func (r *Runner) Close() {
	if r.db != nil {
		_ = r.db.Close()
	}
}

/* =========================
   Main loop
========================= */

func (r *Runner) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		cur := r.machine.Current()
		r.log.Info("state_tick", "state", cur, "run_id", r.runID)
		r.journalAppend(map[string]any{"type": "state_tick", "run_id": r.runID, "seq": r.nextSeq(), "state": cur, "ts": time.Now().Unix()})

		next, obj, err := r.runState(ctx, cur)
		if err != nil {
			r.journalAppend(map[string]any{"type": "warn", "run_id": r.runID, "seq": r.nextSeq(), "reason": "run_state_error", "state": cur, "error": err.Error(), "ts": time.Now().Unix()})
			r.log.Warn("run_state_error", "state", cur, "err", err)
		}

		st := r.stateByName[cur]
		if st == nil {
			return fmt.Errorf("unknown state: %s", cur)
		}

		allowed := st.Prompts.NextState.Allowed
		fallback := st.Prompts.NextState.Fallback
		willTransition := containsFold(allowed, next) && next != ""

		if !willTransition {
			r.journalAppend(map[string]any{"type": "decision", "run_id": r.runID, "seq": r.nextSeq(), "state": cur, "decided_next": next, "allowed": allowed, "fallback": fallback, "will_transition": false, "reason": "not_allowed_using_fallback", "ts": time.Now().Unix()})
			next = fallback
		} else {
			r.journalAppend(map[string]any{"type": "decision", "run_id": r.runID, "seq": r.nextSeq(), "state": cur, "decided_next": next, "allowed": allowed, "fallback": fallback, "will_transition": true, "ts": time.Now().Unix()})
		}

		// Loop limiter
		if strings.EqualFold(next, cur) {
			r.loopsIn[cur]++
			if r.loopsIn[cur] >= st.MaxLoops {
				r.journalAppend(map[string]any{"type": "warn", "run_id": r.runID, "seq": r.nextSeq(), "reason": "max_loops_reached", "state": cur, "max_loops": st.MaxLoops, "forcing": fallback, "ts": time.Now().Unix()})
				next = fallback
				r.loopsIn[cur] = 0
			}
		} else {
			r.loopsIn[cur] = 0
		}

		// Transition
		r.journalAppend(map[string]any{"type": "transition_attempt", "run_id": r.runID, "seq": r.nextSeq(), "from": cur, "to": next, "ts": time.Now().Unix()})
		r.log.Info("transition", "from", cur, "to", next, "run_id", r.runID)
		if !strings.EqualFold(next, cur) {
			if err := r.machine.Event(ctx, "to_"+next); err != nil {
				r.journalAppend(map[string]any{"type": "warn", "run_id": r.runID, "seq": r.nextSeq(), "reason": "fsm_event_error_force_set", "event": "to_" + next, "error": err.Error(), "ts": time.Now().Unix()})
				r.machine.SetState(next)
			}
		}
		r.journalAppend(map[string]any{"type": "transition_result", "run_id": r.runID, "seq": r.nextSeq(), "current": r.machine.Current(), "last_obj_sample": snip(fmt.Sprintf("%v", obj), 400), "ts": time.Now().Unix()})
	}
	return ctx.Err()
}

/* =========================
   Run a single state
========================= */

func (r *Runner) runState(ctx context.Context, stateName string) (string, map[string]any, error) {
	st := r.stateByName[stateName]
	if st == nil {
		return "", nil, fmt.Errorf("unknown state: %s", stateName)
	}

	sys := r.renderSystemPrompt(stateName, st.ReadMemory) // show only the memory view
	user := r.buildUserPrompt(stateName, *st)

	// Full-jitter parameters
	backoff := time.Duration(max(1, r.cfg.StateHealing.InitialBackoffMs)) * time.Millisecond
	maxBackoff := time.Duration(max(1, r.cfg.StateHealing.MaxBackoffMs)) * time.Millisecond
	maxRetries := max(0, r.cfg.StateHealing.MaxRetries)
	timeout := time.Duration(max(1, r.cfg.StateHealing.CallTimeoutMs)) * time.Millisecond
	maxTokens := max(1, r.cfg.StateHealing.MaxTokens)

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		out, callErr := r.runHostOnce(ctx, sys, user, timeout, maxTokens)
		if callErr != nil {
			lastErr = callErr
			r.journalAppend(map[string]any{"type": "host_error", "run_id": r.runID, "seq": r.nextSeq(), "state": stateName, "attempt": attempt, "error": callErr.Error(), "ts": time.Now().Unix()})
			r.log.Warn("host_error", "state", stateName, "attempt", attempt, "err", callErr)
		} else {
			obj, perr := parseStrictJSON(out)
			if perr != nil {
				lastErr = perr
				r.journalAppend(map[string]any{"type": "parse_error", "run_id": r.runID, "seq": r.nextSeq(), "state": stateName, "error": perr.Error(), "ts": time.Now().Unix()})
				r.log.Warn("parse_error", "state", stateName, "err", perr)
			} else {
				// Filter + apply MEMO per write_memory
				if memo, ok := obj["MEMO"].(map[string]any); ok && st.WriteMemory.Target != "" {
					allowed := filterAllowed(memo, st.WriteMemory.Allow)
					if len(allowed) > 0 {
						if err := r.applyWriteSpec(st.WriteMemory.Target, allowed, st.WriteMemory.Mode); err != nil {
							r.journalAppend(map[string]any{"type": "warn", "run_id": r.runID, "seq": r.nextSeq(), "reason": "memory_apply_error", "state": stateName, "error": err.Error(), "ts": time.Now().Unix()})
						} else {
							r.journalAppend(map[string]any{"type": "memo", "run_id": r.runID, "seq": r.nextSeq(), "state": stateName, "memo_target": st.WriteMemory.Target, "memo_applied": allowed, "hint_next": obj["NEXT"], "ts": time.Now().Unix()})
						}
					} else {
						r.journalAppend(map[string]any{"type": "memo", "run_id": r.runID, "seq": r.nextSeq(), "state": stateName, "memo_target": st.WriteMemory.Target, "memo_applied": map[string]any{}, "hint_next": obj["NEXT"], "ts": time.Now().Unix()})
					}
				}
				nx, _ := obj["NEXT"].(string)
				return nx, obj, nil
			}
		}

		if attempt < maxRetries {
			delay := time.Duration(rand.Int63n(int64(backoff))) // U(0, backoff)
			r.journalAppend(map[string]any{"type": "retry_sleep", "run_id": r.runID, "seq": r.nextSeq(), "state": stateName, "attempt_next": attempt + 1, "sleep_ms": delay.Milliseconds(), "backoff_ms": backoff.Milliseconds(), "ts": time.Now().Unix()})
			select {
			case <-ctx.Done():
				return st.Prompts.NextState.Fallback, nil, ctx.Err()
			case <-time.After(delay):
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
	return st.Prompts.NextState.Fallback, nil, fmt.Errorf("state %s: exhausted retries: %v", stateName, lastErr)
}

/* =========================
   Host call (single try)
========================= */

func (r *Runner) runHostOnce(ctx context.Context, systemPrompt, userPrompt string, timeout time.Duration, maxTokens int) (string, error) {
	cmdName := "mcphost"

	args := []string{
		"--compact",
		"--stream=false",
		"--quiet",
		"--model", r.resolvedModel,
		"--system-prompt", systemPrompt,
		"--prompt", userPrompt,
		"--max-tokens", fmt.Sprint(maxTokens),
	}

	// Only agent.json controls host flags
	if ms := r.cfg.Globals.MCPHost.MaxSteps; ms > 0 {
		args = append(args, "--max-steps", fmt.Sprint(ms))
	}
	if extra := strings.TrimSpace(r.cfg.Globals.MCPHost.ExtraArgs); extra != "" {
		args = append(args, strings.Fields(extra)...)
	}

	if cfgPath := strings.TrimSpace(r.cfg.Globals.DefaultMCPHostConfigPath); cfgPath != "" {
		if _, statErr := os.Stat(cfgPath); statErr == nil {
			args = append(args, "--config", cfgPath)
		}
	}
	if v := strings.TrimSpace(r.resolvedURL); v != "" {
		args = append(args, "--provider-url", v)
	}
	if v := strings.TrimSpace(r.resolvedKey); v != "" {
		args = append(args, "--provider-api-key", v)
	}

	sysLen := len(systemPrompt)
	userLen := len(userPrompt)
	r.log.Info("host_call", "cmd", cmdName, "args", scrubArgs(args), "system_len", sysLen, "user_len", userLen, "run_id", r.runID)
	r.journalAppend(map[string]any{
		"type":               "host_call",
		"run_id":             r.runID,
		"seq":                r.nextSeq(),
		"cmd":                cmdName,
		"args":               scrubArgs(args),
		"system_prompt_len":  sysLen,
		"user_prompt_len":    userLen,
		"system_prompt_snip": snip(systemPrompt, 500),
		"user_prompt_snip":   snip(userPrompt, 500),
		"ts":                 time.Now().Unix(),
	})

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var outBuf, errBuf bytes.Buffer
	cmd := exec.CommandContext(cctx, cmdName, args...)
	cmd.Env = append(os.Environ(),
		"MCPHOST_SESSION_ID="+r.agentID,
		"NO_COLOR=1", "CLICOLOR=0", "FORCE_COLOR=0", "TERM=dumb",
	)
	cmd.Stdout = io.MultiWriter(&outBuf)
	cmd.Stderr = io.MultiWriter(&errBuf)

	start := time.Now()
	runErr := cmd.Run()
	dur := time.Since(start)

	outStr := stripANSI(outBuf.String())
	errStr := stripANSI(errBuf.String())

	exitCode := 0
	if runErr != nil {
		exitCode = 1
	}
	r.log.Info("host_result", "exit_code", exitCode, "dur_ms", dur.Milliseconds(), "stdout_bytes", len(outStr), "stderr_bytes", len(errStr), "run_id", r.runID)
	r.journalAppend(map[string]any{
		"type":        "host_result",
		"run_id":      r.runID,
		"seq":         r.nextSeq(),
		"duration_ms": dur.Milliseconds(),
		"exit_code":   exitCode,
		"stdout_mime": mimeGuess(outStr),
		"stderr_mime": mimeGuess(errStr),
		"stdout_snip": snip(outStr, 1400),
		"stderr_snip": snip(errStr, 1400),
		"ts":          time.Now().Unix(),
	})

	if runErr != nil {
		r.journalAppend(map[string]any{
			"type":        "bug",
			"run_id":      r.runID,
			"seq":         r.nextSeq(),
			"kind":        "mcphost_exit_nonzero",
			"message":     runErr.Error(),
			"stack":       captureStack(),
			"stdout_snip": snip(outStr, 1400),
			"stderr_snip": snip(errStr, 1400),
			"ts":          time.Now().Unix(),
		})
		return outStr + "\n" + errStr, fmt.Errorf("mcphost: %w", runErr)
	}
	return outStr, nil
}

/* =========================
   Prompt builders
========================= */

func (r *Runner) renderSystemPrompt(stateName string, readPaths []string) string {
	// Build a pruned memory view according to read_memory
	full := r.getMemory()
	view := selectMemory(full, readPaths)

	statebag := map[string]any{
		"agent_id": r.agentID,
		"timestamps": map[string]any{
			"start_ts": r.metaGet("start_ts"),
		},
		"memory": view, // ONLY the view is exposed
	}
	sbJSON, _ := json.Marshal(statebag)

	var b strings.Builder
	b.WriteString("STATEBAG_JSON=")
	b.Write(sbJSON)
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(r.cfg.Globals.SystemPrompt))
	return b.String()
}

func (r *Runner) buildUserPrompt(stateName string, st StateSpec) string {
	cs := st.Prompts.CurrentState
	ns := st.Prompts.NextState

	var b strings.Builder
	fmt.Fprintf(&b, "AGENT_ID=%s  TS=%d  STATE=%s\n\n", r.agentID, time.Now().Unix(), stateName)
	b.WriteString("Return EXACTLY ONE JSON object {\"NEXT\":string,\"MEMO\":object} and NOTHING ELSE.\n")
	fmt.Fprintf(&b, "ALLOWED_NEXT=%v\nFALLBACK=%s\n\n", ns.Allowed, ns.Fallback)

	if s := strings.TrimSpace(cs.Persona); s != "" {
		b.WriteString("## Persona\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(cs.Instructions); s != "" {
		b.WriteString("## Instructions\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(cs.StateLogic); s != "" {
		b.WriteString("## State Logic\n")
		b.WriteString(s + "\n\n")
	}
	if len(cs.SuggestedTools) > 0 {
		b.WriteString("## Suggested Tools (examples)\n")
		for _, t := range cs.SuggestedTools {
			b.WriteString("- " + strings.TrimSpace(t) + "\n")
		}
		b.WriteString("\n")
	}
	if len(cs.FewShot) > 0 {
		b.WriteString("## Few-Shot Examples\n")
		for i, ex := range cs.FewShot {
			fmt.Fprintf(&b, "### Example %d: %s\n", i+1, ex.Situation)
			js, _ := json.Marshal(ex.ModelJSON)
			b.WriteString(string(js) + "\n\n")
		}
	}
	if s := strings.TrimSpace(ns.HandoffHint); s != "" {
		b.WriteString("## Handoff Hint\n")
		b.WriteString(s + "\n\n")
	}
	b.WriteString("### OUTPUT: JSON ONLY (no prose)\n")
	return b.String()
}

/* =========================
   Memory (bbolt)
========================= */

func (r *Runner) withUpdate(fn func(tx *bolt.Tx) error) error {
	return r.db.Update(fn)
}
func (r *Runner) withView(fn func(tx *bolt.Tx) error) error {
	return r.db.View(fn)
}

func (r *Runner) dbSetJSON(bucket []byte, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return r.withUpdate(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).Put([]byte(key), b)
	})
}

func (r *Runner) dbGetJSON(bucket []byte, key string, out any) (bool, error) {
	var data []byte
	if err := r.withView(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucket).Get([]byte(key))
		if v != nil {
			data = append([]byte(nil), v...)
		}
		return nil
	}); err != nil {
		return false, err
	}
	if len(data) == 0 {
		return false, nil
	}
	return true, json.Unmarshal(data, out)
}

func (r *Runner) dbSetString(bucket []byte, key, val string) error {
	return r.withUpdate(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).Put([]byte(key), []byte(val))
	})
}

func (r *Runner) dbGetString(bucket []byte, key string) (string, bool) {
	var out string
	_ = r.withView(func(tx *bolt.Tx) error {
		if v := tx.Bucket(bucket).Get([]byte(key)); v != nil {
			out = string(v)
		}
		return nil
	})
	return out, out != ""
}

func (r *Runner) metaGet(k string) string {
	if v, ok := r.dbGetString(bktMeta, k); ok {
		return v
	}
	return ""
}

func (r *Runner) ingestAgentData(raw string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		_ = r.dbSetJSON(bktAgent, "agent_data", map[string]any{})
		return
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		_ = r.dbSetString(bktAgent, "agent_data_raw", raw)
		_ = r.dbSetJSON(bktAgent, "agent_data", map[string]any{})
		return
	}
	_ = r.dbSetJSON(bktAgent, "agent_data", parsed)
}

func (r *Runner) getMemory() map[string]any {
	mem := map[string]any{}
	_, _ = r.dbGetJSON(bktMemory, "root", &mem)
	return mem
}

func (r *Runner) setMemory(mem map[string]any) error {
	return r.dbSetJSON(bktMemory, "root", mem)
}

// applyWriteSpec filters and merges into memory[targetPath]
func (r *Runner) applyWriteSpec(targetPath string, delta map[string]any, mode string) error {
	if strings.TrimSpace(targetPath) == "" {
		return nil
	}
	if mode == "" {
		mode = "merge"
	}
	mem := r.getMemory()
	// fetch subtree
	parent, key := splitDotPath(targetPath)
	if parent == "" {
		// top-level
		cur, _ := mem[key].(map[string]any)
		if cur == nil {
			cur = map[string]any{}
		}
		if mode == "merge" {
			deepMerge(cur, delta)
			mem[key] = cur
		} else {
			mem[key] = delta
		}
	} else {
		// nested
		sub := ensureNestedObject(mem, parent)
		cur, _ := sub[key].(map[string]any)
		if cur == nil {
			cur = map[string]any{}
		}
		if mode == "merge" {
			deepMerge(cur, delta)
			sub[key] = cur
		} else {
			sub[key] = delta
		}
		setNestedObject(mem, parent, sub)
	}
	return r.setMemory(mem)
}

/* =========================
   Journaling (bbolt)
========================= */

func (r *Runner) journalAppend(entry map[string]any) {
	if entry == nil {
		return
	}
	entry["agent_id"] = r.agentID
	if _, ok := entry["run_id"]; !ok {
		entry["run_id"] = r.runID
	}
	if _, ok := entry["ts"]; !ok {
		entry["ts"] = time.Now().Unix()
	}
	if _, ok := entry["seq"]; !ok {
		entry["seq"] = r.nextSeq()
	}
	_ = r.withUpdate(func(tx *bolt.Tx) error {
		jb := tx.Bucket(bktJournal)
		seq, _ := jb.NextSequence()
		key := make([]byte, 8)
		binary.BigEndian.PutUint64(key, seq)
		buf, _ := json.Marshal(entry)
		return jb.Put(key, buf)
	})
}

/* =========================
   JSON parsing (jscan + jsonparser)
========================= */

func parseStrictJSON(text string) (map[string]any, error) {
	b := []byte(strings.TrimSpace(text))
	const capScan = 2_000_000
	if len(b) > capScan {
		b = b[:capScan]
	}
	for i := 0; i < len(b); i++ {
		if b[i] != '{' {
			continue
		}
		rest, verr := jscan.ValidateOne(b[i:])
		if verr.IsErr() {
			continue
		}
		consumed := len(b[i:]) - len(rest)
		if consumed <= 0 || i+consumed > len(b) {
			continue
		}
		cand := b[i : i+consumed]

		if _, dt, _, e := jsonparser.Get(cand, "NEXT"); e != nil || dt != jsonparser.String {
			continue
		}
		if _, dt, _, e := jsonparser.Get(cand, "MEMO"); e != nil || dt != jsonparser.Object {
			continue
		}

		var obj map[string]any
		if err := json.Unmarshal(cand, &obj); err != nil {
			continue
		}
		if _, ok := obj["NEXT"].(string); !ok {
			continue
		}
		if _, ok := obj["MEMO"].(map[string]any); !ok {
			obj["MEMO"] = map[string]any{}
		}
		return obj, nil
	}
	return nil, fmt.Errorf("json parse: could not find a valid JSON object in model output")
}

/* =========================
   Memory view & filters
========================= */

func selectMemory(full map[string]any, paths []string) map[string]any {
	if len(paths) == 0 {
		// expose all if unspecified (you can tighten by always requiring explicit paths)
		return cloneMap(full)
	}
	out := map[string]any{}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		assignAtPath(out, p, getFromPath(full, p))
	}
	return out
}

func filterAllowed(memo map[string]any, allow []string) map[string]any {
	if len(allow) == 0 || memo == nil {
		return map[string]any{}
	}
	out := map[string]any{}
	for _, k := range allow {
		if v, ok := memo[k]; ok {
			out[k] = v
		}
	}
	return out
}

/* =========================
   Dot-path helpers (simple)
========================= */

func splitDotPath(p string) (parent string, last string) {
	parts := strings.Split(p, ".")
	if len(parts) <= 1 {
		return "", p
	}
	return strings.Join(parts[:len(parts)-1], "."), parts[len(parts)-1]
}

func getFromPath(root map[string]any, path string) any {
	parts := strings.Split(path, ".")
	cur := any(root)
	for _, seg := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[seg]
	}
	return cur
}

func ensureNestedObject(root map[string]any, parent string) map[string]any {
	if parent == "" {
		return root
	}
	parts := strings.Split(parent, ".")
	cur := root
	for _, seg := range parts {
		next, _ := cur[seg].(map[string]any)
		if next == nil {
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
	return cur
}

func setNestedObject(root map[string]any, parent string, obj map[string]any) {
	if parent == "" {
		return
	}
	parts := strings.Split(parent, ".")
	cur := root
	for i, seg := range parts {
		if i == len(parts)-1 {
			cur[seg] = obj
			return
		}
		n, _ := cur[seg].(map[string]any)
		if n == nil {
			n = map[string]any{}
			cur[seg] = n
		}
		cur = n
	}
}

func assignAtPath(out map[string]any, path string, val any) {
	if val == nil {
		return
	}
	parent, last := splitDotPath(path)
	if parent == "" {
		out[last] = val
		return
	}
	m := ensureNestedObject(out, parent)
	m[last] = val
	setNestedObject(out, parent, m)
}

/* =========================
   Misc helpers
========================= */

func loadConfig(path string, strict bool) (AgentConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return AgentConfig{}, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	if strict {
		dec.DisallowUnknownFields()
	}
	var cfg AgentConfig
	if err := dec.Decode(&cfg); err != nil {
		return AgentConfig{}, err
	}
	return cfg, nil
}

func deepMerge(dst, src map[string]any) {
	for k, v := range src {
		if dv, ok := dst[k]; ok {
			if dm, dok := dv.(map[string]any); dok {
				if sm, sok := v.(map[string]any); sok {
					deepMerge(dm, sm)
					continue
				}
			}
		}
		dst[k] = v
	}
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	b, _ := json.Marshal(m)
	out := map[string]any{}
	_ = json.Unmarshal(b, &out)
	return out
}

func containsFold(xs []string, y string) bool {
	for _, x := range xs {
		if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(y)) {
			return true
		}
	}
	return false
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func stripANSI(s string) string {
	if s == "" {
		return s
	}
	reOSC := regexp.MustCompile(`\x1b\][^\x07]*(\x07|\x1b\\)`)
	reCSI := regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	reESC := regexp.MustCompile(`\x1b[@-Z\\-_]`)
	s = reOSC.ReplaceAllString(s, "")
	s = reCSI.ReplaceAllString(s, "")
	s = reESC.ReplaceAllString(s, "")
	return s
}

func mimeGuess(s string) string {
	t := strings.TrimSpace(s)
	lt := strings.ToLower(t)
	switch {
	case t == "":
		return "empty"
	case strings.HasPrefix(t, "{") || strings.HasPrefix(t, "["):
		return "application/json"
	case strings.HasPrefix(lt, "<!doctype") || strings.HasPrefix(lt, "<html"):
		return "text/html"
	default:
		return "text/plain"
	}
}

func snip(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + "...<snip>"
}

func scrubArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i < len(out); i++ {
		switch out[i] {
		case "--provider-api-key":
			if i+1 < len(out) {
				out[i+1] = "******"
			}
		case "--prompt":
			if i+1 < len(out) {
				out[i+1] = "<inlined>"
			}
		case "--system-prompt":
			if i+1 < len(out) {
				out[i+1] = "<inlined-sys>"
			}
		}
	}
	return out
}

func captureStack() string { return string(debug.Stack()) }

func expandBase(base string) string {
	base = os.ExpandEnv(strings.TrimSpace(base))
	if base == "" {
		base = "runs"
	}
	if strings.HasPrefix(base, "~/") {
		if home := os.Getenv("HOME"); home != "" {
			base = filepath.Join(home, base[2:])
		}
	} else if base == "~" {
		if home := os.Getenv("HOME"); home != "" {
			base = home
		}
	}
	return base
}

func sanitize(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.ReplaceAll(s, " ", "_")
	re := regexp.MustCompile(`[^a-z0-9_\-]`)
	return re.ReplaceAllString(s, "")
}

// getAgentData returns the parsed agent_data blob (or {}).
func (r *Runner) getAgentData() map[string]any {
	ad := map[string]any{}
	_, _ = r.dbGetJSON(bktAgent, "agent_data", &ad)
	return ad
}

// briefView builds a compact summary used in the boot journal entry.
func (r *Runner) briefView() map[string]any {
	ad := r.getAgentData()
	view := map[string]any{"agent_id": r.agentID}

	// Optional convenience fields if present in agent_data
	if ap, ok := ad["assigned_problems"].([]any); ok {
		view["assigned_count"] = len(ap)
	}
	if acc, ok := ad["accuracy"].(map[string]any); ok && len(acc) > 0 {
		view["has_accuracy_map"] = true
	}
	if cost, ok := ad["cost"].(map[string]any); ok && len(cost) > 0 {
		view["has_cost_map"] = true
	}
	if tags, ok := ad["specialization_tags"].([]any); ok && len(tags) > 0 {
		tt := make([]string, 0, len(tags))
		for _, t := range tags {
			if s, ok := t.(string); ok && s != "" {
				tt = append(tt, s)
			}
		}
		if len(tt) > 0 {
			view["specialization"] = tt
		}
	}
	return view
}
