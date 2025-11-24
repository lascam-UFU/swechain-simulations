// data_stats.go
//
// Single utility to generate PDF figures (no HTML) for:
//   - Input dataset descriptive statistics (acceptance-rate boxplot & histogram;
//     difficulty bars; top-tags bars)
//   - Output/trial analysis (problem_cost boxplot & histogram; sampled difficulty
//     bars; sampled tag bars)
//
// Design tweaks in this version:
// - Very generous spacing/margins (larger canvases + label paddings).
// - Grayscale color palette (print-friendly).
// - Tag bar charts render HORIZONTAL to avoid x-axis label overlap (no labels behind bars).
//
// Build:
//
//	go build -o bin/data_stats ./src/data_stats.go
//
// Examples:
//
//	# Dataset-only PDFs (written under ./simA/artifacts)
//	bin/data_stats -problems-file ./data/problems.json -pdf-dir ./simA/artifacts
//
//	# Trial-only PDFs
//	bin/data_stats -trial-file ./simA/data/baseline/trial_001.json -pdf-dir ./simA/artifacts
//
//	# Both dataset + trial PDFs (top 40 tags in tag bar charts, 24 histogram bins)
//	bin/data_stats \
//	  -problems-file ./data/problems.json \
//	  -trial-file    ./simA/data/baseline/trial_001.json \
//	  -pdf-dir       ./simA/artifacts \
//	  -top-tags 40 -bins 24
//
// Notes:
//   - Requires gonum/plot. If needed, fetch deps with:
//     go get gonum.org/v1/plot@latest
//     go get gonum.org/v1/plot/...
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gonum.org/v1/plot"
	"gonum.org/v1/plot/plotter"
	"gonum.org/v1/plot/vg"
	_ "gonum.org/v1/plot/vg/vgpdf" // enable PDF output
)

// ---------- Common helpers ----------

func fatalf(msg string, a ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+msg+"\n", a...)
	os.Exit(1)
}
func warnf(msg string, a ...any) {
	fmt.Fprintf(os.Stderr, "WARN: "+msg+"\n", a...)
}
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
func ratio(a, b float64) float64 {
	if b <= 0 {
		return 0
	}
	return round4(a / b)
}
func percent(a, b float64) float64 {
	if b <= 0 {
		return 0
	}
	return round4(100 * a / b)
}

// Five-number summary + extras (boxplot-ready)
type Summary struct {
	Min    float64 `json:"min"`
	P10    float64 `json:"p10,omitempty"`
	P25    float64 `json:"p25"`
	Median float64 `json:"median"`
	P75    float64 `json:"p75"`
	P90    float64 `json:"p90,omitempty"`
	Max    float64 `json:"max"`
	Mean   float64 `json:"mean"`
	StdDev float64 `json:"stddev"`
	Count  int     `json:"count"`
}

func fiveNumberSummary(vals []float64) Summary {
	out := Summary{Count: len(vals)}
	if len(vals) == 0 {
		return out
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)

	get := func(p float64) float64 {
		if len(cp) == 1 {
			return cp[0]
		}
		pos := p * float64(len(cp)-1)
		i := int(pos)
		if i >= len(cp)-1 {
			return cp[len(cp)-1]
		}
		f := pos - float64(i)
		return cp[i]*(1-f) + cp[i+1]*f
	}

	var sum float64
	for _, v := range cp {
		sum += v
	}
	mean := sum / float64(len(cp))
	var ss float64
	for _, v := range cp {
		d := v - mean
		ss += d * d
	}
	std := 0.0
	if len(cp) > 1 {
		std = math.Sqrt(ss / float64(len(cp)-1)) // sample stddev
	}

	out.Min = round4(cp[0])
	out.P10 = round4(get(0.10))
	out.P25 = round4(get(0.25))
	out.Median = round4(get(0.50))
	out.P75 = round4(get(0.75))
	out.P90 = round4(get(0.90))
	out.Max = round4(cp[len(cp)-1])
	out.Mean = round4(mean)
	out.StdDev = round4(std)
	return out
}

