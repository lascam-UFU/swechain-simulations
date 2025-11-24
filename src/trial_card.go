// trial_card.go — canonical econ/network dump + trial cards (single + paired)
//
// Modes:
//
//   1) Compute mode (default):
//        - Talks to swechaind (issuemarket list-auction / list-bid)
//        - Computes experiment-independent metrics + microdata:
//            * Task completion
//            * Outsourcing cost (level + dispersion)
//            * Revenue concentration (Gini, HHI, top-k shares)
//            * Competition and participation
//            * Auction-level microdata (per auction)
//            * Bid-level microdata (per bid)
//            * Raw auctions and bids from the chain
//        - Outputs to --outdir (default ./artifact/results):
//            * trial_card.json  (canonical, simulation-agnostic data dump)
//            * trial_card.svg   (single-run econ/network summary figure)
//            * trial_card.pdf   (via rsvg-convert, unless --no-pdf)
//
//   2) Compare mode (--compare):
//        - Does NOT talk to the chain
//        - Reads two trial_card.json files (baseline + intervention)
//        - Outputs to --outdir (default ./artifact/compare):
//            * trial_pair.json  (headline deltas for the pair)
//            * trial_pair.svg   (paired econ/network “trial card” figure)
//            * trial_pair.pdf   (via rsvg-convert, unless --no-pdf)
//
// Typical flow per experiment:
//
//   # 1. After baseline run
//   go build -o bin/trial_card ./src/trial_card.go
//
//   ./bin/trial_card \
//     --bin swechaind \
//     --node tcp://localhost:26657 \
//     --home "${HOME}/.swechain" \
//     --outdir ./simB/artifact/baseline \
//     --output text
//
//   # 2. After intervention run
//   ./bin/trial_card \
//     --bin swechaind \
//     --node tcp://localhost:26657 \
//     --home "${HOME}/.swechain" \
//     --outdir ./simB/artifact/intervention \
//     --output text
//
//   # 3. Paired trial card (baseline vs intervention)
//   ./bin/trial_card \
//     --compare \
//     --baseline ./simB/artifact/baseline/trial_card.json \
//     --intervention ./simB/artifact/intervention/trial_card.json \
//     --outdir ./simB/artifact/compare \
//     --label "Sim B — Price-signal utilization" \
//     --output text

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- CLI flags ----------

// Chain / compute-mode flags
var (
	flagNode      = flag.String("node", "tcp://localhost:26657", "CometBFT RPC endpoint for swechaind (compute mode)")
	flagHeight    = flag.Int("height", 0, "Query a specific height (0 = head)")
	flagPageLimit = flag.Int("page-limit", 200, "Pagination page size for swechaind queries")
	flagVerbose   = flag.Bool("verbose", false, "Verbose logging")
	flagBin       = flag.String("bin", "swechaind", "Path to swechaind binary")
	flagHome      = flag.String("home", "", "swechaind home directory (optional)")

	flagOutDir   = flag.String("outdir", "./artifact/results", "Output directory")
	flagOutput   = flag.String("output", "json", "Output format: json|text")
	flagWidth    = flag.Int("width", 1150, "Figure width (px)")
	flagHeightPx = flag.Int("height_px", 520, "Figure height (px)")
	flagTitle    = flag.String("title", "", "Unused figure title placeholder (LaTeX will caption)")
	flagNoPDF    = flag.Bool("no-pdf", false, "Skip PDF generation (leave only SVG)")

	// Compare-mode flags
	flagCompare      = flag.Bool("compare", false, "Compare two precomputed trial_card.json runs (no chain access)")
	flagBaseline     = flag.String("baseline", "", "Path to baseline trial_card.json (compare mode)")
	flagIntervention = flag.String("intervention", "", "Path to intervention trial_card.json (compare mode)")
	flagLabel        = flag.String("label", "", "Optional trial label to show inside the card (compare mode)")
)

// ---------- Chain types ----------

type Auction struct {
	ID          string `json:"id"`
	Issue       string `json:"issue"`
	Description string `json:"description"`
	Status      string `json:"status"`
	Winner      string `json:"winner"`
	Creator     string `json:"creator"`
}

type Bid struct {
	ID        string      `json:"id"`
	AuctionID string      `json:"auctionId"`
	Amount    interface{} `json:"amount"`
	Price     interface{} `json:"price"`
	Bidder    string      `json:"bidder"`
}

type paginationSection struct {
	NextKey string `json:"next_key"`
	Total   string `json:"total"`
}

type paginationEnvelope struct {
	Auction    []Auction          `json:"Auction"`
	Bid        []Bid              `json:"Bid"`
	Pagination *paginationSection `json:"pagination"`
}

// ---------- Microdata types ----------

type AuctionMicro struct {
	AuctionID            string  `json:"auction_id"`
	HasBids              bool    `json:"has_bids"`
	HasWinner            bool    `json:"has_winner"`
	CompletedAuction     bool    `json:"completed_auction"`
	WinningPrice         float64 `json:"winning_price,omitempty"`
	SecondBestPrice      float64 `json:"second_best_price,omitempty"`
	BestSecondGap        float64 `json:"best_second_gap,omitempty"`
	BestSecondRatio      float64 `json:"best_second_ratio,omitempty"`
	NumBids              int     `json:"num_bids"`
	NumDistinctBidders   int     `json:"num_distinct_bidders"`
	WinnerAddress        string  `json:"winner_address,omitempty"`
	HasSecondDistinctBid bool    `json:"has_second_distinct_bid"`
}

type BidMicro struct {
	AuctionID string  `json:"auction_id"`
	Bidder    string  `json:"bidder"`
	Price     float64 `json:"price"`
	IsWinning bool    `json:"is_winning"`
}

// ---------- Metrics struct (compute + compare) ----------

type RunMetrics struct {
	// Volume
	AuctionsTotal       int `json:"auctions_total"`
	BidsTotal           int `json:"bids_total"`
	AuctionsWithAnyBids int `json:"auctions_with_any_bids"`

	// Completion / participation
	CompletedAuctions    int     `json:"completed_auctions"`
	CompletionRate       float64 `json:"completion_rate"`
	AuctionsWithBidsRate float64 `json:"auctions_with_bids_rate"`

	// Cost / winning prices
	TotalCost          float64   `json:"total_outsourcing_cost"`
	MeanCost           float64   `json:"mean_cost_per_completed_task"`
	WinningPriceMin    float64   `json:"winning_price_min"`
	WinningPriceMax    float64   `json:"winning_price_max"`
	WinningPriceMedian float64   `json:"winning_price_median"`
	WinningPriceStd    float64   `json:"winning_price_std"`
	WinningPriceCV     float64   `json:"winning_price_cv"`
	WinningPrices      []float64 `json:"winning_prices"`

	// Bidding structure / competition
	MeanBidsPerAuction          float64 `json:"mean_bids_per_auction"`
	MeanBidsPerCompletedAuction float64 `json:"mean_bids_per_completed_auction"`
	AuctionsSingleBid           int     `json:"auctions_single_bid"`
	AuctionsMultiBid            int     `json:"auctions_multi_bid"`
	ShareSingleBid              float64 `json:"share_single_bid"`
	ShareMultiBid               float64 `json:"share_multi_bid"`
	MeanBestSecondGap           float64 `json:"mean_best_second_gap"`
	MeanBestSecondRatio         float64 `json:"mean_best_second_ratio"`
	BidsPerAuction              []int   `json:"bids_per_auction"`

	// Agent participation / “network-ish”
	DistinctBidders               int     `json:"distinct_bidders"`
	DistinctWinningBidders        int     `json:"distinct_winning_bidders"`
	UniqueBidderAuctionPairs      int     `json:"unique_bidder_auction_pairs"`
	MeanDistinctBiddersPerAuction float64 `json:"mean_distinct_bidders_per_auction"`
	MeanAuctionsPerBidder         float64 `json:"mean_auctions_bid_per_bidder"`
	MeanWinsPerWinner             float64 `json:"mean_auctions_won_per_winning_bidder"`
	ShareOfBiddersWithWins        float64 `json:"share_of_bidders_with_wins"`

	// Concentration
	RevenueGini float64 `json:"revenue_gini"`
	RevenueHHI  float64 `json:"revenue_hhi"`
	Top1Share   float64 `json:"top1_revenue_share"`
	Top3Share   float64 `json:"top3_revenue_share"`
	Top5Share   float64 `json:"top5_revenue_share"`

	// Microdata and raw
	AuctionMicro []AuctionMicro `json:"auction_micro"`
	BidMicro     []BidMicro     `json:"bid_micro"`
	RawAuctions  []Auction      `json:"raw_auctions"`
	RawBids      []Bid          `json:"raw_bids"`

	GeneratedAtUTC string `json:"generated_at_utc"`
	QueriedHeight  int    `json:"queried_height"`
}

