// src/econmetrics_html_engine.go
// SWECHAIN Econometrics HTML Engine (stdlib-only) — spec-compliant.
//
// Endpoints:
//
//	/                  -> static (index.html & panels)
//	/graph             -> GraphPayload (labels resolved from keyring)
//	/graph.dot         -> Graphviz DOT (?rel=bid,owner,assignment; spec styling)
//	/metrics           -> MetricsPayload
//	/auction_profile   -> AuctionProfile
//	/health            -> { ok, height, uptime, now, version }
//	/seed?on=1|0       -> toggle demo data
//
// Build/Run:
//
//	go run src/econmetrics_html_engine.go \
//	  -addr :8080 -public ./public \
//	  -node http://127.0.0.1:26657 \
//	  -swechaind swechaind \
//	  -swechaind-args "--node http://127.0.0.1:26657 --keyring-backend test"
package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

/***********************
 * Flags & Config
 ***********************/
var (
	flagAddr        = flag.String("addr", ":8080", "HTTP listen address")
	flagPublic      = flag.String("public", "./public", "static dir to serve UI")
	flagNodeRPC     = flag.String("node", "http://127.0.0.1:26657", "CometBFT RPC base URL")
	flagSweBin      = flag.String("swechaind", "swechaind", "path to swechaind binary")
	flagSweArgs     = flag.String("swechaind-args", "--node http://127.0.0.1:26657 --keyring-backend test", "extra args (quoted)")
	flagDenom       = flag.String("denom", "token", "bank denom (optional)")
	flagTick        = flag.Duration("tick", 1*time.Second, "fast lane (height/time)")
	flagSnap        = flag.Duration("snap", 4*time.Second, "snapshot lane (auctions/bids)")
	flagMetrics     = flag.Duration("metrics", 2*time.Second, "metrics lane")
	flagLabelsEvery = flag.Duration("labels-every", 30*time.Second, "key labels refresh")

	// NEW: pagination tuning (safe defaults)
	flagPageLimit = flag.Int("page-limit", 100, "query page size for CLI pagination")
	flagMaxPages  = flag.Int("page-max", 50, "safety cap for number of pages to fetch")

	// Demo seeding
	flagSeedDemo       = flag.Bool("seed-demo", false, "enable in-memory demo generator when chain empty")
	flagSeedAgents     = flag.Int("seed-agents", 6, "demo: number of agents")
	flagSeedAuctions   = flag.Int("seed-auctions", 3, "demo: number of concurrent auctions")
	flagSeedBidEvery   = flag.Duration("seed-bid-every", 500*time.Millisecond, "demo: bid interval")
	flagSeedCloseAfter = flag.Duration("seed-close-after", 25*time.Second, "demo: close auction after duration")
)

/***********************
 * Spec Data Contracts
 ***********************/
type Node struct {
	ID    string         `json:"id"`             // agents: address; auctions: id
	Type  string         `json:"type"`           // "agent" | "auction"
	Label string         `json:"label"`          // agent keyring name; auction title/id
	Meta  map[string]any `json:"meta,omitempty"` // tooltips etc.
}
type Link struct {
	Source string         `json:"source"`          // node.id
	Target string         `json:"target"`          // node.id
	Rel    string         `json:"rel"`             // "owner" | "bid" | "assignment"
	Label  string         `json:"label,omitempty"` // amount or "owner"/"assigned"
	Meta   map[string]any `json:"meta,omitempty"`  // e.g., {amount}
}
type GraphPayload struct {
	Nodes []Node         `json:"nodes"`
	Links []Link         `json:"links"`
	Meta  map[string]any `json:"meta"`
}

type MetricsPayload struct {
	Summary struct {
		Chain            string `json:"chain,omitempty"`
		Height           int64  `json:"height"`
		Agents           int    `json:"agents"`
		Auctions         int    `json:"auctions"`
		OpenAuctions     int    `json:"open_auctions"`
		UtilitySumReward int64  `json:"utility_sum_reward"`
	} `json:"summary"`
	BidsPerMinute      []float64      `json:"bids_per_minute,omitempty"`
	BidAmountHistogram []int          `json:"bid_amount_histogram,omitempty"`
	RewardHistogram    []int          `json:"reward_histogram,omitempty"`
	Other              map[string]any `json:"other,omitempty"`
}

type AuctionProfile struct {
	ID    string `json:"id"`
	Stats struct {
		Count int     `json:"count"`
		Top   float64 `json:"top"`
	} `json:"stats"`
	Series [][2]float64 `json:"series"` // [timeIndex, amount]
}

/***********************
 * Internal state model
 ***********************/
type AgentStats struct {
	Address     string
	Label       string
	Auctions    int
	Bids        int
	Wins        int
	PnL         float64
	LastTouched time.Time
}
type AuctionState struct {
	ID     string
	Issue  string
	Status string
	Owner  string // address
	Winner string // address
	Reward float64
	Floor  float64

	Bids      map[string]float64 // bidder -> last amount
	BidSeries []BidEvent

	TopBidder string
	CreatedAt time.Time
	UpdatedAt time.Time
}
type BidEvent struct {
	TS        int64
	AuctionID string
	Bidder    string
	Amount    float64
}

/***********************
 * Demo seeding
 ***********************/
type demoCfg struct {
	Enabled     bool
	NumAgents   int
	NumAuctions int
	BidEvery    time.Duration
	CloseAfter  time.Duration
}
type demoState struct {
	lastBid time.Time
	rng     *rand.Rand
	owners  []string
	bidders []string
	nextID  int
}