// ---------- Input dataset (problems.json) ----------

type Problem struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Slug           string   `json:"slug,omitempty"`
	Tags           []string `json:"tags"`
	Difficulty     string   `json:"difficulty"`
	URL            string   `json:"url"`
	AcceptanceRate float64  `json:"acceptance_rate"`
	Premium        bool     `json:"premium"`
}

type TagFreq struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

type DatasetStats struct {
	TotalProblems         int                `json:"total_problems"`
	UniqueProblems        int                `json:"unique_problems"`
	PremiumCount          int                `json:"premium_count"`
	NonPremiumCount       int                `json:"non_premium_count"`
	PremiumRatio          float64            `json:"premium_ratio"`
	DifficultyCounts      map[string]int     `json:"difficulty_counts"`
	DifficultyPercents    map[string]float64 `json:"difficulty_percents"`
	AcceptanceRateSummary Summary            `json:"acceptance_rate_summary"`
	TagCount              int                `json:"distinct_tag_count"`
	ProblemsWithNoTags    int                `json:"problems_with_no_tags"`
	NoTagRatio            float64            `json:"no_tag_ratio"`
	AverageTagsPerProblem float64            `json:"average_tags_per_problem"`
	TopTags               []TagFreq          `json:"top_tags"`
	SampleNoTagProblemIDs []string           `json:"sample_no_tag_problem_ids"`
	GeneratedFrom         string             `json:"generated_from"`
	AcceptanceDataPoints  int                `json:"acceptance_data_points"`
}

func computeDatasetStats(source string, problems []Problem, topN int) (DatasetStats, []float64) {
	seen := map[string]struct{}{}
	diffCounts := map[string]int{}
	tagFreq := map[string]int{}
	var totalTags int
	var premiumCount int
	var noTagCount int
	var acRates []float64
	var sampleNoTag []string

	for _, p := range problems {
		if p.ID == "" {
			continue
		}
		if _, ok := seen[p.ID]; ok {
			continue
		}
		seen[p.ID] = struct{}{}
		diffCounts[p.Difficulty]++
		if p.Premium {
			premiumCount++
		}
		if len(p.Tags) == 0 {
			noTagCount++
			if len(sampleNoTag) < 10 {
				sampleNoTag = append(sampleNoTag, p.ID)
			}
		}
		totalTags += len(p.Tags)
		for _, t := range p.Tags {
			if t != "" {
				tagFreq[t]++
			}
		}
		if p.AcceptanceRate > 0 {
			acRates = append(acRates, p.AcceptanceRate)
		}
	}

	unique := len(seen)
	nonPremium := unique - premiumCount
	tagCount := len(tagFreq)
	avgTags := 0.0
	if unique > 0 {
		avgTags = float64(totalTags) / float64(unique)
	}

	diffPerc := map[string]float64{}
	for k, v := range diffCounts {
		diffPerc[k] = percent(float64(v), float64(unique))
	}

	type kv struct {
		k string
		v int
	}
	pairs := make([]kv, 0, len(tagFreq))
	for k, v := range tagFreq {
		pairs = append(pairs, kv{k, v})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].v == pairs[j].v {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v > pairs[j].v
	})
	if topN > len(pairs) {
		topN = len(pairs)
	}
	top := make([]TagFreq, 0, topN)
	for i := 0; i < topN; i++ {
		top = append(top, TagFreq{Tag: pairs[i].k, Count: pairs[i].v})
	}

	summary := fiveNumberSummary(acRates)
	return DatasetStats{
		TotalProblems:         len(problems),
		UniqueProblems:        unique,
		PremiumCount:          premiumCount,
		NonPremiumCount:       nonPremium,
		PremiumRatio:          ratio(float64(premiumCount), float64(unique)),
		DifficultyCounts:      diffCounts,
		DifficultyPercents:    diffPerc,
		AcceptanceRateSummary: summary,
		TagCount:              tagCount,
		ProblemsWithNoTags:    noTagCount,
		NoTagRatio:            ratio(float64(noTagCount), float64(unique)),
		AverageTagsPerProblem: round4(avgTags),
		TopTags:               top,
		SampleNoTagProblemIDs: sampleNoTag,
		GeneratedFrom:         source,
		AcceptanceDataPoints:  len(acRates),
	}, acRates
}

