// simC_results.go
//
// Simulation C — Principal-weighted selection via quality signals.
// Four-panel bar-plot figure comparing price-only selection (baseline)
// vs principal-weighted selection (intervention) on coverage, winner
// diversity, revenue concentration, and realized outsourcing cost.
// SVG is converted to PDF via rsvg-convert.
//
// Usage:
//
//   go build -o bin/simC_results ./simC/src/simC_results.go
//
//   ./bin/simC_results \
//     -artifact-dir ./simC/artifact \
//     -out-pdf      ./simC/artifact/compare/simC_results.pdf
//
// Requirements:
//   - simC/artifact/baseline/trial_card.json
//   - simC/artifact/intervention/trial_card.json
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

// TrialCard is the subset of trial_card.json fields we need for SimC.
type TrialCard struct {
	// Counts and coverage.
	AuctionsTotal       int `json:"auctions_total"`
	BidsTotal           int `json:"bids_total"`
	AuctionsWithAnyBids int `json:"auctions_with_any_bids"`

	CompletionRate float64 `json:"completion_rate"`

	// Winner diversity (fraction of bidders with at least one win).
	ShareOfBiddersWithWins float64 `json:"share_of_bidders_with_wins"`

	// Revenue concentration.
	RevenueGini float64 `json:"revenue_gini"`

	// Realized cost.
	MeanCostPerCompletedTask float64 `json:"mean_cost_per_completed_task"`
}