/***********************
 * Engine
 ***********************/
type keyItem struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Address string `json:"address"`
	PubKey  any    `json:"pubkey"`
}

type Engine struct {
	// cfg
	rpcBase string
	sweBin  string
	sweArgs []string
	denom   string

	httpClient *http.Client

	// state
	mu           sync.RWMutex
	startedAt    time.Time
	latestHeight int64
	latestTime   time.Time

	addrToName map[string]string // address -> keyring name
	nameToAddr map[string]string // name -> address
	keyring    map[string]keyItem

	agents     map[string]*AgentStats
	auctions   map[string]*AuctionState
	recentBids []BidEvent

	// de-duplication for bid events
	seenBids map[string]struct{}

	// caches
	lastGraph   GraphPayload
	lastMetrics MetricsPayload
	params      map[string]any
	lastErr     string

	// demo
	demoC demoCfg
	demoS demoState
}

/***********************
 * Main
 ***********************/
var version = "html-spec"

func main() {
	flag.Parse()

	e := &Engine{
		rpcBase:    strings.TrimRight(*flagNodeRPC, "/"),
		sweBin:     *flagSweBin,
		sweArgs:    splitArgs(*flagSweArgs),
		denom:      *flagDenom,
		httpClient: &http.Client{Timeout: 6 * time.Second},
		startedAt:  time.Now(),
		addrToName: map[string]string{},
		nameToAddr: map[string]string{},
		keyring:    map[string]keyItem{},
		agents:     map[string]*AgentStats{},
		auctions:   map[string]*AuctionState{},
		seenBids:   map[string]struct{}{}, // init de-dupe set
		demoC: demoCfg{
			Enabled:     *flagSeedDemo,
			NumAgents:   maxI(2, *flagSeedAgents),
			NumAuctions: maxI(1, *flagSeedAuctions),
			BidEvery:    *flagSeedBidEvery,
			CloseAfter:  *flagSeedCloseAfter,
		},
		demoS: demoState{rng: rand.New(rand.NewSource(time.Now().UnixNano()))},
	}

	// Initial keyring label load (tolerant)
	e.mu.Lock()
	e.refreshLabelsLocked()
	e.mu.Unlock()

	// Lanes
	go e.fastLane()
	go e.snapshotLane()
	go e.metricsLane()
	go e.labelsLane()

	// HTTP
	mux := http.NewServeMux()
	mux.Handle("/", spaFileServer(http.Dir(*flagPublic)))
	mux.HandleFunc("/graph", e.handleGraphJSON)
	mux.HandleFunc("/graph.dot", e.handleGraphDOT)
	mux.HandleFunc("/metrics", e.handleMetrics)
	mux.HandleFunc("/auction_profile", e.handleAuctionProfile)
	mux.HandleFunc("/health", e.handleHealth)
	mux.HandleFunc("/seed", e.handleSeedToggle)

	fmt.Printf("[econmetrics_html_engine] UI: http://localhost%s/  (public=%s)\n", *flagAddr, *flagPublic)
	if err := http.ListenAndServe(*flagAddr, logMiddleware(mux)); err != nil && !errors.Is(err, http.ErrServerClosed) {
		panic(err)
	}
}

/***********************
 * Lanes
 ***********************/
func (e *Engine) fastLane() {
	t := time.NewTicker(*flagTick)
	defer t.Stop()
	for range t.C {
		func() {
			defer recoverLog("[fastLane]")
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			h, err := e.rpcLatestHeight(ctx)
			cancel()
			if err == nil && h > 0 {
				ctx, cancel = context.WithTimeout(context.Background(), 4*time.Second)
				tm, err2 := e.rpcHeaderTime(ctx, h)
				cancel()
				if err2 == nil {
					e.mu.Lock()
					e.latestHeight, e.latestTime = h, tm
					e.mu.Unlock()
				}
			}
			e.writeJSONL(map[string]any{
				"kind": "heartbeat", "height": h, "ok": err == nil, "ts": time.Now().UTC().Format(time.RFC3339),
			})
		}()
	}
}