// ---------- Trial card struct (compare mode) ----------

type TrialCard struct {
	Label string `json:"label"`

	BaselineHeight     int    `json:"baseline_height"`
	InterventionHeight int    `json:"intervention_height"`
	BaselineGenerated  string `json:"baseline_generated_at_utc"`
	IntervGenerated    string `json:"intervention_generated_at_utc"`

	CompletionBaseline     float64 `json:"completion_baseline"`
	CompletionIntervention float64 `json:"completion_intervention"`
	CompletionDelta        float64 `json:"completion_delta"`

	MeanCostBaseline     float64 `json:"mean_cost_baseline"`
	MeanCostIntervention float64 `json:"mean_cost_intervention"`
	MeanCostDelta        float64 `json:"mean_cost_delta"`

	GiniBaseline     float64 `json:"gini_baseline"`
	GiniIntervention float64 `json:"gini_intervention"`
	GiniDelta        float64 `json:"gini_delta"`

	HHIBaseline     float64 `json:"hhi_baseline"`
	HHIIntervention float64 `json:"hhi_intervention"`
	HHIDelta        float64 `json:"hhi_delta"`

	ShareMultiBidBaseline     float64 `json:"share_multi_bid_baseline"`
	ShareMultiBidIntervention float64 `json:"share_multi_bid_intervention"`
	ShareMultiBidDelta        float64 `json:"share_multi_bid_delta"`

	ShareWinnersBaseline     float64 `json:"share_bidders_with_wins_baseline"`
	ShareWinnersIntervention float64 `json:"share_bidders_with_wins_intervention"`
	ShareWinnersDelta        float64 `json:"share_bidders_with_wins_delta"`

	Top3ShareBaseline     float64 `json:"top3_share_baseline"`
	Top3ShareIntervention float64 `json:"top3_share_intervention"`
	Top3ShareDelta        float64 `json:"top3_share_delta"`

	GeneratedAtUTC string `json:"generated_at_utc"`
}

// ---------- Utils ----------

func vlogf(enabled bool, f string, a ...any) {
	if enabled {
		fmt.Fprintf(os.Stderr, f+"\n", a...)
	}
}

var reCoin = regexp.MustCompile(`^\s*([0-9]+(?:\.[0-9]+)?)`)

func parseAmountFlexible(v interface{}) (float64, bool) {
	switch t := v.(type) {
	case nil:
		return 0, false
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		return t, true
	case json.Number:
		f, err := t.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return 0, false
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
		if m := reCoin.FindStringSubmatch(s); len(m) == 2 {
			if f, err := strconv.ParseFloat(m[1], 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f, true
			}
		}
		return 0, false
	default:
		b, _ := json.Marshal(v)
		return parseAmountFlexible(string(b))
	}
}

func runCmdJSON(ctx context.Context, args []string, verbose bool) (map[string]any, error) {
	if verbose {
		fmt.Fprintf(os.Stderr, "exec: %s %s\n", *flagBin, strings.Join(args, " "))
	}
	cmd := exec.CommandContext(ctx, *flagBin, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(out.Bytes()))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func addQueryFlags(args *[]string) {
	*args = append(*args, "--node", *flagNode, "--output", "json")
	if *flagHome != "" {
		*args = append(*args, "--home", *flagHome)
	}
	if *flagHeight > 0 {
		*args = append(*args, "--height", fmt.Sprintf("%d", *flagHeight))
	}
}

// ---------- Chain queries ----------

func fetchAllAuctions(ctx context.Context, verbose bool) ([]Auction, int, error) {
	var res []Auction
	pages := 0
	var pageKey string

	for {
		args := []string{"query", "issuemarket", "list-auction", "--page-limit", fmt.Sprintf("%d", *flagPageLimit)}
		if pageKey != "" {
			args = append(args, "--page-key", pageKey)
		}
		addQueryFlags(&args)

		m, err := runCmdJSON(ctx, args, verbose)
		if err != nil {
			return nil, pages, err
		}
		pages++

		var env paginationEnvelope
		b, _ := json.Marshal(m)
		_ = json.Unmarshal(b, &env)

		if len(env.Auction) == 0 {
			if arr, ok := m["auction"].([]any); ok {
				for _, it := range arr {
					bb, _ := json.Marshal(it)
					var a Auction
					_ = json.Unmarshal(bb, &a)
					res = append(res, a)
				}
			}
		} else {
			res = append(res, env.Auction...)
		}

		nk := ""
		if env.Pagination != nil && env.Pagination.NextKey != "" {
			nk = env.Pagination.NextKey
		} else if pag, ok := m["pagination"].(map[string]any); ok {
			if s, ok := pag["next_key"].(string); ok {
				nk = s
			}
		}
		if nk == "" {
			break
		}
		decoded, err := base64.StdEncoding.DecodeString(nk)
		if err != nil {
			pageKey = nk
		} else {
			pageKey = string(decoded)
		}
	}

	return res, pages, nil
}

func fetchAllBids(ctx context.Context, verbose bool) ([]Bid, int, error) {
	var res []Bid
	pages := 0
	var pageKey string

	for {
		args := []string{"query", "issuemarket", "list-bid", "--page-limit", fmt.Sprintf("%d", *flagPageLimit)}
		if pageKey != "" {
			args = append(args, "--page-key", pageKey)
		}
		addQueryFlags(&args)

		m, err := runCmdJSON(ctx, args, verbose)
		if err != nil {
			return nil, pages, err
		}
		pages++

		var env paginationEnvelope
		b, _ := json.Marshal(m)
		_ = json.Unmarshal(b, &env)

		if len(env.Bid) == 0 {
			if arr, ok := m["bid"].([]any); ok {
				for _, it := range arr {
					bb, _ := json.Marshal(it)
					var bd Bid
					_ = json.Unmarshal(bb, &bd)
					res = append(res, bd)
				}
			}
		} else {
			res = append(res, env.Bid...)
		}

		nk := ""
		if env.Pagination != nil && env.Pagination.NextKey != "" {
			nk = env.Pagination.NextKey
		} else if pag, ok := m["pagination"].(map[string]any); ok {
			if s, ok := pag["next_key"].(string); ok {
				nk = s
			}
		}
		if nk == "" {
			break
		}
		decoded, err := base64.StdEncoding.DecodeString(nk)
		if err != nil {
			pageKey = nk
		} else {
			pageKey = string(decoded)
		}
	}

	return res, pages, nil
}

func queryHeadHeight(ctx context.Context, verbose bool) (int, error) {
	args := []string{"status"}
	if *flagNode != "" {
		args = append(args, "--node", *flagNode)
	}
	if *flagHome != "" {
		args = append(args, "--home", *flagHome)
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "exec: %s %s\n", *flagBin, strings.Join(args, " "))
	}
	cmd := exec.CommandContext(ctx, *flagBin, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return 0, err
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		return 0, err
	}

	var height int
	if si, ok := m["SyncInfo"].(map[string]any); ok {
		if h, ok := si["latest_block_height"].(json.Number); ok {
			i, _ := h.Int64()
			height = int(i)
		} else if hs, ok := si["latest_block_height"].(string); ok {
			if i, err := strconv.Atoi(hs); err == nil {
				height = i
			}
		}
	} else if si, ok := m["sync_info"].(map[string]any); ok {
		if h, ok := si["latest_block_height"].(json.Number); ok {
			i, _ := h.Int64()
			height = int(i)
		} else if hs, ok := si["latest_block_height"].(string); ok {
			if i, err := strconv.Atoi(hs); err == nil {
				height = i
			}
		}
	}
	return height, nil
}