// ---------- Trial (output) stats ----------

type Trial struct {
	TrialID    string  `json:"trial_id"`
	RandomSeed int64   `json:"random_seed"`
	Agents     []Agent `json:"agents"`
}
type Agent struct {
	AgentID          string     `json:"agent_id"`
	AssignedProblems []TProblem `json:"assigned_problems"`
}
type TProblem struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Tags        []string `json:"tags"`
	Difficulty  string   `json:"difficulty"`
	ProblemCost float64  `json:"problem_cost,omitempty"`
}

type OutputStats struct {
	TrialID                  string         `json:"trial_id"`
	RandomSeed               int64          `json:"random_seed"`
	AssignedProblemCount     int            `json:"assigned_problem_count_total"`
	PerAgentAssignedMean     float64        `json:"per_agent_assigned_mean"`
	AssignedProblemCostCount int            `json:"assigned_problem_cost_count"`
	AssignedProblemCost      Summary        `json:"assigned_problem_cost_summary"`
	SampledDifficultyCounts  map[string]int `json:"sampled_difficulty_counts"`
	SampledTagCounts         map[string]int `json:"sampled_tag_counts"`
}

func computeOutputStats(t Trial) (OutputStats, []float64) {
	var allCosts []float64
	diffCounts := map[string]int{}
	tagCounts := map[string]int{}
	totalAssigned := 0

	for _, a := range t.Agents {
		totalAssigned += len(a.AssignedProblems)
		for _, p := range a.AssignedProblems {
			if p.ProblemCost > 0 {
				allCosts = append(allCosts, p.ProblemCost)
			}
			if p.Difficulty != "" {
				diffCounts[p.Difficulty]++
			}
			for _, tg := range p.Tags {
				if tg != "" {
					tagCounts[tg]++
				}
			}
		}
	}
	perAgentMean := 0.0
	if len(t.Agents) > 0 {
		perAgentMean = float64(totalAssigned) / float64(len(t.Agents))
	}
	_ = perAgentMean // retained for potential future use

	sort.Float64s(allCosts)
	summary := fiveNumberSummary(allCosts)

	return OutputStats{
		TrialID:                  t.TrialID,
		RandomSeed:               t.RandomSeed,
		AssignedProblemCount:     totalAssigned,
		PerAgentAssignedMean:     round4(perAgentMean),
		AssignedProblemCostCount: len(allCosts),
		AssignedProblemCost:      summary,
		SampledDifficultyCounts:  diffCounts,
		SampledTagCounts:         tagCounts,
	}, allCosts
}

// ---------- Plotting (PDF only, generous padding, grayscale) ----------

func ensureDir(dir string) {
	if dir == "" {
		fatalf("missing -pdf-dir")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fatalf("make pdf-dir: %v", err)
	}
}