func (e *Engine) snapshotLane() {
	t := time.NewTicker(*flagSnap)
	defer t.Stop()
	for range t.C {
		func() {
			defer recoverLog("[snapshotLane]")

			// Query chain (tolerant)
			aucs, _ := e.queryAuctions()
			bids, _ := e.queryBids()
			params, _ := e.queryModuleParams()

			e.mu.Lock()
			if params != nil {
				e.params = params
			}

			// Demo seed/drive if empty
			if e.demoC.Enabled && len(aucs) == 0 && len(bids) == 0 && len(e.auctions) == 0 {
				e.initDemoLocked()
			}
			if e.demoC.Enabled && (len(aucs) == 0 && len(bids) == 0) {
				e.demoTickLocked()
			}

			// Apply auctions
			now := time.Now()
			for _, a := range aucs {
				if prev := e.auctions[a.ID]; prev != nil {
					if !prev.CreatedAt.IsZero() {
						a.CreatedAt = prev.CreatedAt
					}
					if len(a.Bids) == 0 && len(prev.Bids) > 0 {
						a.Bids = prev.Bids
						a.TopBidder = prev.TopBidder
					}
					a.BidSeries = prev.BidSeries
				}
				e.auctions[a.ID] = a
				if a.Owner != "" {
					ag := ensureAgent(e.agents, a.Owner, e.addrToName[a.Owner])
					ag.Auctions++
					ag.LastTouched = now
				}
			}

			// Apply bids (DE-DUPED)
			for _, b := range bids {
				key := e.bidKey(b)
				if _, seen := e.seenBids[key]; seen {
					continue // skip previously applied bid
				}
				e.seenBids[key] = struct{}{}

				aucID := b.AuctionID
				if aucID == "" {
					aucID = b.AuctionId
				}
				amt := parseAmount(b.Amount)

				auc := e.auctions[aucID]
				if auc == nil {
					auc = &AuctionState{ID: aucID, Status: "open", Bids: map[string]float64{}}
					e.auctions[aucID] = auc
				}
				if auc.Bids == nil {
					auc.Bids = map[string]float64{}
				}

				bidder := e.normalizeAgentID(b.Bidder)
				auc.Bids[bidder] = amt
				auc.TopBidder = topBidderOf(auc.Bids)
				auc.UpdatedAt = now
				auc.BidSeries = append(auc.BidSeries, BidEvent{TS: time.Now().Unix(), AuctionID: aucID, Bidder: bidder, Amount: amt})
				if len(auc.BidSeries) > 512 {
					auc.BidSeries = auc.BidSeries[len(auc.BidSeries)-512:]
				}

				ag := ensureAgent(e.agents, bidder, e.addrToName[bidder])
				ag.Bids++
				ag.LastTouched = now

				e.recentBids = append(e.recentBids, BidEvent{TS: time.Now().Unix(), AuctionID: aucID, Bidder: bidder, Amount: amt})
				if len(e.recentBids) > 4000 {
					e.recentBids = e.recentBids[len(e.recentBids)-3000:]
				}
			}

			// Refresh caches
			e.lastGraph = e.buildGraphLocked()
			e.lastMetrics = e.computeMetricsLocked()

			e.mu.Unlock()
			e.writeJSONL(map[string]any{"kind": "frame", "nodes": len(e.lastGraph.Nodes), "links": len(e.lastGraph.Links)})
		}()
	}
}

func (e *Engine) metricsLane() {
	t := time.NewTicker(*flagMetrics)
	defer t.Stop()
	for range t.C {
		func() {
			defer recoverLog("[metricsLane]")
			e.mu.Lock()
			e.lastMetrics = e.computeMetricsLocked()
			e.mu.Unlock()
		}()
	}
}

func (e *Engine) labelsLane() {
	t := time.NewTicker(*flagLabelsEvery)
	defer t.Stop()
	for range t.C {
		func() {
			defer recoverLog("[labelsLane]")
			e.mu.Lock()
			e.refreshLabelsLocked()
			e.mu.Unlock()
		}()
	}
}

/***********************
 * Demo helpers
 ***********************/