// ---------- Econ / network helpers ----------

func revenueSliceFromMap(m map[string]float64) []float64 {
	vals := make([]float64, 0, len(m))
	for _, v := range m {
		if v < 0 {
			v = 0
		}
		vals = append(vals, v)
	}
	sort.Float64s(vals)
	return vals
}

func giniFromMap(m map[string]float64) float64 {
	vals := revenueSliceFromMap(m)
	n := len(vals)
	if n == 0 {
		return 0
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	if sum == 0 {
		return 0
	}

	weighted := 0.0
	for i, v := range vals {
		weighted += float64(i+1) * v
	}
	nf := float64(n)
	return (2*weighted)/(nf*sum) - (nf+1)/nf
}

func revenueHHIFromMap(m map[string]float64) float64 {
	if len(m) == 0 {
		return 0
	}
	total := 0.0
	for _, v := range m {
		if v < 0 {
			v = 0
		}
		total += v
	}
	if total == 0 {
		return 0
	}
	hhi := 0.0
	for _, v := range m {
		if v < 0 {
			v = 0
		}
		s := v / total
		hhi += s * s
	}
	return hhi
}

func topSharesFromMap(m map[string]float64) (top1, top3, top5 float64) {
	vals := make([]float64, 0, len(m))
	for _, v := range m {
		if v < 0 {
			v = 0
		}
		vals = append(vals, v)
	}
	if len(vals) == 0 {
		return 0, 0, 0
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(vals)))
	total := 0.0
	for _, v := range vals {
		total += v
	}
	if total == 0 {
		return 0, 0, 0
	}
	n := len(vals)

	sumTop := func(k int) float64 {
		limit := k
		if n < k {
			limit = n
		}
		s := 0.0
		for i := 0; i < limit; i++ {
			s += vals[i]
		}
		return s / total
	}

	return sumTop(1), sumTop(3), sumTop(5)
}

