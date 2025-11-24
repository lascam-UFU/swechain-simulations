// simA_results.go
//
// Simulation A — Comparative advantage via agent specialization.
// Four-panel bar-plot figure comparing no specialization (baseline)
// vs specialization-enabled configuration (intervention) on coverage,
// winner diversity, market participation, and realized outsourcing cost.
// SVG is converted to PDF via rsvg-convert.
//
// Usage:
//
//   go build -o bin/simA_results ./simA/src/simA_results.go
//
//   ./bin/simA_results \
//     -artifact-dir ./simA/artifact \
//     -out-pdf      ./simA/artifact/compare/simA_results.pdf
//
// Requirements:
//   - simA/artifact/baseline/trial_card.json
//   - simA/artifact/intervention/trial_card.json
//   - rsvg-convert on PATH (e.g., from librsvg2-bin)

package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
)

// BidMicro is one bid from trial_card.json.
type BidMicro struct {
	AuctionID string  `json:"auction_id"`
	Bidder    string  `json:"bidder"`
	Price     float64 `json:"price"`
	IsWinning bool    `json:"is_winning"`
}

// AuctionMicro is one auction record from trial_card.json.
type AuctionMicro struct {
	AuctionID        string  `json:"auction_id"`
	HasBids          bool    `json:"has_bids"`
	HasWinner        bool    `json:"has_winner"`
	CompletedAuction bool    `json:"completed_auction"`
	WinningPrice     float64 `json:"winning_price"`
}

// TrialCard is the subset of trial_card.json fields we need.
// This is the same trial_card schema as Simulation B/C, shared
// across simulations via trial_card.go.
type TrialCard struct {
	// Counts and rates.
	AuctionsTotal       int `json:"auctions_total"`
	BidsTotal           int `json:"bids_total"`
	AuctionsWithAnyBids int `json:"auctions_with_any_bids"`
	CompletedAuctions   int `json:"completed_auctions"`

	CompletionRate       float64 `json:"completion_rate"`
	AuctionsWithBidsRate float64 `json:"auctions_with_bids_rate"`

	// Prices and costs.
	TotalOutsourcingCost     float64 `json:"total_outsourcing_cost"`
	MeanCostPerCompletedTask float64 `json:"mean_cost_per_completed_task"`
	WinningPriceMin          float64 `json:"winning_price_min"`
	WinningPriceMax          float64 `json:"winning_price_max"`
	WinningPriceMedian       float64 `json:"winning_price_median"`
	WinningPriceStd          float64 `json:"winning_price_std"`
	WinningPriceCV           float64 `json:"winning_price_cv"`

	// Competition and price gap.
	MeanBidsPerAuction      float64 `json:"mean_bids_per_auction"`
	MeanBidsPerCompleted    float64 `json:"mean_bids_per_completed_auction"`
	AuctionsSingleBid       int     `json:"auctions_single_bid"`
	AuctionsMultiBid        int     `json:"auctions_multi_bid"`
	ShareSingleBid          float64 `json:"share_single_bid"`
	ShareMultiBid           float64 `json:"share_multi_bid"`
	MeanBestSecondGap       float64 `json:"mean_best_second_gap"`
	MeanBestSecondRatio     float64 `json:"mean_best_second_ratio"`
	MeanDistinctBiddersAuct float64 `json:"mean_distinct_bidders_per_auction"`

	// Participation / revenue concentration.
	DistinctBidders              int     `json:"distinct_bidders"`
	DistinctWinningBidders       int     `json:"distinct_winning_bidders"`
	UniqueBidderAuctionPairs     int     `json:"unique_bidder_auction_pairs"`
	MeanAuctionsBidPerBidder     float64 `json:"mean_auctions_bid_per_bidder"`
	MeanAuctionsWonPerWinningBid float64 `json:"mean_auctions_won_per_winning_bidder"`
	ShareOfBiddersWithWins       float64 `json:"share_of_bidders_with_wins"`
	RevenueGini                  float64 `json:"revenue_gini"`
	RevenueHHI                   float64 `json:"revenue_hhi"`
	Top1RevenueShare             float64 `json:"top1_revenue_share"`
	Top3RevenueShare             float64 `json:"top3_revenue_share"`
	Top5RevenueShare             float64 `json:"top5_revenue_share"`

	// Micro bids and auctions (not used directly in the SimA figure,
	// but retained for completeness and potential extensions).
	BidMicro     []BidMicro     `json:"bid_micro"`
	AuctionMicro []AuctionMicro `json:"auction_micro"`

	GeneratedAtUTC string `json:"generated_at_utc"`
	QueriedHeight  int64  `json:"queried_height"`
}