// applyAxisStyling enforces tick orientations and spacing.
// Use large canvases + label paddings for generous margins, and a grayscale palette.
func applyAxisStyling(p *plot.Plot, verticalX bool) {
	// Background and title (grayscale)
	p.BackgroundColor = color.RGBA{R: 255, G: 255, B: 255, A: 255}
	p.Title.TextStyle.Color = color.RGBA{R: 30, G: 30, B: 30, A: 255}

	// Tick label orientation and size
	if verticalX {
		p.X.Tick.Label.Rotation = math.Pi / 2 // vertical x tick labels
	} else {
		p.X.Tick.Label.Rotation = 0
	}
	p.X.Tick.Label.Font.Size = vg.Points(8)
	p.X.Tick.Label.Color = color.RGBA{R: 40, G: 40, B: 40, A: 255}

	p.Y.Tick.Label.Rotation = 0 // horizontal y tick labels always
	p.Y.Tick.Label.Font.Size = vg.Points(9)
	p.Y.Tick.Label.Color = color.RGBA{R: 40, G: 40, B: 40, A: 255}

	// Axis titles: generous padding to separate titles from tick labels
	p.X.Label.TextStyle.Color = color.RGBA{R: 30, G: 30, B: 30, A: 255}
	p.Y.Label.TextStyle.Color = color.RGBA{R: 30, G: 30, B: 30, A: 255}
	p.X.Label.Padding = vg.Points(14)
	p.Y.Label.Padding = vg.Points(14)

	// Keep y-axis title horizontal for readability
	p.Y.Label.TextStyle.Rotation = 0

	// Axis lines in mid-gray
	p.X.Color = color.RGBA{R: 80, G: 80, B: 80, A: 255}
	p.Y.Color = color.RGBA{R: 80, G: 80, B: 80, A: 255}
}

func addGrayGrid(p *plot.Plot) {
	g := plotter.NewGrid()
	// Light grayscale grid (major lines only look good on print)
	g.Horizontal.Color = color.RGBA{R: 220, G: 220, B: 220, A: 255}
	g.Vertical.Color = color.RGBA{R: 235, G: 235, B: 235, A: 255}
	p.Add(g)
}

func saveBoxPlot(vals []float64, title, yLabel, outPath string) error {
	if len(vals) == 0 {
		warnf("boxplot skipped (no values): %s", title)
		return nil
	}
	p := plot.New()
	p.Title.Text = title
	p.Y.Label.Text = yLabel
	addGrayGrid(p)
	applyAxisStyling(p, true)

	v := plotter.Values(vals)
	box, err := plotter.NewBoxPlot(vg.Points(40), 0, v)
	if err != nil {
		return err
	}
	// Box/whisker in dark gray
	box.MedianStyle.Color = color.RGBA{R: 50, G: 50, B: 50, A: 255}
	box.BoxStyle.Color = color.RGBA{R: 50, G: 50, B: 50, A: 255}
	box.BoxStyle.Width = vg.Points(0.6)
	box.WhiskerStyle.Color = color.RGBA{R: 70, G: 70, B: 70, A: 255}

	p.Add(box)
	p.NominalX("") // single box; empty label
	p.X.Min = -0.5
	p.X.Max = 0.5

	// Very generous canvas for margins around rotated labels/titles
	return p.Save(vg.Points(680), vg.Points(520), outPath)
}

func saveHistogram(vals []float64, bins int, title, xLabel, yLabel, outPath string) error {
	if len(vals) == 0 {
		warnf("histogram skipped (no values): %s", title)
		return nil
	}
	if bins <= 0 {
		bins = 20
	}
	p := plot.New()
	p.Title.Text = title
	p.X.Label.Text = xLabel
	p.Y.Label.Text = yLabel
	addGrayGrid(p)
	applyAxisStyling(p, true)

	v := plotter.Values(vals)
	h, err := plotter.NewHist(v, bins)
	if err != nil {
		return err
	}
	// Mid-gray fill, no border
	h.FillColor = color.RGBA{R: 110, G: 110, B: 110, A: 255}
	h.LineStyle.Width = 0
	p.Add(h)

	// Very generous canvas
	return p.Save(vg.Points(740), vg.Points(560), outPath)
}