func escapeXML(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func svgToPDF(svgPath, pdfPath string) error {
	bin, err := exec.LookPath("rsvg-convert")
	if err != nil {
		return fmt.Errorf("rsvg-convert not found in PATH")
	}
	cmd := exec.Command(bin, "-f", "pdf", "-o", pdfPath, svgPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// ---------- Single-run metrics figure (compute mode) ----------

func writeMetricsSVG(path string, m RunMetrics, width, height int, _ string) error {
	if width < 700 || height < 260 {
		return fmt.Errorf("figure size too small")
	}
	w := float64(width)
	h := float64(height)

	paddingTop := 30.0
	paddingBottom := 45.0
	paddingLeft := 120.0
	paddingRight := 24.0

	// Decide layout: left side for bars, right side for stats panel
	statsWidth := 360.0
	availW := w - paddingLeft - paddingRight
	if availW < statsWidth+200 {
		statsWidth = availW * 0.45
	}
	if statsWidth < 260 {
		statsWidth = 260
	}
	statsX := w - statsWidth - paddingRight
	barsLeft := paddingLeft
	barsRight := statsX - 26.0
	if barsRight <= barsLeft+80 {
		return fmt.Errorf("not enough width for bars + stats panel")
	}

	plotW := barsRight - barsLeft
	plotTop := paddingTop
	plotBottom := h - paddingBottom
	plotH := plotBottom - plotTop
	if plotH <= 0 {
		return fmt.Errorf("invalid plot height")
	}

	type ratioBar struct {
		label string
		value float64
		color string
	}
	ratios := []ratioBar{
		{"Completion rate", clamp01(m.CompletionRate), "#1f77b4"},
		{"Auctions with bids", clamp01(m.AuctionsWithBidsRate), "#2ca02c"},
		{"Revenue Gini", clamp01(m.RevenueGini), "#ff7f0e"},
		{"Top-1 revenue share", clamp01(m.Top1Share), "#9467bd"},
		{"Top-3 revenue share", clamp01(m.Top3Share), "#8c564b"},
	}

	barCount := len(ratios)
	rowH := plotH / float64(barCount)

	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sb.WriteString(fmt.Sprintf(
		`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d">`+"\n",
		width, height,
	))

	// Vertical grid + x-axis labels (0–1)
	for i := 0; i <= 4; i++ {
		v := float64(i) / 4.0
		x := barsLeft + v*plotW
		sb.WriteString(fmt.Sprintf(
			`<line x1="%f" y1="%f" x2="%f" y2="%f" stroke="#e0e0e0" stroke-width="1"/>`+"\n",
			x, plotTop, x, plotBottom,
		))
		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-size="11" font-family="sans-serif" text-anchor="middle">%.2f</text>`+"\n",
			x, plotBottom+16, v,
		))
	}

	// Axis label
	sb.WriteString(fmt.Sprintf(
		`<text x="%f" y="%f" text-anchor="middle" font-family="sans-serif" font-size="12">Ratios (0–1): completion, participation, and revenue concentration</text>`+"\n",
		barsLeft+plotW/2, plotBottom+32,
	))

	// Bars
	for i, r := range ratios {
		cy := plotTop + rowH*(float64(i)+0.5)
		barLen := r.value * plotW

		// Track
		sb.WriteString(fmt.Sprintf(
			`<rect x="%f" y="%f" width="%f" height="%f" fill="#f0f0f5" fill-opacity="1.0" rx="4"/>`+"\n",
			barsLeft, cy-rowH*0.28, plotW, rowH*0.56,
		))

		// Filled bar
		sb.WriteString(fmt.Sprintf(
			`<rect x="%f" y="%f" width="%f" height="%f" fill="%s" fill-opacity="0.9" rx="4"/>`+"\n",
			barsLeft, cy-rowH*0.24, barLen, rowH*0.48, r.color,
		))

		// Label on the left
		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-size="11" font-family="sans-serif" text-anchor="end">%s</text>`+"\n",
			barsLeft-8, cy+4, escapeXML(r.label),
		))

		// Numeric value
		valX := barsLeft + barLen + 6
		if valX > barsLeft+plotW-10 {
			valX = barsLeft + plotW - 10
		}
		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-size="11" font-family="monospace" text-anchor="start">%.4f</text>`+"\n",
			valX, cy+4, r.value,
		))
	}

	// Small legend
	legendX := barsLeft
	legendY := plotTop - 10
	if legendY < 18 {
		legendY = 18
	}
	sb.WriteString(fmt.Sprintf(
		`<rect x="%f" y="%f" width="260" height="32" fill="#ffffff" fill-opacity="0.85" stroke="#dddddd" stroke-width="0.6" rx="6"/>`+"\n",
		legendX-4, legendY-18,
	))
	legendItems := []struct {
		color string
		text  string
		xOff  float64
	}{
		{"#1f77b4", "Completion", 0},
		{"#2ca02c", "Auctions with bids", 90},
		{"#ff7f0e", "Concentration", 215},
	}
	for _, it := range legendItems {
		x := legendX + it.xOff
		sb.WriteString(fmt.Sprintf(
			`<rect x="%f" y="%f" width="10" height="10" fill="%s"/>`+"\n",
			x, legendY-12, it.color,
		))
		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-family="sans-serif" font-size="10">%s</text>`+"\n",
			x+14, legendY-3, escapeXML(it.text),
		))
	}

	// Right side: stats panel (reuse statsWidth / statsX)
	panelX := statsX
	panelY := plotTop
	panelW := statsWidth
	panelH := plotH

	sb.WriteString(fmt.Sprintf(
		`<rect x="%f" y="%f" width="%f" height="%f" fill="#f9f9ff" fill-opacity="0.97" stroke="#cccccc" stroke-width="0.8" rx="8"/>`+"\n",
		panelX, panelY, panelW, panelH,
	))

	tx := panelX + 14
	ty := panelY + 20
	lineH := 16.0

	type statLine struct {
		label string
		val   string
	}

	withBidsPct := 0.0
	if m.AuctionsTotal > 0 {
		withBidsPct = 100 * m.AuctionsWithBidsRate
	}
	completionPct := 0.0
	if m.AuctionsTotal > 0 {
		completionPct = 100 * m.CompletionRate
	}
	shareWinners := m.ShareOfBiddersWithWins * 100
	singleBidPct := m.ShareSingleBid * 100
	multiBidPct := m.ShareMultiBid * 100

	sections := []struct {
		title string
		items []statLine
	}{
		{
			title: "Volume",
			items: []statLine{
				{"Auctions total", fmt.Sprintf("%d", m.AuctionsTotal)},
				{"Auctions with bids", fmt.Sprintf("%d (%.1f%%)", m.AuctionsWithAnyBids, withBidsPct)},
				{"Completed (with winning bid)", fmt.Sprintf("%d (%.1f%%)", m.CompletedAuctions, completionPct)},
			},
		},
		{
			title: "Auction competition",
			items: []statLine{
				{"Bids total", fmt.Sprintf("%d", m.BidsTotal)},
				{"Mean bids per auction", fmt.Sprintf("%.2f", m.MeanBidsPerAuction)},
				{"Single / multi-bid auctions", fmt.Sprintf("%d / %d (%.1f%% / %.1f%%)", m.AuctionsSingleBid, m.AuctionsMultiBid, singleBidPct, multiBidPct)},
				{"Best–second gap / ratio", fmt.Sprintf("%.4f / %.3f", m.MeanBestSecondGap, m.MeanBestSecondRatio)},
			},
		},
		{
			title: "Economic outcomes",
			items: []statLine{
				{"Total outsourcing cost", fmt.Sprintf("%.4f", m.TotalCost)},
				{"Mean cost per completed task", fmt.Sprintf("%.4f", m.MeanCost)},
				{"Win price min/med/max", fmt.Sprintf("%.4f / %.4f / %.4f", m.WinningPriceMin, m.WinningPriceMedian, m.WinningPriceMax)},
				{"Win price std dev / CV", fmt.Sprintf("%.4f / %.4f", m.WinningPriceStd, m.WinningPriceCV)},
			},
		},
		{
			title: "Network & concentration",
			items: []statLine{
				{"Distinct bidders", fmt.Sprintf("%d", m.DistinctBidders)},
				{"Distinct winning bidders", fmt.Sprintf("%d", m.DistinctWinningBidders)},
				{"Bidders with at least one win", fmt.Sprintf("%.1f%%", shareWinners)},
				{"Unique bidder–auction pairs", fmt.Sprintf("%d", m.UniqueBidderAuctionPairs)},
				{"Mean distinct bidders/auction", fmt.Sprintf("%.2f", m.MeanDistinctBiddersPerAuction)},
				{"Mean auctions per bidder", fmt.Sprintf("%.2f", m.MeanAuctionsPerBidder)},
				{"Mean wins per winning bidder", fmt.Sprintf("%.2f", m.MeanWinsPerWinner)},
				{"Revenue Gini / HHI", fmt.Sprintf("%.4f / %.4f", m.RevenueGini, m.RevenueHHI)},
				{"Top-1/3/5 revenue share", fmt.Sprintf("%.3f / %.3f / %.3f", m.Top1Share, m.Top3Share, m.Top5Share)},
			},
		},
	}

	for si, sec := range sections {
		if si == 0 {
			sb.WriteString(fmt.Sprintf(
				`<text x="%f" y="%f" font-family="sans-serif" font-size="12" font-weight="bold">%s</text>`+"\n",
				tx, ty, escapeXML(sec.title),
			))
		} else {
			sb.WriteString(fmt.Sprintf(
				`<text x="%f" y="%f" font-family="sans-serif" font-size="12" font-weight="bold">%s</text>`+"\n",
				tx, ty+4, escapeXML(sec.title),
			))
			ty += 4
		}
		ty += lineH

		for _, s := range sec.items {
			sb.WriteString(fmt.Sprintf(
				`<text x="%f" y="%f" font-family="sans-serif" font-size="11">%s:</text>`+"\n",
				tx, ty, escapeXML(s.label),
			))
			sb.WriteString(fmt.Sprintf(
				`<text x="%f" y="%f" font-family="monospace" font-size="11" text-anchor="end">%s</text>`+"\n",
				panelX+panelW-10, ty, escapeXML(s.val),
			))
			ty += lineH
		}
		ty += 2
	}

	if ty > panelY+panelH-8 {
		ty = panelY + panelH - 8
	}
	sb.WriteString(fmt.Sprintf(
		`<text x="%f" y="%f" font-family="sans-serif" font-size="9" fill="#666666">Height: %d  •  Generated: %s</text>`+"\n",
		tx, ty, m.QueriedHeight, escapeXML(m.GeneratedAtUTC),
	))

	sb.WriteString("</svg>\n")
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}

// ---------- Single-run compute mode ----------