func main() {
	var (
		artifactDir string
		outPDF      string
	)

	flag.StringVar(&artifactDir, "artifact-dir", "./simA/artifact", "Simulation A artifact directory")
	flag.StringVar(&outPDF, "out-pdf", "./simA/artifact/compare/simA_results.pdf", "output PDF path")
	flag.Parse()

	baselinePath := filepath.Join(artifactDir, "baseline", "trial_card.json")
	interventionPath := filepath.Join(artifactDir, "intervention", "trial_card.json")

	log.Printf("Simulation A results: baseline=%s intervention=%s out-pdf=%s",
		baselinePath, interventionPath, outPDF)

	base, err := loadTrialCard(baselinePath)
	if err != nil {
		log.Fatalf("load baseline trial_card: %v", err)
	}
	intv, err := loadTrialCard(interventionPath)
	if err != nil {
		log.Fatalf("load intervention trial_card: %v", err)
	}

	svgPath := svgPathForPDF(outPDF)

	// Ensure output directories exist.
	if err := os.MkdirAll(filepath.Dir(svgPath), 0o755); err != nil {
		log.Fatalf("create SVG output dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPDF), 0o755); err != nil {
		log.Fatalf("create PDF output dir: %v", err)
	}

	if err := buildSVG(base, intv, svgPath); err != nil {
		log.Fatalf("build SVG: %v", err)
	}

	if err := convertSVGToPDF(svgPath, outPDF); err != nil {
		log.Fatalf("convert to PDF: %v", err)
	}

	log.Printf("wrote %s (via rsvg-convert from %s)", outPDF, svgPath)
}

// svgPathForPDF replaces the extension of a PDF path with .svg.
func svgPathForPDF(pdfPath string) string {
	ext := filepath.Ext(pdfPath)
	if ext == "" {
		return pdfPath + ".svg"
	}
	return pdfPath[:len(pdfPath)-len(ext)] + ".svg"
}

// loadTrialCard reads and unmarshals trial_card.json.
func loadTrialCard(path string) (TrialCard, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return TrialCard{}, fmt.Errorf("read %s: %w", path, err)
	}
	var tc TrialCard
	if err := json.Unmarshal(data, &tc); err != nil {
		return TrialCard{}, fmt.Errorf("unmarshal %s: %w", path, err)
	}
	return tc, nil
}