// Vertical bar chart (for difficulty) — categories on X, counts on Y
func saveBarChartCountsVertical(counts map[string]int, order []string, topN int, title, xLabel, yLabel, outPath string) error {
	if len(counts) == 0 {
		warnf("bar chart skipped (no categories): %s", title)
		return nil
	}
	type kv struct {
		k string
		v int
	}
	pairs := make([]kv, 0, len(counts))
	if len(order) > 0 {
		for _, k := range order {
			if v, ok := counts[k]; ok {
				pairs = append(pairs, kv{k, v})
			}
		}
	} else {
		for k, v := range counts {
			pairs = append(pairs, kv{k, v})
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].v == pairs[j].v {
				return pairs[i].k < pairs[j].k
			}
			return pairs[i].v > pairs[j].v
		})
		if topN > 0 && topN < len(pairs) {
			pairs = pairs[:topN]
		}
	}

	values := make(plotter.Values, len(pairs))
	labels := make([]string, len(pairs))
	for i, kv := range pairs {
		values[i] = float64(kv.v)
		labels[i] = kv.k
	}

	p := plot.New()
	p.Title.Text = title
	p.X.Label.Text = xLabel
	p.Y.Label.Text = yLabel
	addGrayGrid(p)
	applyAxisStyling(p, true) // vertical x ticks

	barWidth := vg.Points(14)
	bars, err := plotter.NewBarChart(values, barWidth)
	if err != nil {
		return err
	}
	// Darker gray bars, no stroke
	bars.LineStyle.Width = vg.Length(0)
	bars.Color = color.RGBA{R: 90, G: 90, B: 90, A: 255}
	p.Add(bars)
	p.NominalX(labels...)

	// Wide & taller canvas to leave room for vertical labels and margins
	width := vg.Points(120 + 28*float64(len(labels)))
	if width < vg.Points(740) {
		width = vg.Points(740)
	}
	return p.Save(width, vg.Points(600), outPath)
}

// Horizontal bar chart (for tag lists) — categories on Y, counts on X
func saveBarChartCountsHorizontal(counts map[string]int, topN int, title, xLabel, yLabel, outPath string) error {
	if len(counts) == 0 {
		warnf("bar chart skipped (no categories): %s", title)
		return nil
	}
	type kv struct {
		k string
		v int
	}
	pairs := make([]kv, 0, len(counts))
	for k, v := range counts {
		pairs = append(pairs, kv{k, v})
	}
	// Sort by value desc, then by key asc
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].v == pairs[j].v {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v > pairs[j].v
	})
	if topN > 0 && topN < len(pairs) {
		pairs = pairs[:topN]
	}

	values := make(plotter.Values, len(pairs))
	labels := make([]string, len(pairs))
	for i, kv := range pairs {
		values[i] = float64(kv.v)
		labels[i] = kv.k
	}

	p := plot.New()
	p.Title.Text = title
	p.X.Label.Text = xLabel
	p.Y.Label.Text = yLabel
	addGrayGrid(p)
	applyAxisStyling(p, false) // x ticks horizontal (numeric), y ticks horizontal (categories)

	barWidth := vg.Points(14)
	bars, err := plotter.NewBarChart(values, barWidth)
	if err != nil {
		return err
	}
	bars.Horizontal = true
	bars.LineStyle.Width = vg.Length(0)
	bars.Color = color.RGBA{R: 90, G: 90, B: 90, A: 255}
	p.Add(bars)
	p.NominalY(labels...)

	// Very generous canvas: height scales with number of categories, width large for long values
	height := vg.Points(200 + 22*float64(len(labels))) // 22pt per row + base
	if height < vg.Points(600) {
		height = vg.Points(600)
	}
	width := vg.Points(900) // wide to ensure labels never crowd bars
	return p.Save(width, height, outPath)
}

// ---------- Main ----------