func runCompute() {
	ctx := context.Background()

	height := *flagHeight
	if height == 0 {
		if h, err := queryHeadHeight(ctx, *flagVerbose); err == nil && h > 0 {
			height = h
		}
	}

	auctions, apages, err := fetchAllAuctions(ctx, *flagVerbose)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fetch auctions error: %v\n", err)
		os.Exit(1)
	}
	bids, bpages, err := fetchAllBids(ctx, *flagVerbose)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fetch bids error: %v\n", err)
		os.Exit(1)
	}
	vlogf(*flagVerbose, "fetched %d auctions in %d pages, %d bids in %d pages", len(auctions), apages, len(bids), bpages)

	bidsByAuction := make(map[string][]Bid)
	lowestByAuction := make(map[string]float64)

	bidderSet := make(map[string]struct{})
	bidderAuctionPairSet := make(map[string]struct{})
	auctionsPerBidder := make(map[string]int)

	// First pass over bids: index by auction, track lowest price, bidder-coverage
	for _, b := range bids {
		aid := b.AuctionID
		if aid == "" {
			var raw map[string]any
			j, _ := json.Marshal(b)
			_ = json.Unmarshal(j, &raw)
			for _, k := range []string{"auction_id", "auctionId", "auction", "AuctionID", "AuctionId"} {
				if v, ok := raw[k]; ok {
					switch vv := v.(type) {
					case string:
						if vv != "" {
							aid = vv
						}
					case json.Number:
						aid = vv.String()
					}
				}
				if aid != "" {
					break
				}
			}
		}
		if aid == "" {
			continue
		}

		price, ok := parseAmountFlexible(b.Price)
		if !ok {
			price, ok = parseAmountFlexible(b.Amount)
			if !ok {
				continue
			}
		}

		bidsByAuction[aid] = append(bidsByAuction[aid], b)
		cur, exists := lowestByAuction[aid]
		if !exists || price < cur {
			lowestByAuction[aid] = price
		}

		if b.Bidder != "" {
			bidderSet[b.Bidder] = struct{}{}
			key := aid + "|" + b.Bidder
			if _, ok := bidderAuctionPairSet[key]; !ok {
				bidderAuctionPairSet[key] = struct{}{}
				auctionsPerBidder[b.Bidder]++
			}
		}
	}

	auctionsWithAnyBids := 0
	completedAuctions := 0
	var totalWinningCost float64
	winnerRevenue := make(map[string]float64)
	winsPerBidder := make(map[string]int)
	winPairsSeen := make(map[string]struct{})
	bidsOnCompleted := 0
	sumDistinctBiddersPerAuction := 0
	winningPrices := make([]float64, 0)

	auctionsSingleBid := 0
	auctionsMultiBid := 0
	var sumBestSecondGap float64
	var sumBestSecondRatio float64
	countAuctionsWithSecond := 0

	auctionMicro := make([]AuctionMicro, 0, len(auctions))
	bidsPerAuction := make([]int, 0, len(auctions))

	// Second pass over auctions: aggregate + auction micro
	for _, a := range auctions {
		aid := a.ID
		aBids := bidsByAuction[aid]
		numBids := len(aBids)
		bidsPerAuction = append(bidsPerAuction, numBids)

		auctionBidderSet := make(map[string]struct{})
		for _, b := range aBids {
			if b.Bidder != "" {
				auctionBidderSet[b.Bidder] = struct{}{}
			}
		}
		numDistinctBidders := len(auctionBidderSet)
		sumDistinctBiddersPerAuction += numDistinctBidders

		hasBids := numBids > 0
		if hasBids {
			auctionsWithAnyBids++
		}

		if numBids == 1 {
			auctionsSingleBid++
		} else if numBids >= 2 {
			auctionsMultiBid++
		}

		best, hasBest := lowestByAuction[aid]

		secondBest := math.Inf(1)
		hasSecond := false
		if hasBest && numBids >= 2 {
			for _, b := range aBids {
				price, ok := parseAmountFlexible(b.Price)
				if !ok {
					price, ok = parseAmountFlexible(b.Amount)
					if !ok {
						continue
					}
				}
				if price == best {
					continue
				}
				if price < secondBest {
					secondBest = price
					hasSecond = true
				}
			}
		}

		var bestSecondGap float64
		var bestSecondRatio float64
		if hasBest && hasSecond && best > 0 {
			bestSecondGap = secondBest - best
			bestSecondRatio = secondBest / best
			sumBestSecondGap += bestSecondGap
			sumBestSecondRatio += bestSecondRatio
			countAuctionsWithSecond++
		}

		if hasBest {
			completedAuctions++
			totalWinningCost += best
			bidsOnCompleted += numBids
			winningPrices = append(winningPrices, best)

			for _, b := range aBids {
				price, ok := parseAmountFlexible(b.Price)
				if !ok {
					price, ok = parseAmountFlexible(b.Amount)
					if !ok {
						continue
					}
				}
				if price == best && b.Bidder != "" {
					winnerRevenue[b.Bidder] += price
					keyWin := aid + "|" + b.Bidder
					if _, ok := winPairsSeen[keyWin]; !ok {
						winPairsSeen[keyWin] = struct{}{}
						winsPerBidder[b.Bidder]++
					}
				}
			}
		}

		am := AuctionMicro{
			AuctionID:            aid,
			HasBids:              hasBids,
			HasWinner:            hasBest || a.Winner != "",
			CompletedAuction:     hasBest,
			WinningPrice:         0,
			SecondBestPrice:      0,
			BestSecondGap:        bestSecondGap,
			BestSecondRatio:      bestSecondRatio,
			NumBids:              numBids,
			NumDistinctBidders:   numDistinctBidders,
			WinnerAddress:        a.Winner,
			HasSecondDistinctBid: hasSecond,
		}
		if hasBest {
			am.WinningPrice = best
		}
		if hasSecond {
			am.SecondBestPrice = secondBest
		}
		auctionMicro = append(auctionMicro, am)
	}

	// Third pass over bids: bid-level microdata
	bidMicro := make([]BidMicro, 0, len(bids))
	for _, b := range bids {
		aid := b.AuctionID
		if aid == "" {
			var raw map[string]any
			j, _ := json.Marshal(b)
			_ = json.Unmarshal(j, &raw)
			for _, k := range []string{"auction_id", "auctionId", "auction", "AuctionID", "AuctionId"} {
				if v, ok := raw[k]; ok {
					switch vv := v.(type) {
					case string:
						if vv != "" {
							aid = vv
						}
					case json.Number:
						aid = vv.String()
					}
				}
				if aid != "" {
					break
				}
			}
		}
		if aid == "" {
			continue
		}

		price, ok := parseAmountFlexible(b.Price)
		if !ok {
			price, ok = parseAmountFlexible(b.Amount)
			if !ok {
				continue
			}
		}

		best, hasBest := lowestByAuction[aid]
		isWin := hasBest && price == best

		bidMicro = append(bidMicro, BidMicro{
			AuctionID: aid,
			Bidder:    b.Bidder,
			Price:     price,
			IsWinning: isWin,
		})
	}

	auctionsTotal := len(auctions)
	bidsTotal := len(bids)
	uniqueBidderAuctionPairs := len(bidderAuctionPairSet)

	completionRate := 0.0
	auctionsWithBidsRate := 0.0
	meanBidsPerAuction := 0.0
	meanBidsPerCompleted := 0.0

	if auctionsTotal > 0 {
		completionRate = float64(completedAuctions) / float64(auctionsTotal)
		auctionsWithBidsRate = float64(auctionsWithAnyBids) / float64(auctionsTotal)
		meanBidsPerAuction = float64(bidsTotal) / float64(auctionsTotal)
	}
	if completedAuctions > 0 {
		meanBidsPerCompleted = float64(bidsOnCompleted) / float64(completedAuctions)
	}

	meanCost := 0.0
	if completedAuctions > 0 {
		meanCost = totalWinningCost / float64(completedAuctions)
	}

	winningPriceMin := 0.0
	winningPriceMax := 0.0
	winningPriceMedian := 0.0
	winningPriceStd := 0.0
	if len(winningPrices) > 0 {
		sort.Float64s(winningPrices)
		winningPriceMin = winningPrices[0]
		winningPriceMax = winningPrices[len(winningPrices)-1]
		mid := len(winningPrices) / 2
		if len(winningPrices)%2 == 1 {
			winningPriceMedian = winningPrices[mid]
		} else {
			winningPriceMedian = (winningPrices[mid-1] + winningPrices[mid]) / 2.0
		}
		var sumSq float64
		for _, v := range winningPrices {
			d := v - meanCost
			sumSq += d * d
		}
		winningPriceStd = math.Sqrt(sumSq / float64(len(winningPrices)))
	}

	winningPriceCV := 0.0
	if meanCost > 0 && winningPriceStd > 0 {
		winningPriceCV = winningPriceStd / meanCost
	}

	meanDistinctBiddersPerAuction := 0.0
	if auctionsTotal > 0 {
		meanDistinctBiddersPerAuction = float64(sumDistinctBiddersPerAuction) / float64(auctionsTotal)
	}

	meanAuctionsPerBidder := 0.0
	if len(auctionsPerBidder) > 0 {
		sum := 0.0
		for _, v := range auctionsPerBidder {
			sum += float64(v)
		}
		meanAuctionsPerBidder = sum / float64(len(auctionsPerBidder))
	}

	meanWinsPerWinner := 0.0
	if len(winsPerBidder) > 0 {
		sum := 0.0
		for _, v := range winsPerBidder {
			sum += float64(v)
		}
		meanWinsPerWinner = sum / float64(len(winsPerBidder))
	}

	shareOfBiddersWithWins := 0.0
	if len(bidderSet) > 0 {
		shareOfBiddersWithWins = float64(len(winnerRevenue)) / float64(len(bidderSet))
	}

	shareSingleBid := 0.0
	shareMultiBid := 0.0
	if auctionsWithAnyBids > 0 {
		shareSingleBid = float64(auctionsSingleBid) / float64(auctionsWithAnyBids)
		shareMultiBid = float64(auctionsMultiBid) / float64(auctionsWithAnyBids)
	}

	meanBestSecondGap := 0.0
	meanBestSecondRatio := 0.0
	if countAuctionsWithSecond > 0 {
		meanBestSecondGap = sumBestSecondGap / float64(countAuctionsWithSecond)
		meanBestSecondRatio = sumBestSecondRatio / float64(countAuctionsWithSecond)
	}

	revenueGini := giniFromMap(winnerRevenue)
	revenueHHI := revenueHHIFromMap(winnerRevenue)
	top1, top3, top5 := topSharesFromMap(winnerRevenue)

	metrics := RunMetrics{
		AuctionsTotal:       auctionsTotal,
		BidsTotal:           bidsTotal,
		AuctionsWithAnyBids: auctionsWithAnyBids,

		CompletedAuctions:    completedAuctions,
		CompletionRate:       completionRate,
		AuctionsWithBidsRate: auctionsWithBidsRate,

		TotalCost:          totalWinningCost,
		MeanCost:           meanCost,
		WinningPriceMin:    winningPriceMin,
		WinningPriceMax:    winningPriceMax,
		WinningPriceMedian: winningPriceMedian,
		WinningPriceStd:    winningPriceStd,
		WinningPriceCV:     winningPriceCV,
		WinningPrices:      winningPrices,

		MeanBidsPerAuction:          meanBidsPerAuction,
		MeanBidsPerCompletedAuction: meanBidsPerCompleted,
		AuctionsSingleBid:           auctionsSingleBid,
		AuctionsMultiBid:            auctionsMultiBid,
		ShareSingleBid:              shareSingleBid,
		ShareMultiBid:               shareMultiBid,
		MeanBestSecondGap:           meanBestSecondGap,
		MeanBestSecondRatio:         meanBestSecondRatio,
		BidsPerAuction:              bidsPerAuction,

		DistinctBidders:               len(bidderSet),
		DistinctWinningBidders:        len(winnerRevenue),
		UniqueBidderAuctionPairs:      uniqueBidderAuctionPairs,
		MeanDistinctBiddersPerAuction: meanDistinctBiddersPerAuction,
		MeanAuctionsPerBidder:         meanAuctionsPerBidder,
		MeanWinsPerWinner:             meanWinsPerWinner,
		ShareOfBiddersWithWins:        shareOfBiddersWithWins,

		RevenueGini: revenueGini,
		RevenueHHI:  revenueHHI,
		Top1Share:   top1,
		Top3Share:   top3,
		Top5Share:   top5,

		AuctionMicro: auctionMicro,
		BidMicro:     bidMicro,
		RawAuctions:  auctions,
		RawBids:      bids,

		GeneratedAtUTC: time.Now().UTC().Format(time.RFC3339),
		QueriedHeight:  height,
	}

	if err := os.MkdirAll(*flagOutDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "outdir: %v\n", err)
		os.Exit(1)
	}

	metricsPath := filepath.Join(*flagOutDir, "trial_card.json")
	if err := writeJSON(metricsPath, metrics); err != nil {
		fmt.Fprintf(os.Stderr, "write trial_card.json: %v\n", err)
		os.Exit(1)
	}

	svgPath := filepath.Join(*flagOutDir, "trial_card.svg")
	if err := writeMetricsSVG(svgPath, metrics, *flagWidth, *flagHeightPx, *flagTitle); err != nil {
		fmt.Fprintf(os.Stderr, "write trial_card.svg: %v\n", err)
		os.Exit(1)
	}

	var pdfPath string
	if !*flagNoPDF {
		pdfPath = filepath.Join(*flagOutDir, "trial_card.pdf")
		if err := svgToPDF(svgPath, pdfPath); err != nil {
			fmt.Fprintf(os.Stderr, "rsvg-convert failed: %v (install librsvg2-bin)\n", err)
			os.Exit(1)
		}
	}

	if *flagOutput == "text" {
		fmt.Printf("Height: %d\n", metrics.QueriedHeight)
		fmt.Printf("Auctions total: %d\n", metrics.AuctionsTotal)
		fmt.Printf("Auctions with bids: %d (%.1f%%)\n",
			metrics.AuctionsWithAnyBids, 100*metrics.AuctionsWithBidsRate)
		fmt.Printf("Completed (with winning bid): %d (%.1f%%)\n",
			metrics.CompletedAuctions, 100*metrics.CompletionRate)

		fmt.Printf("Bids total: %d\n", metrics.BidsTotal)
		fmt.Printf("Mean bids per auction: %.2f\n", metrics.MeanBidsPerAuction)
		fmt.Printf("Mean bids per completed auction: %.2f\n", metrics.MeanBidsPerCompletedAuction)
		fmt.Printf("Single-bid auctions: %d (%.1f%% of auctions with bids)\n",
			metrics.AuctionsSingleBid, 100*metrics.ShareSingleBid)
		fmt.Printf("Multi-bid auctions: %d (%.1f%% of auctions with bids)\n",
			metrics.AuctionsMultiBid, 100*metrics.ShareMultiBid)
		fmt.Printf("Mean best–second gap: %.4f\n", metrics.MeanBestSecondGap)
		fmt.Printf("Mean best–second ratio: %.3f\n", metrics.MeanBestSecondRatio)

		fmt.Printf("Total outsourcing cost: %.4f\n", metrics.TotalCost)
		fmt.Printf("Mean cost per completed task: %.4f\n", metrics.MeanCost)
		fmt.Printf("Winning price min/median/max: %.4f / %.4f / %.4f\n",
			metrics.WinningPriceMin, metrics.WinningPriceMedian, metrics.WinningPriceMax)
		fmt.Printf("Winning price std dev: %.4f\n", metrics.WinningPriceStd)
		fmt.Printf("Winning price CV: %.4f\n", metrics.WinningPriceCV)

		fmt.Printf("Distinct bidders: %d\n", metrics.DistinctBidders)
		fmt.Printf("Distinct winning bidders: %d\n", metrics.DistinctWinningBidders)
		fmt.Printf("Bidders with at least one win: %.1f%%\n", 100*metrics.ShareOfBiddersWithWins)
		fmt.Printf("Unique bidder–auction pairs: %d\n", metrics.UniqueBidderAuctionPairs)
		fmt.Printf("Mean distinct bidders per auction: %.2f\n", metrics.MeanDistinctBiddersPerAuction)
		fmt.Printf("Mean auctions per bidder: %.2f\n", metrics.MeanAuctionsPerBidder)
		fmt.Printf("Mean wins per winning bidder: %.2f\n", metrics.MeanWinsPerWinner)

		fmt.Printf("Revenue Gini: %.4f\n", metrics.RevenueGini)
		fmt.Printf("Revenue HHI: %.4f\n", metrics.RevenueHHI)
		fmt.Printf("Top-1 revenue share: %.3f\n", metrics.Top1Share)
		fmt.Printf("Top-3 revenue share: %.3f\n", metrics.Top3Share)
		fmt.Printf("Top-5 revenue share: %.3f\n", metrics.Top5Share)

		fmt.Printf("Trial card JSON (single run): %s\n", metricsPath)
		fmt.Printf("Trial card SVG:               %s\n", svgPath)
		if !*flagNoPDF {
			fmt.Printf("Trial card PDF:               %s\n", pdfPath)
		}
	} else {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(metrics)
	}
}