func (e *Engine) initDemoLocked() {
	// deterministic demo agents mapped to fake cosmos1.. addresses
	names := []string{"agent_001", "agent_002", "agent_003", "agent_004", "agent_005", "agent_006", "agent_007", "agent_008", "agent_009", "agent_010"}
	nA := minI(e.demoC.NumAgents, len(names))
	e.demoS.owners = []string{}
	e.demoS.bidders = []string{}
	for i := 0; i < nA; i++ {
		h := sha1.Sum([]byte(names[i]))
		addr := "cosmos1" + hex.EncodeToString(h[:15])
		e.addrToName[addr] = names[i]
		e.nameToAddr[names[i]] = addr
		e.keyring[addr] = keyItem{Name: names[i], Type: "local", Address: addr, PubKey: map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": hex.EncodeToString(h[:])}}
		e.agents[addr] = &AgentStats{Address: addr, Label: names[i]}
		if i < 3 {
			e.demoS.owners = append(e.demoS.owners, addr)
		} else {
			e.demoS.bidders = append(e.demoS.bidders, addr)
		}
	}
	if len(e.demoS.bidders) == 0 {
		e.demoS.bidders = append(e.demoS.bidders, e.demoS.owners...)
	}
	now := time.Now()
	nAu := maxI(1, e.demoC.NumAuctions)
	for i := 0; i < nAu; i++ {
		owner := e.demoS.owners[i%len(e.demoS.owners)]
		id := fmt.Sprintf("auction-%03d", i+1)
		e.auctions[id] = &AuctionState{
			ID: id, Issue: id, Status: "open",
			Owner: owner, Reward: 100 + float64(20*i), Floor: 60 + float64(10*i),
			Bids: map[string]float64{}, CreatedAt: now, UpdatedAt: now,
		}
	}
	e.demoS.nextID = nAu + 1
	e.demoS.lastBid = time.Now().Add(-e.demoC.BidEvery)
}

func (e *Engine) demoTickLocked() {
	now := time.Now()
	if now.Sub(e.demoS.lastBid) < e.demoC.BidEvery {
		return
	}
	e.demoS.lastBid = now

	// open auctions
	openIDs := make([]string, 0, len(e.auctions))
	for id, a := range e.auctions {
		if strings.ToLower(a.Status) != "closed" {
			openIDs = append(openIDs, id)
		}
	}
	if len(openIDs) == 0 {
		owner := e.demoS.owners[e.demoS.rng.Intn(len(e.demoS.owners))]
		id := fmt.Sprintf("auction-%03d", e.demoS.nextID)
		e.demoS.nextID++
		e.auctions[id] = &AuctionState{
			ID: id, Issue: id, Status: "open",
			Owner: owner, Reward: 120 + float64(e.demoS.rng.Intn(50)), Floor: 70 + float64(e.demoS.rng.Intn(30)),
			Bids: map[string]float64{}, CreatedAt: now, UpdatedAt: now,
		}
		openIDs = append(openIDs, id)
	}

	// random bid
	aucID := openIDs[e.demoS.rng.Intn(len(openIDs))]
	auc := e.auctions[aucID]
	// choose bidder not owner
	var bidder string
	for tries := 0; tries < 5; tries++ {
		cand := e.demoS.bidders[e.demoS.rng.Intn(len(e.demoS.bidders))]
		if cand != auc.Owner {
			bidder = cand
			break
		}
	}
	if bidder == "" {
		bidder = e.demoS.bidders[0]
	}
	base := math.Max(auc.Floor, 40)
	bump := 4 + e.demoS.rng.Float64()*15
	last := auc.Bids[bidder]
	newAmt := math.Max(last+1, base+bump+e.demoS.rng.Float64()*20)

	if auc.Bids == nil {
		auc.Bids = map[string]float64{}
	}
	auc.Bids[bidder] = newAmt
	auc.TopBidder = topBidderOf(auc.Bids)
	auc.UpdatedAt = now
	auc.BidSeries = append(auc.BidSeries, BidEvent{TS: time.Now().Unix(), AuctionID: aucID, Bidder: bidder, Amount: newAmt})
	if len(auc.BidSeries) > 512 {
		auc.BidSeries = auc.BidSeries[len(auc.BidSeries)-512:]
	}
	ag := ensureAgent(e.agents, bidder, e.addrToName[bidder])
	ag.Bids++

	e.recentBids = append(e.recentBids, BidEvent{TS: time.Now().Unix(), AuctionID: aucID, Bidder: bidder, Amount: newAmt})
	if len(e.recentBids) > 4000 {
		e.recentBids = e.recentBids[len(e.recentBids)-3000:]
	}

	// maybe close old ones
	for _, id := range openIDs {
		a := e.auctions[id]
		if now.Sub(a.CreatedAt) >= e.demoC.CloseAfter && strings.ToLower(a.Status) != "closed" {
			a.Status = "closed"
			a.Winner = a.TopBidder
			a.UpdatedAt = now
			if w := a.Winner; w != "" {
				if agw := ensureAgent(e.agents, w, e.addrToName[w]); agw != nil {
					agw.Wins++
				}
			}
		}
	}
}

/***********************
 * Graph & Metrics
 ***********************/
func (e *Engine) buildGraphLocked() GraphPayload {
	nodes := make([]Node, 0, len(e.agents)+len(e.auctions))
	links := make([]Link, 0, len(e.auctions)*3+len(e.recentBids))

	// Agents
	for addr, ag := range e.agents {
		kr, _ := e.keyring[addr]
		label := kr.Name
		if label == "" {
			label = e.addrToName[addr]
		}
		if label == "" {
			label = shorten(addr)
		}
		meta := map[string]any{
			"address": addr,
			"name":    label,
			"pnl":     ag.PnL,
			"bids":    ag.Bids,
			"wins":    ag.Wins,
		}
		if kr.Name != "" {
			meta["name"] = kr.Name
		}
		if kr.PubKey != nil {
			meta["pubkey"] = kr.PubKey
		}
		if kr.Type != "" {
			meta["key_type"] = kr.Type
		}

		nodes = append(nodes, Node{
			ID:    addr,
			Type:  "agent",
			Label: label,
			Meta:  meta,
		})
	}

	// Auctions + owner/assignment
	for _, a := range e.auctions {
		nodes = append(nodes, Node{
			ID:    a.ID,
			Type:  "auction",
			Label: ifs(a.Issue != "", a.Issue, a.ID),
			Meta: map[string]any{
				"status": a.Status,
				"owner":  a.Owner,
				"floor":  a.Floor,
				"reward": a.Reward,
				"top":    a.TopBidder,
				"bids":   len(a.Bids),
			},
		})
		if a.Owner != "" {
			links = append(links, Link{
				Source: a.Owner, Target: a.ID, Rel: "owner", Label: "owner",
			})
		}
		if strings.ToLower(a.Status) == "closed" && a.Winner != "" {
			links = append(links, Link{
				Source: a.ID, Target: a.Winner, Rel: "assignment", Label: "assigned",
			})
		}
	}

	// Recent bids (auction → bidder)
	for _, ev := range e.recentBids {
		links = append(links, Link{
			Source: ev.AuctionID, Target: ev.Bidder, Rel: "bid", Label: fmt.Sprintf("%.0f", ev.Amount),
			Meta: map[string]any{"amount": ev.Amount, "ts": ev.TS},
		})
	}

	// no dangling edges
	idok := map[string]bool{}
	for _, n := range nodes {
		idok[n.ID] = true
	}
	trim := links[:0]
	for _, e := range links {
		if idok[e.Source] && idok[e.Target] {
			trim = append(trim, e)
		}
	}
	links = trim

	// Meta summary mirror
	meta := map[string]any{
		"summary": map[string]any{
			"chain":    "swechain",
			"height":   e.latestHeight,
			"agents":   len(e.agents),
			"auctions": len(e.auctions),
		},
	}

	return GraphPayload{Nodes: nodes, Links: links, Meta: meta}
}

func (e *Engine) computeMetricsLocked() MetricsPayload {
	var m MetricsPayload
	// Summary
	open := 0
	var sumReward int64
	for _, a := range e.auctions {
		if strings.ToLower(a.Status) != "closed" {
			open++
		}
		sumReward += int64(math.Max(0, a.Reward))
	}
	m.Summary.Chain = "swechain"
	m.Summary.Height = e.latestHeight
	m.Summary.Agents = len(e.agents)
	m.Summary.Auctions = len(e.auctions)
	m.Summary.OpenAuctions = open
	m.Summary.UtilitySumReward = sumReward

	// Bids per minute & histograms
	byMin := map[int64]int{}
	var amounts []float64
	for _, ev := range e.recentBids {
		minute := (ev.TS / 60) * 60
		byMin[minute]++
		if ev.Amount > 0 {
			amounts = append(amounts, ev.Amount)
		}
	}
	var keys []int64
	for k := range byMin {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return i < j })
	for _, k := range keys {
		m.BidsPerMinute = append(m.BidsPerMinute, float64(byMin[k]))
	}
	m.BidAmountHistogram = simpleHistCounts(amounts, 10)

	var rewards []float64
	for _, a := range e.auctions {
		if a.Reward > 0 {
			rewards = append(rewards, a.Reward)
		}
	}
	m.RewardHistogram = simpleHistCounts(rewards, 8)
	return m
}