func main() {
	problemsFile := flag.String("problems-file", "", "Path to problems.json (input dataset)")
	trialFile := flag.String("trial-file", "", "Path to SDGE trial JSON (output/trial analysis)")
	pdfDir := flag.String("pdf-dir", "", "Directory to write PDF figures (required)")
	topTags := flag.Int("top-tags", 25, "Top-N tags to include in tag bar charts (0=all)")
	bins := flag.Int("bins", 20, "Histogram bins")
	flag.Parse()

	if strings.TrimSpace(*problemsFile) == "" && strings.TrimSpace(*trialFile) == "" {
		fmt.Fprintln(os.Stderr, "Hint: provide -problems-file and/or -trial-file, and -pdf-dir.")
		flag.Usage()
		os.Exit(2)
	}
	ensureDir(*pdfDir)

	// Dataset side
	if strings.TrimSpace(*problemsFile) != "" {
		data, err := os.ReadFile(*problemsFile)
		if err != nil {
			fatalf("read problems: %v", err)
		}
		var probs []Problem
		if err := json.Unmarshal(data, &probs); err != nil {
			fatalf("decode problems: %v", err)
		}
		ds, acRates := computeDatasetStats(*problemsFile, probs, *topTags)

		// Figures
		if err := saveBoxPlot(
			acRates,
			"Dataset Acceptance Rates (Boxplot)",
			"Acceptance Rate",
			filepath.Join(*pdfDir, "dataset_acceptance_box.pdf"),
		); err != nil {
			fatalf("dataset boxplot: %v", err)
		}
		if err := saveHistogram(
			acRates, *bins,
			"Dataset Acceptance Rates (Histogram)",
			"Acceptance Rate", "Count",
			filepath.Join(*pdfDir, "dataset_acceptance_hist.pdf"),
		); err != nil {
			fatalf("dataset histogram: %v", err)
		}
		if err := saveBarChartCountsVertical(
			ds.DifficultyCounts, []string{"Easy", "Medium", "Hard"}, 0,
			"Dataset Difficulty Mix", "Difficulty", "Count",
			filepath.Join(*pdfDir, "dataset_difficulty_bars.pdf"),
		); err != nil {
			fatalf("dataset difficulty bars: %v", err)
		}
		// Build top-tags counts map from ds.TopTags
		tagTopCounts := map[string]int{}
		for _, tf := range ds.TopTags {
			tagTopCounts[tf.Tag] = tf.Count
		}
		// Render TAG bars HORIZONTAL to avoid label overlap behind bars
		if err := saveBarChartCountsHorizontal(
			tagTopCounts, *topTags,
			"Top Tags (Dataset)", "Count", "Tag",
			filepath.Join(*pdfDir, "dataset_top_tags_bars.pdf"),
		); err != nil {
			fatalf("dataset top-tags bars: %v", err)
		}
	}

	// Trial side
	if strings.TrimSpace(*trialFile) != "" {
		data, err := os.ReadFile(*trialFile)
		if err != nil {
			fatalf("read trial: %v", err)
		}
		var t Trial
		if err := json.Unmarshal(data, &t); err != nil {
			fatalf("decode trial: %v", err)
		}
		ts, costs := computeOutputStats(t)

		if err := saveBoxPlot(
			costs,
			"Assigned Problem Cost (Boxplot)",
			"Problem Cost",
			filepath.Join(*pdfDir, "trial_cost_box.pdf"),
		); err != nil {
			fatalf("trial boxplot: %v", err)
		}
		if err := saveHistogram(
			costs, *bins,
			"Assigned Problem Cost (Histogram)",
			"Problem Cost", "Count",
			filepath.Join(*pdfDir, "trial_cost_hist.pdf"),
		); err != nil {
			fatalf("trial histogram: %v", err)
		}
		if err := saveBarChartCountsVertical(
			ts.SampledDifficultyCounts, []string{"Easy", "Medium", "Hard"}, 0,
			"Sampled Difficulties (Assigned Problems)", "Difficulty", "Count",
			filepath.Join(*pdfDir, "trial_difficulty_bars.pdf"),
		); err != nil {
			fatalf("trial difficulty bars: %v", err)
		}
		// Trial tag bars: also horizontal to avoid overlap with many tags
		if err := saveBarChartCountsHorizontal(
			ts.SampledTagCounts, *topTags,
			"Tags in Assigned Problems (Top)", "Count", "Tag",
			filepath.Join(*pdfDir, "trial_tag_bars.pdf"),
		); err != nil {
			fatalf("trial tag bars: %v", err)
		}
	}
}