// buildSVG builds a Simulation-A-specific 2x2 dashboard:
// coverage, winner diversity, market participation, and
// realized cost, comparing no specialization vs specialization-enabled.
func buildSVG(baseline, intervention TrialCard, outPath string) error {
	const (
		svgWidth  = 1100.0
		svgHeight = 720.0

		marginLeft   = 80.0
		marginRight  = 80.0
		marginTop    = 90.0  // top of the panel grid
		marginBottom = 140.0 // space reserved for summary box
		hGap         = 40.0  // horizontal gap between panels
		vGap         = 40.0  // vertical gap between panels
	)

	// Colors: keep the SimB/SimC-style blue/orange mapping.
	baseColor := "#1f77b4" // no specialization (baseline)
	intColor := "#ff7f0e"  // specialization-enabled (intervention)

	// Panel layout (2 columns x 2 rows).
	availableW := svgWidth - marginLeft - marginRight - hGap
	availableH := svgHeight - marginTop - marginBottom - vGap
	if availableW <= 0 || availableH <= 0 {
		return fmt.Errorf("SVG too small for panels")
	}
	panelW := availableW / 2.0
	panelH := availableH / 2.0

	panel1X := marginLeft
	panel2X := marginLeft + panelW + hGap
	panel1Y := marginTop
	panel2Y := marginTop + panelH + vGap

	var buf bytes.Buffer

	// SVG header and style.
	fmt.Fprintf(&buf, `<?xml version="1.0" encoding="UTF-8" standalone="no"?>
<svg xmlns="http://www.w3.org/2000/svg" width="%0.0f" height="%0.0f" viewBox="0 0 %0.0f %0.0f">
  <style>
    text {
      font-family: "DejaVu Sans", "Helvetica", "Arial", sans-serif;
      font-size: 12px;
      fill: #222222;
    }
    .axis {
      stroke: #333333;
      stroke-width: 1;
    }
    .grid {
      stroke: #dddddd;
      stroke-width: 0.5;
    }
    .legend-label {
      font-size: 11px;
    }
    .summary {
      font-size: 11px;
    }
    .title {
      font-size: 16px;
      font-weight: bold;
    }
    .subtitle {
      font-size: 12px;
      fill: #555555;
    }
  </style>
`, svgWidth, svgHeight, svgWidth, svgHeight)

	// Background.
	fmt.Fprintf(&buf, `  <rect x="0" y="0" width="%0.0f" height="%0.0f" fill="white"/>`+"\n", svgWidth, svgHeight)

	// Global title + subtitle with explicit SimA story.
	titleX := svgWidth / 2.0
	titleY := 40.0
	fmt.Fprintf(&buf, `  <text class="title" x="%0.1f" y="%0.1f" text-anchor="middle">Simulation A — No specialization vs specialization-enabled</text>
`, titleX, titleY)
	fmt.Fprintf(&buf, `  <text class="subtitle" x="%0.1f" y="%0.1f" text-anchor="middle">Effect of agent specialization on coverage, winner diversity, market participation, and realized outsourcing cost</text>
`, titleX, titleY+18.0)

	// -------- 2x2 SimA-specific panels --------

	// Panel 1 (top-left): auction coverage (completion rate).
	drawMetricPanel(
		&buf,
		panel1X, panel1Y, panelW, panelH,
		"Auction coverage: completed auctions",
		baseline.CompletionRate,
		intervention.CompletionRate,
		true, // percent
		baseColor,
		intColor,
	)

	// Panel 2 (top-right): winner diversity — share of bidders with wins.
	drawMetricPanel(
		&buf,
		panel2X, panel1Y, panelW, panelH,
		"Winner diversity: share of bidders with wins",
		baseline.ShareOfBiddersWithWins,
		intervention.ShareOfBiddersWithWins,
		true, // percent
		baseColor,
		intColor,
	)

	// Panel 3 (bottom-left): market participation — mean distinct bidders per auction.
	drawMetricPanel(
		&buf,
		panel1X, panel2Y, panelW, panelH,
		"Market participation: mean distinct bidders per auction",
		baseline.MeanDistinctBiddersAuct,
		intervention.MeanDistinctBiddersAuct,
		false, // raw count
		baseColor,
		intColor,
	)

	// Panel 4 (bottom-right): realized cost — mean cost per completed task.
	drawMetricPanel(
		&buf,
		panel2X, panel2Y, panelW, panelH,
		"Realized cost: mean cost per completed task (token per task)",
		baseline.MeanCostPerCompletedTask,
		intervention.MeanCostPerCompletedTask,
		false, // token units
		baseColor,
		intColor,
	)

	// -------- Bottom summary box: Trial Summary and Interpretation --------

	summaryLines := summaryBoxLines(baseline, intervention)
	if len(summaryLines) > 0 {
		summaryX := marginLeft
		summaryWidth := svgWidth - marginLeft - marginRight
		summaryYTop := svgHeight - marginBottom + 10.0
		lineDy := 16.0

		// header + legend row + summary lines
		totalLines := 1 + 1 + len(summaryLines)
		boxHeight := 28.0 + float64(totalLines)*lineDy + 10.0
		boxY := summaryYTop

		// Box background.
		fmt.Fprintf(&buf, `  <rect x="%0.1f" y="%0.1f" width="%0.1f" height="%0.1f" rx="7" ry="7" fill="#f5f5f7" stroke="#cccccc" stroke-width="1"/>`+"\n",
			summaryX, boxY, summaryWidth, boxHeight)

		// Header text.
		headerY := boxY + 26.0
		fmt.Fprintf(&buf, `  <text class="summary" x="%0.1f" y="%0.1f" text-anchor="start" font-weight="bold">Trial Summary and Interpretation</text>`+"\n",
			summaryX+20.0, headerY)

		// Legend row inside the box: color swatches + labels.
		legendY := headerY + lineDy
		legendX := summaryX + 24.0

		// No specialization swatch (baseline).
		fmt.Fprintf(&buf, `  <rect x="%0.2f" y="%0.2f" width="14" height="10" fill="%s" stroke="#111111" stroke-width="0.5"/>`+"\n",
			legendX, legendY-8.0, baseColor)
		fmt.Fprintf(&buf, `  <text class="summary" x="%0.2f" y="%0.2f" text-anchor="start">No specialization (baseline condition)</text>`+"\n",
			legendX+22.0, legendY)

		// Specialization-enabled swatch (intervention).
		specLegendX := legendX + 280.0
		fmt.Fprintf(&buf, `  <rect x="%0.2f" y="%0.2f" width="14" height="10" fill="%s" stroke="#111111" stroke-width="0.5"/>`+"\n",
			specLegendX, legendY-8.0, intColor)
		fmt.Fprintf(&buf, `  <text class="summary" x="%0.2f" y="%0.2f" text-anchor="start">Specialization-enabled (intervention condition)</text>`+"\n",
			specLegendX+22.0, legendY)

		// Summary lines stacked below the legend.
		summaryY := legendY + lineDy + 4.0
		for _, line := range summaryLines {
			if line == "" {
				summaryY += lineDy
				continue
			}
			fmt.Fprintf(&buf, `  <text class="summary" x="%0.1f" y="%0.1f" text-anchor="start">%s</text>`+"\n",
				summaryX+24.0, summaryY, escapeXML(line))
			summaryY += lineDy
		}
	}

	// Close SVG.
	fmt.Fprintf(&buf, "</svg>\n")

	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", outPath, err)
	}
	return nil
}