func main() {
	var (
		artifactDir string
		outPDF      string
	)

	flag.StringVar(&artifactDir, "artifact-dir", "./simC/artifact", "Simulation C artifact directory")
	flag.StringVar(&outPDF, "out-pdf", "./simC/artifact/compare/simC_results.pdf", "output PDF path")
	flag.Parse()

	baselinePath := filepath.Join(artifactDir, "baseline", "trial_card.json")
	interventionPath := filepath.Join(artifactDir, "intervention", "trial_card.json")

	log.Printf("Simulation C results: baseline=%s intervention=%s out-pdf=%s",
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

// buildSVG builds a Simulation-C-specific 2x2 dashboard:
// coverage, winner diversity, revenue concentration, and realized cost,
// comparing price-only vs principal-weighted selection.
func buildSVG(baseline, intervention TrialCard, outPath string) error {
	const (
		svgWidth  = 1100.0
		svgHeight = 720.0

		marginLeft   = 80.0
		marginRight  = 80.0
		marginTop    = 90.0  // top of the panel grid
		marginBottom = 180.0 // space reserved for summary box
		hGap         = 40.0  // horizontal gap between panels
		vGap         = 40.0  // vertical gap between panels
	)

	// Colors: baseline = price-only selection, intervention = principal-weighted.
	baseColor := "#1f77b4"
	intColor := "#ff7f0e"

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
	fmt.Fprintf(&buf, `  <rect x="0" y="0" width="%0.0f" height="%0.0f" fill="white"/>`+"\n",
		svgWidth, svgHeight)

	// Global title + subtitle.
	titleX := svgWidth / 2.0
	titleY := 40.0
	fmt.Fprintf(&buf, `  <text class="title" x="%0.1f" y="%0.1f" text-anchor="middle">Simulation C — Price-only vs principal-weighted selection</text>
`, titleX, titleY)
	fmt.Fprintf(&buf, `  <text class="subtitle" x="%0.1f" y="%0.1f" text-anchor="middle">Effect on coverage, winner diversity, revenue concentration, and realized outsourcing cost</text>
`, titleX, titleY+18.0)

	// -------- 2x2 SimC-specific panels --------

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

	// Panel 2 (top-right): winner diversity.
	drawMetricPanel(
		&buf,
		panel2X, panel1Y, panelW, panelH,
		"Winner diversity: share of bidders with at least one win",
		baseline.ShareOfBiddersWithWins,
		intervention.ShareOfBiddersWithWins,
		true, // percent
		baseColor,
		intColor,
	)

	// Panel 3 (bottom-left): revenue concentration (Gini).
	drawMetricPanel(
		&buf,
		panel1X, panel2Y, panelW, panelH,
		"Revenue concentration: Gini of winner revenue",
		baseline.RevenueGini,
		intervention.RevenueGini,
		false, // Gini (unitless)
		baseColor,
		intColor,
	)

	// Panel 4 (bottom-right): realized cost.
	drawMetricPanel(
		&buf,
		panel2X, panel2Y, panelW, panelH,
		"Realized cost: mean cost per completed task (token per task)",
		baseline.MeanCostPerCompletedTask,
		intervention.MeanCostPerCompletedTask,
		false, // tokens per task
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

		// Baseline swatch: price-only selection.
		fmt.Fprintf(&buf, `  <rect x="%0.2f" y="%0.2f" width="14" height="10" fill="%s" stroke="#111111" stroke-width="0.5"/>`+"\n",
			legendX, legendY-8.0, baseColor)
		fmt.Fprintf(&buf, `  <text class="summary" x="%0.2f" y="%0.2f" text-anchor="start">Price-only selection (baseline condition)</text>`+"\n",
			legendX+22.0, legendY)

		// Intervention swatch: principal-weighted selection.
		intLegendX := legendX + 290.0
		fmt.Fprintf(&buf, `  <rect x="%0.2f" y="%0.2f" width="14" height="10" fill="%s" stroke="#111111" stroke-width="0.5"/>`+"\n",
			intLegendX, legendY-8.0, intColor)
		fmt.Fprintf(&buf, `  <text class="summary" x="%0.2f" y="%0.2f" text-anchor="start">Principal-weighted selection (intervention condition)</text>`+"\n",
			intLegendX+22.0, legendY)

		// Summary lines stacked below the legend.
		summaryY := legendY + lineDy + 4.0
		for _, line := range summaryLines {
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

// drawMetricPanel renders a small baseline-vs-intervention bar chart
// inside a given panel rectangle.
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

	// Baseline bar (price-only selection).
	fmt.Fprintf(buf, `  <rect x="%0.2f" y="%0.2f" width="%0.2f" height="%0.2f" fill="%s" fill-opacity="0.9"/>`+"\n",
		baseX-barW/2.0, baseTop, barW, yAxisY1-baseTop, baseColor)

	// Intervention bar (principal-weighted selection).
	fmt.Fprintf(buf, `  <rect x="%0.2f" y="%0.2f" width="%0.2f" height="%0.2f" fill="%s" fill-opacity="0.9"/>`+"\n",
		intX-barW/2.0, intTop, barW, yAxisY1-intTop, intColor)

	// Labels under bars.
	labelY := yAxisY1 + 16.0
	fmt.Fprintf(buf, `  <text x="%0.2f" y="%0.2f" text-anchor="middle">Price-only selection</text>`+"\n",
		baseX, labelY)
	fmt.Fprintf(buf, `  <text x="%0.2f" y="%0.2f" text-anchor="middle">Principal-weighted selection</text>`+"\n",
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

// summaryBoxLines builds Simulation-C-specific summary text.
// Now includes realized cost and a one-line story.
func summaryBoxLines(b, i TrialCard) []string {
	if b.AuctionsTotal == 0 || i.AuctionsTotal == 0 {
		return nil
	}

	lines := []string{
		fmt.Sprintf("Price-only selection (baseline trial): %d auctions (%d with bids), %d bids.",
			b.AuctionsTotal, b.AuctionsWithAnyBids, b.BidsTotal),
		fmt.Sprintf("Principal-weighted selection (intervention trial): %d auctions (%d with bids), %d bids.",
			i.AuctionsTotal, i.AuctionsWithAnyBids, i.BidsTotal),
		fmt.Sprintf("Completion (cleared auctions): %s \u2192 %s.",
			pct(b.CompletionRate), pct(i.CompletionRate)),
		fmt.Sprintf("Winner diversity (share of bidders with at least one win): %s \u2192 %s.",
			pct(b.ShareOfBiddersWithWins), pct(i.ShareOfBiddersWithWins)),
		fmt.Sprintf("Revenue concentration (Gini of winner revenue): %.3f \u2192 %.3f.",
			b.RevenueGini, i.RevenueGini),
		fmt.Sprintf("Realized cost (mean cost per completed task): %.2f \u2192 %.2f tokens.",
			b.MeanCostPerCompletedTask, i.MeanCostPerCompletedTask),
	}

	// Add a single, cautious story line at the end.
	lines = append(lines, classifyRunStory(b, i))

	return lines
}

// classifyRunStory builds a single, cautious story line for this trial.
func classifyRunStory(b, i TrialCard) string {
	if b.MeanCostPerCompletedTask <= 0 || i.MeanCostPerCompletedTask <= 0 {
		return "In this trial, prices and completion look similar, or there are too few cleared auctions to judge the effect of principal-weighted selection."
	}

	deltaCost := i.MeanCostPerCompletedTask - b.MeanCostPerCompletedTask
	deltaAssign := i.CompletionRate - b.CompletionRate
	deltaGini := i.RevenueGini - b.RevenueGini
	deltaDiv := i.ShareOfBiddersWithWins - b.ShareOfBiddersWithWins

	costLower := deltaCost < -0.1
	costHigher := deltaCost > 0.1
	assignHigher := deltaAssign > 0.02
	assignLower := deltaAssign < -0.02
	giniHigher := deltaGini > 0.01
	giniLower := deltaGini < -0.01
	divSimilar := math.Abs(deltaDiv) <= 0.02

	switch {
	// The case you care about for this run: cheaper, lower completion, slightly more concentrated, diversity ~ unchanged.
	case costLower && assignLower && giniHigher && divSimilar:
		return "In this trial, principal-weighted selection lowers the average cost per completed task but at the price of lower completion and slightly higher revenue concentration, with winner diversity essentially unchanged."
	case costLower && !assignLower:
		return "In this trial, principal-weighted selection is associated with cheaper completed tasks at similar or higher completion."
	case costHigher && assignHigher:
		return "In this trial, principal-weighted selection is associated with higher completion at somewhat higher average cost per completed task."
	case !costHigher && !costLower && (assignHigher || assignLower):
		return "In this trial, completion shifts under principal-weighted selection while average cost per completed task remains broadly similar."
	case giniHigher && !costLower && !assignHigher:
		return "In this trial, principal-weighted selection leaves average cost and completion roughly similar but concentrates revenue slightly more among winners."
	default:
		return "In this trial, price-only and principal-weighted selection behave similarly on completion, cost, and winner-level revenue concentration."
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