// ---------- Compare mode: load metrics + trial pair card ----------

func loadMetrics(path string) (*RunMetrics, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var m RunMetrics
	dec := json.NewDecoder(f)
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

func writeTrialCardSVG(path string, base, intv *RunMetrics, width, height int, label string) error {
	if width < 600 || height < 260 {
		return fmt.Errorf("figure size too small")
	}
	w := float64(width)
	h := float64(height)

	paddingTop := 28.0
	paddingBottom := 40.0
	paddingLeft := 120.0
	paddingRight := 24.0

	cardW := w - paddingLeft - paddingRight
	if cardW <= 0 {
		return fmt.Errorf("invalid width")
	}

	barsFrac := 0.55
	barsW := cardW * barsFrac
	panelW := cardW - barsW - 20.0
	if panelW < 220 {
		panelW = 220
		barsW = cardW - panelW - 20.0
	}

	barsLeft := paddingLeft
	barsRight := barsLeft + barsW
	panelX := barsRight + 20.0

	plotTop := paddingTop + 8.0
	plotBottom := h - paddingBottom
	plotH := plotBottom - plotTop
	if plotH <= 0 {
		return fmt.Errorf("invalid height")
	}

	type metricGroup struct {
		Label  string
		Base   float64
		Interv float64
		Kind   string // "pct" | "cost" | "gini"
	}

	groups := []metricGroup{
		{"Completion", base.CompletionRate, intv.CompletionRate, "pct"},
		{"Mean cost/task", base.MeanCost, intv.MeanCost, "cost"},
		{"Revenue Gini", base.RevenueGini, intv.RevenueGini, "gini"},
	}

	groupCount := len(groups)
	rowH := plotH / float64(groupCount)

	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sb.WriteString(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d">`+"\n", width, height))

	// Legend
	legendX := barsLeft
	legendY := paddingTop
	sb.WriteString(fmt.Sprintf(
		`<rect x="%f" y="%f" width="180" height="22" fill="#ffffff" fill-opacity="0.8" stroke="#dddddd" stroke-width="0.6" rx="6"/>`+"\n",
		legendX-4, legendY-16,
	))
	sb.WriteString(fmt.Sprintf(
		`<rect x="%f" y="%f" width="10" height="10" fill="#1f77b4"/>`+"\n",
		legendX, legendY-9,
	))
	sb.WriteString(fmt.Sprintf(
		`<text x="%f" y="%f" font-family="sans-serif" font-size="10">Baseline</text>`+"\n",
		legendX+16, legendY,
	))
	sb.WriteString(fmt.Sprintf(
		`<rect x="%f" y="%f" width="10" height="10" fill="#ff7f0e"/>`+"\n",
		legendX+80, legendY-9,
	))
	sb.WriteString(fmt.Sprintf(
		`<text x="%f" y="%f" font-family="sans-serif" font-size="10">Intervention</text>`+"\n",
		legendX+96, legendY,
	))

	// Bars
	for i, g := range groups {
		cy := plotTop + rowH*(float64(i)+0.5)

		trackY := cy - rowH*0.4
		trackH := rowH * 0.8
		sb.WriteString(fmt.Sprintf(
			`<rect x="%f" y="%f" width="%f" height="%f" fill="#f0f0f5" fill-opacity="1.0" rx="4"/>`+"\n",
			barsLeft, trackY, barsW, trackH,
		))

		maxVal := math.Max(g.Base, g.Interv)
		if maxVal <= 0 {
			maxVal = 1
		}
		scale := func(v float64) float64 {
			if v < 0 {
				v = 0
			}
			return barsLeft + (v/maxVal)*barsW
		}

		barH := rowH * 0.26

		baseY := cy - barH - 2
		baseX2 := scale(g.Base)
		sb.WriteString(fmt.Sprintf(
			`<rect x="%f" y="%f" width="%f" height="%f" fill="#1f77b4" fill-opacity="0.9" rx="3"/>`+"\n",
			barsLeft, baseY, baseX2-barsLeft, barH,
		))

		intvY := cy + 2
		intvX2 := scale(g.Interv)
		sb.WriteString(fmt.Sprintf(
			`<rect x="%f" y="%f" width="%f" height="%f" fill="#ff7f0e" fill-opacity="0.9" rx="3"/>`+"\n",
			barsLeft, intvY, intvX2-barsLeft, barH,
		))

		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-family="sans-serif" font-size="11" text-anchor="end">%s</text>`+"\n",
			barsLeft-10, cy+4, escapeXML(g.Label),
		))

		var baseStr, intvStr string
		switch g.Kind {
		case "pct":
			baseStr = fmt.Sprintf("%.1f%%", g.Base*100)
			intvStr = fmt.Sprintf("%.1f%%", g.Interv*100)
		case "cost":
			baseStr = fmt.Sprintf("%.4f", g.Base)
			intvStr = fmt.Sprintf("%.4f", g.Interv)
		default:
			baseStr = fmt.Sprintf("%.3f", g.Base)
			intvStr = fmt.Sprintf("%.3f", g.Interv)
		}

		textXBase := baseX2 + 6
		if textXBase > barsRight-5 {
			textXBase = barsRight - 5
		}
		textXIntv := intvX2 + 6
		if textXIntv > barsRight-5 {
			textXIntv = barsRight - 5
		}

		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-family="monospace" font-size="10" text-anchor="start">%s</text>`+"\n",
			textXBase, baseY+barH-2, escapeXML(baseStr),
		))
		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-family="monospace" font-size="10" text-anchor="start">%s</text>`+"\n",
			textXIntv, intvY+barH-2, escapeXML(intvStr),
		))
	}

	// Stats panel
	panelY := paddingTop
	panelH := h - paddingTop - paddingBottom
	if panelH <= 0 {
		panelH = h - 2*paddingTop
	}
	sb.WriteString(fmt.Sprintf(
		`<rect x="%f" y="%f" width="%f" height="%f" fill="#f9f9ff" fill-opacity="0.97" stroke="#cccccc" stroke-width="0.8" rx="8"/>`+"\n",
		panelX, panelY, panelW, panelH,
	))

	tx := panelX + 14
	ty := panelY + 20
	lineH := 16.0

	type statLine struct {
		Label string
		Val   string
	}

	dC := intv.CompletionRate - base.CompletionRate
	dCStr := fmt.Sprintf("%+.1f pp", dC*100)

	dCost := intv.MeanCost - base.MeanCost
	dCostStr := fmt.Sprintf("%+.4f", dCost)

	dGini := intv.RevenueGini - base.RevenueGini
	dGiniStr := fmt.Sprintf("%+.3f", dGini)

	dHHI := intv.RevenueHHI - base.RevenueHHI
	dHHIStr := fmt.Sprintf("%+.4f", dHHI)

	dMulti := intv.ShareMultiBid - base.ShareMultiBid
	dMultiStr := fmt.Sprintf("%+.1f pp", dMulti*100)

	dWinners := intv.ShareOfBiddersWithWins - base.ShareOfBiddersWithWins
	dWinnersStr := fmt.Sprintf("%+.1f pp", dWinners*100)

	dTop3 := intv.Top3Share - base.Top3Share
	dTop3Str := fmt.Sprintf("%+.1f pp", dTop3*100)

	panelTitle := "Trial comparison"
	if label != "" {
		panelTitle = label
	}
	sb.WriteString(fmt.Sprintf(
		`<text x="%f" y="%f" font-family="sans-serif" font-size="12" font-weight="bold">%s</text>`+"\n",
		tx, ty, escapeXML(panelTitle),
	))
	ty += lineH + 2

	sections := []struct {
		Title string
		Items []statLine
	}{
		{
			Title: "Headlines",
			Items: []statLine{
				{"Completion",
					fmt.Sprintf("B: %.1f%%  I: %.1f%%  Δ %s",
						base.CompletionRate*100, intv.CompletionRate*100, dCStr)},
				{"Mean cost/task",
					fmt.Sprintf("B: %.4f  I: %.4f  Δ %s",
						base.MeanCost, intv.MeanCost, dCostStr)},
				{"Revenue Gini",
					fmt.Sprintf("B: %.3f  I: %.3f  Δ %s",
						base.RevenueGini, intv.RevenueGini, dGiniStr)},
				{"Revenue HHI",
					fmt.Sprintf("B: %.4f  I: %.4f  Δ %s",
						base.RevenueHHI, intv.RevenueHHI, dHHIStr)},
			},
		},
		{
			Title: "Market structure",
			Items: []statLine{
				{"Multi-bid auctions (share)",
					fmt.Sprintf("B: %.1f%%  I: %.1f%%  Δ %s",
						base.ShareMultiBid*100, intv.ShareMultiBid*100, dMultiStr)},
				{"Bidders ever winning",
					fmt.Sprintf("B: %.1f%%  I: %.1f%%  Δ %s",
						base.ShareOfBiddersWithWins*100, intv.ShareOfBiddersWithWins*100, dWinnersStr)},
				{"Top-3 revenue share",
					fmt.Sprintf("B: %.1f%%  I: %.1f%%  Δ %s",
						base.Top3Share*100, intv.Top3Share*100, dTop3Str)},
			},
		},
	}

	for si, sec := range sections {
		if si > 0 {
			ty += 4
		}
		sb.WriteString(fmt.Sprintf(
			`<text x="%f" y="%f" font-family="sans-serif" font-size="11" font-weight="bold">%s</text>`+"\n",
			tx, ty, escapeXML(sec.Title),
		))
		ty += lineH

		for _, s := range sec.Items {
			sb.WriteString(fmt.Sprintf(
				`<text x="%f" y="%f" font-family="sans-serif" font-size="10">%s:</text>`+"\n",
				tx, ty, escapeXML(s.Label),
			))
			sb.WriteString(fmt.Sprintf(
				`<text x="%f" y="%f" font-family="monospace" font-size="10" text-anchor="start">%s</text>`+"\n",
				tx+130, ty, escapeXML(s.Val),
			))
			ty += lineH
		}
	}

	ty += 4
	metaStr := fmt.Sprintf("Heights — baseline: %d, intervention: %d", base.QueriedHeight, intv.QueriedHeight)
	sb.WriteString(fmt.Sprintf(
		`<text x="%f" y="%f" font-family="sans-serif" font-size="9" fill="#666666">%s</text>`+"\n",
		tx, ty, escapeXML(metaStr),
	))

	sb.WriteString("</svg>\n")
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}

func runCompare() {
	if *flagBaseline == "" || *flagIntervention == "" {
		fmt.Fprintln(os.Stderr, "--compare requires --baseline and --intervention (paths to trial_card.json)")
		os.Exit(2)
	}

	base, err1 := loadMetrics(*flagBaseline)
	if err1 != nil {
		fmt.Fprintf(os.Stderr, "baseline load error: %v\n", err1)
		os.Exit(1)
	}
	intv, err2 := loadMetrics(*flagIntervention)
	if err2 != nil {
		fmt.Fprintf(os.Stderr, "intervention load error: %v\n", err2)
		os.Exit(1)
	}

	if err := os.MkdirAll(*flagOutDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "outdir: %v\n", err)
		os.Exit(1)
	}

	card := TrialCard{
		Label: *flagLabel,

		BaselineHeight:     base.QueriedHeight,
		InterventionHeight: intv.QueriedHeight,
		BaselineGenerated:  base.GeneratedAtUTC,
		IntervGenerated:    intv.GeneratedAtUTC,

		CompletionBaseline:     base.CompletionRate,
		CompletionIntervention: intv.CompletionRate,
		CompletionDelta:        intv.CompletionRate - base.CompletionRate,

		MeanCostBaseline:     base.MeanCost,
		MeanCostIntervention: intv.MeanCost,
		MeanCostDelta:        intv.MeanCost - base.MeanCost,

		GiniBaseline:     base.RevenueGini,
		GiniIntervention: intv.RevenueGini,
		GiniDelta:        intv.RevenueGini - base.RevenueGini,

		HHIBaseline:     base.RevenueHHI,
		HHIIntervention: intv.RevenueHHI,
		HHIDelta:        intv.RevenueHHI - base.RevenueHHI,

		ShareMultiBidBaseline:     base.ShareMultiBid,
		ShareMultiBidIntervention: intv.ShareMultiBid,
		ShareMultiBidDelta:        intv.ShareMultiBid - base.ShareMultiBid,

		ShareWinnersBaseline:     base.ShareOfBiddersWithWins,
		ShareWinnersIntervention: intv.ShareOfBiddersWithWins,
		ShareWinnersDelta:        intv.ShareOfBiddersWithWins - base.ShareOfBiddersWithWins,

		Top3ShareBaseline:     base.Top3Share,
		Top3ShareIntervention: intv.Top3Share,
		Top3ShareDelta:        intv.Top3Share - base.Top3Share,

		GeneratedAtUTC: time.Now().UTC().Format(time.RFC3339),
	}

	jsonPath := filepath.Join(*flagOutDir, "trial_pair.json")
	if err := writeJSON(jsonPath, card); err != nil {
		fmt.Fprintf(os.Stderr, "write trial_pair.json: %v\n", err)
		os.Exit(1)
	}

	svgPath := filepath.Join(*flagOutDir, "trial_pair.svg")
	if err := writeTrialCardSVG(svgPath, base, intv, *flagWidth, *flagHeightPx, *flagLabel); err != nil {
		fmt.Fprintf(os.Stderr, "write trial_pair.svg: %v\n", err)
		os.Exit(1)
	}

	var pdfPath string
	if !*flagNoPDF {
		pdfPath = filepath.Join(*flagOutDir, "trial_pair.pdf")
		if err := svgToPDF(svgPath, pdfPath); err != nil {
			fmt.Fprintf(os.Stderr, "rsvg-convert failed: %v (install librsvg2-bin)\n", err)
			os.Exit(1)
		}
	}

	if *flagOutput == "text" {
		fmt.Printf("Trial pair generated.\n")
		fmt.Printf("  Baseline trial_card:      %s\n", *flagBaseline)
		fmt.Printf("  Intervention trial_card:  %s\n", *flagIntervention)
		fmt.Printf("  Trial pair JSON:          %s\n", jsonPath)
		fmt.Printf("  Trial pair SVG:           %s\n", svgPath)
		if !*flagNoPDF {
			fmt.Printf("  Trial pair PDF:           %s\n", pdfPath)
		}
	} else {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(card)
	}
}

// ---------- Main ----------

func main() {
	flag.Parse()

	if *flagCompare {
		runCompare()
	} else {
		runCompute()
	}
}