// drawMetricPanel renders a small no-specialization vs specialization-enabled
// bar chart inside a given panel rectangle.
func drawMetricPanel(
	buf *bytes.Buffer,
	x, y, w, h float64,
	title string,
	baseVal, intVal float64,
	isPercent bool,
	baseColor, intColor string,
) {
	// Panel background.
	fmt.Fprintf(buf, `  <rect x="%0.1f" y="%0.1f" width="%0.1f" height="%0.1f" fill="#f9f9fb" stroke="#e0e0e0" stroke-width="1"/>`+"\n",
		x, y, w, h)

	// Panel title.
	titleX := x + w/2.0
	titleY := y + 22.0
	fmt.Fprintf(buf, `  <text class="subtitle" x="%0.1f" y="%0.1f" text-anchor="middle">%s</text>`+"\n",
		titleX, titleY, escapeXML(title))

	// Inner chart margins.
	const (
		innerLeft   = 55.0
		innerRight  = 24.0
		innerTop    = 40.0
		innerBottom = 36.0
	)

	chartX0 := x + innerLeft
	chartY0 := y + innerTop
	chartW := w - innerLeft - innerRight
	chartH := h - innerTop - innerBottom
	if chartW <= 0 || chartH <= 0 {
		return
	}

	// Values (optionally scaled to percent).
	v0 := baseVal
	v1 := intVal
	if isPercent {
		v0 *= 100.0
		v1 *= 100.0
	}

	maxVal := math.Max(v0, v1)
	if maxVal <= 0 {
		maxVal = 1.0
	}
	maxVal *= 1.10 // headroom

	yAxisX := chartX0
	yAxisY0 := chartY0
	yAxisY1 := chartY0 + chartH

	// Y-axis.
	fmt.Fprintf(buf, `  <line class="axis" x1="%0.2f" y1="%0.2f" x2="%0.2f" y2="%0.2f"/>`+"\n",
		yAxisX, yAxisY0, yAxisX, yAxisY1)

	// X-axis.
	fmt.Fprintf(buf, `  <line class="axis" x1="%0.2f" y1="%0.2f" x2="%0.2f" y2="%0.2f"/>`+"\n",
		chartX0, yAxisY1, chartX0+chartW, yAxisY1)

	// Simple y-ticks at 0, mid, max.
	ticks := []float64{0, maxVal / 2.0, maxVal}
	for _, t := range ticks {
		yTick := yAxisY1 - (t/maxVal)*chartH

		// Grid line.
		fmt.Fprintf(buf, `  <line class="grid" x1="%0.2f" y1="%0.2f" x2="%0.2f" y2="%0.2f"/>`+"\n",
			chartX0, yTick, chartX0+chartW, yTick)

		// Tick label.
		label := fmt.Sprintf("%.1f", t)
		if isPercent {
			label = fmt.Sprintf("%.0f%%", t)
		}
		fmt.Fprintf(buf, `  <text x="%0.2f" y="%0.2f" text-anchor="end">%s</text>`+"\n",
			chartX0-6.0, yTick+4.0, escapeXML(label))
	}

	// Scaling function.
	scaleY := func(v float64) float64 {
		if v < 0 {
			v = 0
		}
		if v > maxVal {
			v = maxVal
		}
		return yAxisY1 - (v/maxVal)*chartH
	}

	// Bar positions.
	barW := chartW * 0.22
	baseX := chartX0 + chartW*0.30
	intX := chartX0 + chartW*0.70

	v0p := v0
	v1p := v1
	baseTop := scaleY(v0p)
	intTop := scaleY(v1p)

	// Baseline (no specialization) bar.
	fmt.Fprintf(buf, `  <rect x="%0.2f" y="%0.2f" width="%0.2f" height="%0.2f" fill="%s" fill-opacity="0.9"/>`+"\n",
		baseX-barW/2.0, baseTop, barW, yAxisY1-baseTop, baseColor)

	// Intervention (specialization-enabled) bar.
	fmt.Fprintf(buf, `  <rect x="%0.2f" y="%0.2f" width="%0.2f" height="%0.2f" fill="%s" fill-opacity="0.9"/>`+"\n",
		intX-barW/2.0, intTop, barW, yAxisY1-intTop, intColor)

	// Labels under bars.
	labelY := yAxisY1 + 16.0
	fmt.Fprintf(buf, `  <text x="%0.2f" y="%0.2f" text-anchor="middle">No specialization</text>`+"\n",
		baseX, labelY)
	fmt.Fprintf(buf, `  <text x="%0.2f" y="%0.2f" text-anchor="middle">Specialization-enabled</text>`+"\n",
		intX, labelY)

	// Numeric labels above bars.
	valFmt := "%.2f"
	if isPercent {
		valFmt = "%.1f%%"
	}
	baseLabel := fmt.Sprintf(valFmt, v0p)
	intLabel := fmt.Sprintf(valFmt, v1p)

	fmt.Fprintf(buf, `  <text x="%0.2f" y="%0.2f" text-anchor="middle">%s</text>`+"\n",
		baseX, baseTop-6.0, escapeXML(baseLabel))
	fmt.Fprintf(buf, `  <text x="%0.2f" y="%0.2f" text-anchor="middle">%s</text>`+"\n",
		intX, intTop-6.0, escapeXML(intLabel))
}