/***********************
 * HTTP handlers
 ***********************/
func (e *Engine) handleGraphJSON(w http.ResponseWriter, r *http.Request) {
	e.mu.RLock()
	g := e.lastGraph
	e.mu.RUnlock()
	if len(g.Nodes) == 0 && len(g.Links) == 0 {
		e.mu.Lock()
		g = e.buildGraphLocked()
		e.lastGraph = g
		e.mu.Unlock()
	}
	writeJSONNoStore(w, http.StatusOK, g)
}

func (e *Engine) handleGraphDOT(w http.ResponseWriter, r *http.Request) {
	e.mu.RLock()
	g := e.lastGraph
	e.mu.RUnlock()
	if len(g.Nodes) == 0 && len(g.Links) == 0 {
		e.mu.Lock()
		g = e.buildGraphLocked()
		e.lastGraph = g
		e.mu.Unlock()
	}
	allow := parseRelFilter(r.URL.Query().Get("rel"))
	dot := buildDOT(g, allow)
	w.Header().Set("Content-Type", "text/vnd.graphviz; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_, _ = io.WriteString(w, dot)
}

func (e *Engine) handleMetrics(w http.ResponseWriter, r *http.Request) {
	e.mu.RLock()
	m := e.lastMetrics
	e.mu.RUnlock()
	if m.Summary.Height == 0 && (len(e.auctions) > 0 || len(e.agents) > 0) {
		e.mu.Lock()
		m = e.computeMetricsLocked()
		e.lastMetrics = m
		e.mu.Unlock()
	}
	writeJSONNoStore(w, http.StatusOK, m)
}

func (e *Engine) handleAuctionProfile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONNoStore(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	e.mu.RLock()
	a := e.auctions[id]
	e.mu.RUnlock()
	if a == nil {
		writeJSONNoStore(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	ap := AuctionProfile{ID: id}
	var top float64
	for i, ev := range a.BidSeries {
		ap.Series = append(ap.Series, [2]float64{float64(i), ev.Amount})
		if ev.Amount > top {
			top = ev.Amount
		}
	}
	ap.Stats.Count = len(a.BidSeries)
	ap.Stats.Top = top
	writeJSONNoStore(w, http.StatusOK, ap)
}

func (e *Engine) handleHealth(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"ok":      true,
		"height":  e.latestHeight,
		"uptime":  time.Since(e.startedAt).String(),
		"now":     time.Now().Format(time.RFC3339),
		"version": version,
	}
	writeJSONNoStore(w, http.StatusOK, out)
}

func (e *Engine) handleSeedToggle(w http.ResponseWriter, r *http.Request) {
	on := r.URL.Query().Get("on")
	e.mu.Lock()
	switch on {
	case "1", "true", "yes":
		if !e.demoC.Enabled {
			e.demoC.Enabled = true
			if len(e.auctions) == 0 {
				e.initDemoLocked()
			}
		}
	case "0", "false", "no":
		e.demoC.Enabled = false
		// clear demo (leave empty)
		e.auctions = map[string]*AuctionState{}
		e.agents = map[string]*AgentStats{}
		e.recentBids = nil
		e.seenBids = map[string]struct{}{} // clear dedupe too
		e.lastGraph = GraphPayload{}
		e.lastMetrics = MetricsPayload{}
	}
	e.mu.Unlock()
	writeJSONNoStore(w, http.StatusOK, map[string]any{"seed": ifs(e.demoC.Enabled, "on", "off")})
}

/***********************
 * DOT builder (spec §5)
 ***********************/
func buildDOT(g GraphPayload, relAllow map[string]bool) string {
	// quick node existence set
	idok := map[string]bool{}
	for _, n := range g.Nodes {
		idok[n.ID] = true
	}

	var b strings.Builder
	b.WriteString("digraph G {\n")
	b.WriteString("  graph [rankdir=LR, splines=true, nodesep=0.35, ranksep=0.6, bgcolor=\"white\"];\n")
	b.WriteString("  node  [fontname=\"Helvetica\", fontsize=10, style=\"rounded,filled\"];\n")
	b.WriteString("  edge  [fontname=\"Helvetica\", fontsize=9, color=\"#222222\"];\n")

	// Nodes
	for _, n := range g.Nodes {
		switch n.Type {
		case "agent":
			pnl := 0.0
			if p, ok := n.Meta["pnl"].(float64); ok {
				pnl = p
			}
			label := n.Label
			if label == "" {
				label = shorten(n.ID)
			}
			tooltip := fmt.Sprintf("name: %s\naddress: %s\npnl: %.2f\nbids: %v\nwins: %v",
				label, n.ID, pnl, n.Meta["bids"], n.Meta["wins"])
			fmt.Fprintf(&b, "  \"%s\" [shape=box, label=\"%s\", fillcolor=\"%s\", tooltip=\"%s\"];\n",
				dotEsc(n.ID), dotEsc(label), pnlFill(pnl), dotEsc(tooltip))
		case "auction":
			label := n.Label
			if label == "" {
				label = n.ID
			}
			tooltip := fmt.Sprintf("id: %s\nstatus: %v\nowner: %v\nfloor: %v\nreward: %v\ntop: %v",
				n.ID, n.Meta["status"], n.Meta["owner"], n.Meta["floor"], n.Meta["reward"], n.Meta["top"])
			fmt.Fprintf(&b, "  \"%s\" [shape=ellipse, label=\"%s\", fillcolor=\"#ffffff\", tooltip=\"%s\"];\n",
				dotEsc(n.ID), dotEsc(label), dotEsc(tooltip))
		}
	}

	// Edges
	for _, e := range g.Links {
		if !idok[e.Source] || !idok[e.Target] {
			continue
		}
		if len(relAllow) > 0 && !relAllow[e.Rel] {
			continue
		}

		color := "#222222"
		pen := 1.4
		lbl := e.Label
		tip := e.Rel
		switch e.Rel {
		case "owner":
			color = "#888888"
			pen = 1.4
			lbl = "owner"
			tip = "owner"
		case "bid":
			color = "#222222"
			pen = 1.0
			tip = "bid"
			// penwidth = max(1, sqrt(amount))
			if e.Meta != nil {
				if amt, ok := e.Meta["amount"].(float64); ok {
					pen = math.Max(1, math.Sqrt(amt))
				}
			}
		case "assignment":
			color = "#0a7a5f"
			pen = 2.2
			lbl = "assigned"
			tip = "assignment"
		}
		fmt.Fprintf(&b, "  \"%s\" -> \"%s\" [color=\"%s\", penwidth=%.2f, label=\"%s\", tooltip=\"%s\"];\n",
			dotEsc(e.Source), dotEsc(e.Target), color, pen, dotEsc(lbl), dotEsc(tip))
	}

	b.WriteString("}\n")
	return b.String()
}

func parseRelFilter(q string) map[string]bool {
	out := map[string]bool{}
	q = strings.TrimSpace(q)
	if q == "" {
		return out
	}
	for _, p := range strings.Split(q, ",") {
		k := strings.TrimSpace(p)
		if k != "" {
			out[k] = true
		}
	}
	return out
}

/***********************
 * Queries (CLI + RPC) — tolerant + paginated
 ***********************/
type auctionRow struct {
	ID        string  `json:"id"`
	Issue     string  `json:"issue"`
	Title     string  `json:"title"`
	Status    string  `json:"status"`
	Creator   string  `json:"creator"`
	Owner     string  `json:"owner"`
	Winner    string  `json:"winner"`
	Reward    float64 `json:"reward"`
	CostFloor float64 `json:"cost_floor"`
}

// Accept both "auction_id" and "auctionId"; amount as numeric string.
type bidRow struct {
	ID        string `json:"id"`
	AuctionID string `json:"auction_id"`
	AuctionId string `json:"auctionId"`
	Bidder    string `json:"bidder"`
	Amount    string `json:"amount"` // chain emits "1000" as string
}

// pagination object (cosmos-sdk)
type paginationObj struct {
	NextKey string `json:"next_key"`
	Total   string `json:"total"`
}

func readPagination(root map[string]json.RawMessage) (paginationObj, bool) {
	var p paginationObj
	v, ok := root["pagination"]
	if !ok || len(v) == 0 {
		return p, false
	}
	_ = json.Unmarshal(v, &p)
	if p.NextKey == "" {
		// also tolerate camelCase variants if any (rare)
		var alt struct {
			NextKey string `json:"nextKey"`
			Total   string `json:"total"`
		}
		_ = json.Unmarshal(v, &alt)
		if alt.NextKey != "" {
			p.NextKey = alt.NextKey
			p.Total = alt.Total
		}
	}
	return p, true
}

func extractAuctions(root map[string]json.RawMessage) []auctionRow {
	var rows []auctionRow
	for _, k := range []string{"Auction", "Auctions", "auction", "auctions", "result"} {
		if v := root[k]; len(v) > 0 {
			_ = json.Unmarshal(v, &rows)
			break
		}
	}
	return rows
}

func extractBids(root map[string]json.RawMessage) []bidRow {
	var rows []bidRow
	for _, k := range []string{"Bid", "Bids", "bid", "bids", "result"} {
		if v := root[k]; len(v) > 0 {
			_ = json.Unmarshal(v, &rows)
			break
		}
	}
	return rows
}

func (e *Engine) queryAuctions() ([]*AuctionState, error) {
	base := []string{"query", "issuemarket", "list-auction", "--output", "json"}
	limit := strconv.Itoa(maxI(1, *flagPageLimit))

	var outRows []auctionRow
	pageKey := ""
	pageNum := 1

	for pages := 0; pages < *flagMaxPages; pages++ {
		args := append([]string{}, base...)
		if pageKey != "" {
			args = append(args, "--page-key", pageKey, "--page-limit", limit)
		} else {
			// first request: also support older page/limit-style in case next_key absent
			args = append(args, "--page-limit", limit, "--page-offset", strconv.Itoa((pageNum-1)*maxI(1, *flagPageLimit)))
		}
		args = append(args, e.sweArgs...)

		raw, err := runCmd(context.Background(), e.sweBin, args...)
		if err != nil {
			break
		}
		var root map[string]json.RawMessage
		if json.Unmarshal(raw, &root) != nil {
			break
		}

		rows := extractAuctions(root)
		if len(rows) == 0 {
			break
		}
		outRows = append(outRows, rows...)

		if p, ok := readPagination(root); ok && strings.TrimSpace(p.NextKey) != "" {
			pageKey = p.NextKey
			continue
		}

		// fallback offset pagination: stop when short page
		if len(rows) < *flagPageLimit {
			break
		}
		pageNum++
	}

	out := make([]*AuctionState, 0, len(outRows))
	now := time.Now()
	for _, r := range outRows {
		id := r.ID
		if id == "" {
			base := firstNonEmpty(r.Issue, r.Title)
			id = "auction-" + shortHash(base+r.Creator+r.Owner)
		}
		owner := firstNonEmpty(r.Owner, r.Creator)
		owner = e.normalizeAgentID(owner)
		win := e.normalizeAgentID(r.Winner)

		out = append(out, &AuctionState{
			ID: id, Issue: firstNonEmpty(r.Issue, r.Title), Status: r.Status,
			Owner: owner, Winner: win, Reward: r.Reward, Floor: r.CostFloor,
			Bids: map[string]float64{}, CreatedAt: now, UpdatedAt: now,
		})
	}
	return out, nil
}

func (e *Engine) queryBids() ([]bidRow, error) {
	base := []string{"query", "issuemarket", "list-bid", "--output", "json"}
	limit := strconv.Itoa(maxI(1, *flagPageLimit))

	var outRows []bidRow
	pageKey := ""
	pageNum := 1

	for pages := 0; pages < *flagMaxPages; pages++ {
		args := append([]string{}, base...)
		if pageKey != "" {
			args = append(args, "--page-key", pageKey, "--page-limit", limit)
		} else {
			args = append(args, "--page-limit", limit, "--page-offset", strconv.Itoa((pageNum-1)*maxI(1, *flagPageLimit)))
		}
		args = append(args, e.sweArgs...)

		raw, err := runCmd(context.Background(), e.sweBin, args...)
		if err != nil {
			break
		}
		var root map[string]json.RawMessage
		if json.Unmarshal(raw, &root) != nil {
			break
		}

		rows := extractBids(root)
		if len(rows) == 0 {
			break
		}
		outRows = append(outRows, rows...)

		if p, ok := readPagination(root); ok && strings.TrimSpace(p.NextKey) != "" {
			pageKey = p.NextKey
			continue
		}
		if len(rows) < *flagPageLimit {
			break
		}
		pageNum++
	}

	return outRows, nil
}

func (e *Engine) queryModuleParams() (map[string]any, error) {
	args := append([]string{"query", "issuemarket", "params", "--output", "json"}, e.sweArgs...)
	raw, err := runCmd(context.Background(), e.sweBin, args...)
	if err != nil {
		return nil, nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil, nil
	}
	return m, nil
}

// RPC status & header time
func (e *Engine) rpcLatestHeight(ctx context.Context) (int64, error) {
	var resp struct {
		SyncInfo struct {
			Latest string `json:"latest_block_height"`
		} `json:"sync_info"`
		Result struct {
			SyncInfo struct {
				Latest string `json:"latest_block_height"`
			} `json:"sync_info"`
		} `json:"result"`
	}
	if err := e.getJSON(ctx, e.rpcBase+"/status", &resp); err != nil {
		return 0, err
	}
	h := resp.SyncInfo.Latest
	if h == "" {
		h = resp.Result.SyncInfo.Latest
	}
	if h == "" {
		return 0, errors.New("no latest_block_height")
	}
	v, _ := strconv.ParseInt(h, 10, 64)
	return v, nil
}
func (e *Engine) rpcHeaderTime(ctx context.Context, height int64) (time.Time, error) {
	url := fmt.Sprintf("%s/block?height=%d", e.rpcBase, height)
	var resp struct {
		Block struct {
			Header struct {
				Time string `json:"time"`
			} `json:"header"`
		} `json:"block"`
		Result struct {
			Block struct {
				Header struct {
					Time string `json:"time"`
				} `json:"header"`
			} `json:"block"`
		} `json:"result"`
	}
	if err := e.getJSON(ctx, url, &resp); err != nil {
		return time.Time{}, err
	}
	t := resp.Block.Header.Time
	if t == "" {
		t = resp.Result.Block.Header.Time
	}
	if t == "" {
		return time.Time{}, errors.New("no header time")
	}
	if tm, err := time.Parse(time.RFC3339Nano, t); err == nil {
		return tm, nil
	}
	return time.Parse(time.RFC3339, t)
}

/***********************
 * Name Resolution
 ***********************/
func (e *Engine) refreshLabelsLocked() {
	// Preferred: JSON list
	if items := e.keyringListJSON(); len(items) > 0 {
		for _, it := range items {
			addr := strings.TrimSpace(it.Address)
			name := strings.TrimSpace(it.Name)
			if addr == "" || name == "" {
				continue
			}
			e.addrToName[addr] = name
			e.nameToAddr[name] = addr
			e.keyring[addr] = it
			if ag := e.agents[addr]; ag != nil {
				ag.Label = name
			}
		}
		return
	}

	// Fallback: names list → resolve addresses
	names, _ := e.keyringNames()
	for _, n := range names {
		if a, err := e.keyAddr(n); err == nil && a != "" {
			e.addrToName[a] = n
			e.nameToAddr[n] = a
			e.keyring[a] = keyItem{Name: n, Type: "local", Address: a}
			if ag := e.agents[a]; ag != nil {
				ag.Label = n
			}
		}
	}
}

// Normalize bidder/winner: if it’s a key name (agent_013), map to its address.
func (e *Engine) normalizeAgentID(s string) string {
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "cosmos1") {
		return s
	}
	if a, ok := e.nameToAddr[s]; ok {
		return a
	}
	return s
}

/***********************
 * HTTP utils & helpers
 ***********************/
func spaFileServer(fs http.FileSystem) http.Handler {
	f := http.FileServer(fs)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/" || strings.Contains(filepath.Base(p), ".") {
			f.ServeHTTP(w, r)
			return
		}
		if _, err := fs.Open(p); err == nil {
			f.ServeHTTP(w, r)
			return
		}
		r2 := *r
		r2.URL.Path = "/index.html"
		f.ServeHTTP(w, &r2)
	})
}
func writeJSONNoStore(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(v); err != nil {
		http.Error(w, `{"ok":false,"error":"encode failed"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		fmt.Printf("%s %s %s\n", r.Method, r.URL.Path, time.Since(start).Truncate(time.Millisecond))
	})
}

/***********************
 * Small helpers
 ***********************/
func (e *Engine) writeJSONL(_ any) {} // no-op; keep call sites

func runCmd(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("exec %s %s: %w (stderr=%s)", bin, strings.Join(args, " "), err, truncate(errb.String(), 300))
	}
	return out.Bytes(), nil
}
func (e *Engine) getJSON(ctx context.Context, url string, v any) error {
	if e.httpClient == nil {
		e.httpClient = &http.Client{Timeout: 6 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("GET %s: %s", url, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v)
}
func ensureAgent(m map[string]*AgentStats, addr, label string) *AgentStats {
	if a := m[addr]; a != nil {
		if label != "" {
			a.Label = label
		}
		return a
	}
	a := &AgentStats{Address: addr, Label: label}
	m[addr] = a
	return a
}
func topBidderOf(m map[string]float64) string {
	var best string
	var max float64
	for k, v := range m {
		if v >= max || best == "" {
			best, max = k, v
		}
	}
	return best
}
func simpleHistCounts(vals []float64, bins int) []int {
	if len(vals) == 0 || bins <= 0 {
		return nil
	}
	min, max := vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < min {
			min = v
		}
		if v > max {
			max = v
		}
	}
	if max == min {
		max = min + 1
	}
	step := (max - min) / float64(bins)
	if step <= 0 {
		step = 1
	}
	counts := make([]int, bins)
	for _, v := range vals {
		idx := int(math.Floor((v - min) / step))
		if idx < 0 {
			idx = 0
		}
		if idx >= bins {
			idx = bins - 1
		}
		counts[idx]++
	}
	return counts
}
func splitArgs(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	esc := false
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case r == '\\':
			esc = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
		case r == ' ' || r == '\t' || r == '\n':
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
func dotEsc(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}
func pnlFill(pnl float64) string {
	switch {
	case pnl > 0:
		return "#eaf7ef"
	case pnl < 0:
		return "#fdeaea"
	default:
		return "#f7f8fa"
	}
}
func shorten(addr string) string {
	if len(addr) <= 12 {
		return addr
	}
	return addr[:8] + "…" + addr[len(addr)-6:]
}
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
func recoverLog(tag string) {
	if r := recover(); r != nil {
		fmt.Printf("%s recovered: %v\n", tag, r)
	}
}
func maxI(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func minI(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// tiny generic ternary + string helper + id helper
func ifs[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
func shortHash(s string) string { sum := sha1.Sum([]byte(s)); return hex.EncodeToString(sum[:])[:8] }

// tolerant amount parser (handles "1000" string)
func parseAmount(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	s = strings.ReplaceAll(s, ",", "")
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

/***********************
 * Keyring helpers (JSON first)
 ***********************/
func (e *Engine) keyringListJSON() []keyItem {
	args := append([]string{"keys", "list", "--output", "json"}, e.sweArgs...)
	raw, err := runCmd(context.Background(), e.sweBin, args...)
	if err != nil || len(raw) == 0 {
		return nil
	}
	// Try array of objects
	var arr []keyItem
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		return arr
	}
	// Try { "keys": [ ... ] }
	var obj struct {
		Keys []keyItem `json:"keys"`
	}
	if json.Unmarshal(raw, &obj) == nil && len(obj.Keys) > 0 {
		return obj.Keys
	}
	return nil
}

func (e *Engine) keyringNames() ([]string, error) {
	args := append([]string{"keys", "list", "--list-names"}, e.sweArgs...)
	raw, err := runCmd(context.Background(), e.sweBin, args...)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var out []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}
func (e *Engine) keyAddr(name string) (string, error) {
	args := append([]string{"keys", "show", name, "-a"}, e.sweArgs...)
	raw, err := runCmd(context.Background(), e.sweBin, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

/***********************
 * Bid de-duplication key
 ***********************/
func (e *Engine) bidKey(b bidRow) string {
	if strings.TrimSpace(b.ID) != "" {
		return "id:" + strings.TrimSpace(b.ID)
	}
	auc := strings.TrimSpace(b.AuctionID)
	if auc == "" {
		auc = strings.TrimSpace(b.AuctionId)
	}
	return "sig:a=" + auc + "|bidder=" + strings.TrimSpace(b.Bidder) + "|amt=" + strings.TrimSpace(b.Amount)
}