// summaryBoxLines builds short, Simulation-A-specific summary text.
func summaryBoxLines(b, i TrialCard) []string {
	lines := []string{}

	if b.AuctionsTotal == 0 && i.AuctionsTotal == 0 {
		return lines
	}

	// Core context, explicitly labeled as baseline/intervention trials.
	if b.AuctionsTotal > 0 {
		lines = append(lines,
			fmt.Sprintf("No specialization (baseline trial): %d auctions, %d completed, %d bidders with wins.",
				b.AuctionsTotal, b.CompletedAuctions, b.DistinctWinningBidders))
	}
	if i.AuctionsTotal > 0 {
		lines = append(lines,
			fmt.Sprintf("Specialization-enabled (intervention trial): %d auctions, %d completed, %d bidders with wins.",
				i.AuctionsTotal, i.CompletedAuctions, i.DistinctWinningBidders))
	}

	// Coverage.
	if b.AuctionsTotal > 0 || i.AuctionsTotal > 0 {
		lines = append(lines,
			fmt.Sprintf("Coverage (completion rate): %s \u2192 %s.",
				pct(b.CompletionRate), pct(i.CompletionRate)))
	}

	// Winner diversity.
	lines = append(lines,
		fmt.Sprintf("Winner diversity (share of bidders with wins): %s \u2192 %s.",
			pct(b.ShareOfBiddersWithWins), pct(i.ShareOfBiddersWithWins)))

	// Market participation.
	lines = append(lines,
		fmt.Sprintf("Market participation (mean distinct bidders per auction): %0.2f \u2192 %0.2f.",
			b.MeanDistinctBiddersAuct, i.MeanDistinctBiddersAuct))

	// Revenue concentration (still tracked, even if not visualized as a panel).
	lines = append(lines,
		fmt.Sprintf("Revenue concentration (Gini of revenue): %0.3f \u2192 %0.3f.",
			b.RevenueGini, i.RevenueGini))

	// If both Ginis are essentially zero, spell that out.
	if math.Abs(b.RevenueGini) < 1e-6 && math.Abs(i.RevenueGini) < 1e-6 {
		lines = append(lines,
			"In this trial, all winning agents earn essentially the same revenue; specialization does not change revenue concentration.")
	}

	// Realized cost.
	lines = append(lines,
		fmt.Sprintf("Realized cost (mean cost per completed task): %0.2f \u2192 %0.2f tokens.",
			b.MeanCostPerCompletedTask, i.MeanCostPerCompletedTask))

	// One-line interpretation for this specific trial.
	lines = append(lines, classifyRunStory(b, i))

	return lines
}

// classifyRunStory builds a single, cautious story line for this trial,
// with compact phrasing so it fits nicely in the summary.
func classifyRunStory(b, i TrialCard) string {
	deltaCoverage := i.CompletionRate - b.CompletionRate
	deltaDiversity := i.ShareOfBiddersWithWins - b.ShareOfBiddersWithWins
	deltaGini := i.RevenueGini - b.RevenueGini
	deltaCost := i.MeanCostPerCompletedTask - b.MeanCostPerCompletedTask

	coverageUp := deltaCoverage > 0.02
	coverageDown := deltaCoverage < -0.02
	diversityUp := deltaDiversity > 0.05
	diversityDown := deltaDiversity < -0.05
	giniDown := deltaGini < -0.02
	giniUp := deltaGini > 0.02
	costUp := deltaCost > 0.1
	costDown := deltaCost < -0.1

	switch {
	case coverageUp && diversityUp && giniDown && !costUp:
		return "In this trial, specialization enables more auctions to complete, spreads wins across more bidders, and slightly reduces revenue concentration without clearly raising realized cost."
	case coverageUp && diversityUp && giniDown && costUp:
		return "In this trial, specialization raises coverage and winner diversity and lowers revenue concentration, at the cost of somewhat higher realized outsourcing cost."
	case coverageUp && diversityUp && !giniUp && costDown:
		return "In this trial, specialization improves coverage and winner diversity and reduces realized cost without a clear increase in revenue concentration."
	case coverageUp && !diversityDown && !giniUp && !costUp:
		return "In this trial, specialization achieves higher or similar coverage at comparable cost and without a clear increase in revenue concentration."
	case coverageDown && costUp:
		return "In this trial, specialization clears fewer auctions at higher cost, with no clear gain in winner diversity."
	case !coverageUp && !coverageDown && !diversityUp && !diversityDown && !giniUp && !giniDown && !costUp && !costDown:
		return "In this trial, the no-specialization and specialization-enabled configurations behave similarly on coverage, winner diversity, revenue concentration, and mean cost."
	default:
		return "In this trial, the trade-off between coverage, winner diversity, revenue concentration, and cost under specialization is mixed rather than clearly one-sided."
	}
}

// pct formats x in [0,1] as a percentage with one decimal.
func pct(x float64) string {
	return fmt.Sprintf("%4.1f%%", 100*x)
}

// escapeXML escapes minimal characters for XML text nodes.
func escapeXML(s string) string {
	var buf bytes.Buffer
	for _, r := range s {
		switch r {
		case '&':
			buf.WriteString("&amp;")
		case '<':
			buf.WriteString("&lt;")
		case '>':
			buf.WriteString("&gt;")
		case '"':
			buf.WriteString("&quot;")
		case '\'':
			buf.WriteString("&apos;")
		default:
			buf.WriteRune(r)
		}
	}
	return buf.String()
}

// convertSVGToPDF calls rsvg-convert to turn an SVG into a PDF.
func convertSVGToPDF(svgPath, pdfPath string) error {
	cmd := exec.Command("rsvg-convert", "-f", "pdf", "-o", pdfPath, svgPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rsvg-convert failed: %w", err)
	}
	return nil
}
