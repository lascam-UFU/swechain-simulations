// SDGE - Synthetic Data Generation Engine (Simplified Single-File Edition)
// Version: v2.6.0 (paired emission)
//
// CHANGELOG (v2.6.0):
//   - Added --paired mode: emits *both* baseline and intervention trials in one run,
//     under <output-dir>/{baseline,intervention}, reusing the *same* sampled problems,
//     order, and round-robin assignment. Guarantees “sane” paired data.
//   - Keeps single-run behavior unchanged when --paired is not provided.
//
// CHANGELOG (v2.5.1):
//   - Restored missing helper functions percent() and ratio() (needed by dataset stats).
//   - No other logic changes from v2.5.0.
//
// v2.5.0 summary:
//   - Added problem-level cost aggregation (average of per-tag costs) with difficulty-based fallback for tagless problems.
//   - New flag: --problem-cost-agg (currently only 'avg' supported; default 'avg').
//   - Each assigned problem now contains a "problem_cost" field.
//   - Trial meta includes: problem_cost_enabled, problem_cost_aggregator.
//
// ----------------------------------------------------------------------------------

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ---------------- Data Models ----------------

type Problem struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Slug           string   `json:"slug,omitempty"`
	Tags           []string `json:"tags"`
	Difficulty     string   `json:"difficulty"`
	URL            string   `json:"url"`
	AcceptanceRate float64  `json:"acceptance_rate"`
	Reward         int      `json:"reward,omitempty"`
	Premium        bool     `json:"premium"`
	ProblemCost    float64  `json:"problem_cost,omitempty"` // Added v2.5.0 (only in assigned problems)
}

type AgentProfile struct {
	AgentID          string             `json:"agent_id"`
	Specialization   []string           `json:"specialization_tags"`
	AccuracyByTag    map[string]float64 `json:"accuracy"`
	CostByTag        map[string]float64 `json:"cost"`
	AssignedProblems []Problem          `json:"assigned_problems"`
}

type TrialConfig struct {
	TrialID      string         `json:"trial_id"`
	RandomSeed   int64          `json:"random_seed"`
	Agents       []AgentProfile `json:"agents"`
	ProblemOrder []string       `json:"problem_order"`
	Meta         MetaBlock      `json:"meta"`
	Stats        *Stats         `json:"stats,omitempty"`
	SamplingMeta SamplingMeta   `json:"sampling_meta"`
}

type MetaBlock struct {
	SchemaVersion         string  `json:"schema_version"`
	SourceProblemsFile    string  `json:"source_problems_file"`
	UsedLiveFetch         bool    `json:"used_live_fetch"`
	SpecialistMode        bool    `json:"specialist_mode"`
	CostModel             string  `json:"cost_model"`
	GenerationTimestamp   string  `json:"generation_timestamp"`
	TotalUniqueSampled    int     `json:"total_unique_sampled"`
	AverageAcceptance     float64 `json:"average_acceptance_rate"`
	ProblemCostEnabled    bool    `json:"problem_cost_enabled"`
	ProblemCostAggregator string  `json:"problem_cost_aggregator,omitempty"`
}

type Stats struct {
	DifficultyCounts   map[string]int `json:"difficulty_counts"`
	TagCounts          map[string]int `json:"tag_counts"`
	UniqueProblemCount int            `json:"unique_problem_count"`
}

type SamplingMeta struct {
	TotalAvailable    int            `json:"total_available"`
	TagCaps           map[string]int `json:"tag_caps"`
	DifficultyTargets map[string]int `json:"difficulty_targets"`
}

type Manifest struct {
	GeneratedAt   string         `json:"generated_at"`
	SchemaVersion string         `json:"schema_version"`
	Entries       []ManifestItem `json:"entries"`
}

type ManifestItem struct {
	FileName     string `json:"file_name"`
	SHA256       string `json:"sha256"`
	TrialID      string `json:"trial_id"`
	ProblemCount int    `json:"problem_count"`
	AgentCount   int    `json:"agent_count"`
	RandomSeed   int64  `json:"random_seed"`
}

// ---------------- Configuration ----------------

type Config struct {
	ConfigFile        string  `json:"config_file" yaml:"config_file"`
	Agents            int     `json:"agents" yaml:"agents"`
	ProblemsPerTrial  int     `json:"problems" yaml:"problems"`
	Trials            int     `json:"trials" yaml:"trials"`
	Seed              int64   `json:"seed" yaml:"seed"`
	ProblemsFile      string  `json:"problems_file" yaml:"problems_file"`
	OutputDir         string  `json:"output_dir" yaml:"output_dir"`
	Specialist        bool    `json:"specialist" yaml:"specialist"`
	SpecTagsPerAgent  int     `json:"spec_tags_per_agent" yaml:"spec_tags_per_agent"`
	MinAccuracy       float64 `json:"min_accuracy" yaml:"min_accuracy"`
	MaxAccuracy       float64 `json:"max_accuracy" yaml:"max_accuracy"`
	BaseCost          float64 `json:"base_cost" yaml:"base_cost"`
	MaxTagSampleRatio float64 `json:"max_tag_sample_ratio" yaml:"max_tag_sample_ratio"`
	AllowDuplicates   bool    `json:"allow_duplicates" yaml:"allow_duplicates"`
	JSONL             bool    `json:"jsonl" yaml:"jsonl"`
	SchemaVersion     string  `json:"schema_version" yaml:"schema_version"`
	EmitStats         bool    `json:"emit_stats" yaml:"emit_stats"`
	CostModel         string  `json:"cost_model" yaml:"cost_model"`

	Fetch             bool   `json:"fetch" yaml:"fetch"`
	FetchOnly         bool   `json:"fetch_only" yaml:"fetch_only"`
	ForceFetch        bool   `json:"force_fetch" yaml:"force_fetch"`
	LeetCodeEndpoint  string `json:"leetcode_endpoint" yaml:"leetcode_endpoint"`
	LeetCodeSession   string `json:"leetcode_session" yaml:"leetcode_session"`
	LeetCodeCSRF      string `json:"leetcode_csrf" yaml:"leetcode_csrf"`
	FetchPageSize     int    `json:"fetch_page_size" yaml:"fetch_page_size"`
	FetchLimit        int    `json:"fetch_limit" yaml:"fetch_limit"`
	FetchWriteBack    bool   `json:"fetch_write_back" yaml:"fetch_write_back"`
	FetchTags         bool   `json:"fetch_tags" yaml:"fetch_tags"`
	CategorySlug      string `json:"category_slug" yaml:"category_slug"`
	CategorySlugsList string `json:"category_slugs" yaml:"category_slugs"`
	AcceptEmptyFetch  bool   `json:"accept_empty_fetch" yaml:"accept_empty_fetch"`
	DebugFetch        bool   `json:"debug_fetch" yaml:"debug_fetch"`
	IncludePremium    bool   `json:"include_premium" yaml:"include_premium"`

	DatasetStats bool `json:"dataset_stats" yaml:"dataset_stats"`

	MinTags            int    `json:"min_tags" yaml:"min_tags"`
	MaxTags            int    `json:"max_tags" yaml:"max_tags"`
	AllowedTagCounts   string `json:"allowed_tag_counts" yaml:"allowed_tag_counts"`
	allowedTagCountSet map[int]struct{}

	ProblemCostAgg string `json:"problem_cost_agg" yaml:"problem_cost_agg"` // only 'avg' currently

	// NEW: paired output
	Paired bool `json:"paired" yaml:"paired"`
}

func defaultConfig() Config {
	return Config{
		Agents:            30,
		ProblemsPerTrial:  75,
		Trials:            50,
		Seed:              time.Now().UnixNano(),
		ProblemsFile:      "./data/problems.json",
		OutputDir:         "",
		Specialist:        false,
		SpecTagsPerAgent:  3,
		MinAccuracy:       0.35,
		MaxAccuracy:       0.95,
		BaseCost:          20.0,
		MaxTagSampleRatio: 0.20,
		AllowDuplicates:   false,
		JSONL:             false,
		SchemaVersion:     "1.0.0",
		EmitStats:         true,
		CostModel:         "simple",
		Fetch:             false,
		FetchOnly:         false,
		ForceFetch:        false,
		LeetCodeEndpoint:  "https://leetcode.com/graphql",
		FetchPageSize:     100,
		FetchLimit:        0,
		FetchWriteBack:    true,
		FetchTags:         true,
		CategorySlug:      "all",
		IncludePremium:    false,
		MinTags:           0,
		MaxTags:           0,
		ProblemCostAgg:    "avg",
	}
}

func (c *Config) Validate() error {
	if c.Agents <= 0 {
		return errors.New("agents must be > 0")
	}
	if c.ProblemsPerTrial <= 0 {
		return errors.New("problems must be > 0")
	}
	if c.Trials <= 0 {
		return errors.New("trials must be > 0")
	}
	if c.SpecTagsPerAgent <= 0 {
		return errors.New("spec_tags_per_agent must be > 0")
	}
	if c.MinAccuracy <= 0 || c.MaxAccuracy <= 0 || c.MaxAccuracy <= c.MinAccuracy {
		return errors.New("invalid accuracy bounds")
	}
	if c.MaxTagSampleRatio <= 0 || c.MaxTagSampleRatio > 1 {
		return errors.New("max_tag_sample_ratio must be (0,1]")
	}
	if c.FetchPageSize <= 0 || c.FetchPageSize > 100 {
		return errors.New("fetch_page_size must be in (0,100]")
	}
	if c.CostModel != "simple" {
		return fmt.Errorf("unsupported cost model: %s", c.CostModel)
	}
	if c.MinTags < 0 {
		return errors.New("min-tags cannot be negative")
	}
	if c.MaxTags < 0 {
		return errors.New("max-tags cannot be negative")
	}
	if c.MaxTags > 0 && c.MinTags > c.MaxTags && c.AllowedTagCounts == "" {
		return errors.New("min-tags cannot exceed max-tags")
	}
	if c.ProblemCostAgg != "" && c.ProblemCostAgg != "avg" {
		return fmt.Errorf("unsupported problem-cost-agg: %s (only 'avg' supported)", c.ProblemCostAgg)
	}
	return nil
}

func loadConfigFile(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return Config{}, err
		}
	case ".json":
		if err := json.Unmarshal(data, &cfg); err != nil {
			return Config{}, err
		}
	default:
		return Config{}, fmt.Errorf("unsupported config extension")
	}
	return cfg, nil
}

func mergeConfig(base *Config, o Config) {
	if base.Agents == 0 && o.Agents != 0 {
		base.Agents = o.Agents
	}
	if base.ProblemsPerTrial == 0 && o.ProblemsPerTrial != 0 {
		base.ProblemsPerTrial = o.ProblemsPerTrial
	}
	if base.Trials == 0 && o.Trials != 0 {
		base.Trials = o.Trials
	}
	if base.Seed == 0 && o.Seed != 0 {
		base.Seed = o.Seed
	}
	if base.ProblemsFile == "" && o.ProblemsFile != "" {
		base.ProblemsFile = o.ProblemsFile
	}
	if base.OutputDir == "" && o.OutputDir != "" {
		base.OutputDir = o.OutputDir
	}
	if base.SpecTagsPerAgent == 0 && o.SpecTagsPerAgent != 0 {
		base.SpecTagsPerAgent = o.SpecTagsPerAgent
	}
	if base.MinAccuracy == 0 && o.MinAccuracy != 0 {
		base.MinAccuracy = o.MinAccuracy
	}
	if base.MaxAccuracy == 0 && o.MaxAccuracy != 0 {
		base.MaxAccuracy = o.MaxAccuracy
	}
	if base.BaseCost == 0 && o.BaseCost != 0 {
		base.BaseCost = o.BaseCost
	}
	if base.MaxTagSampleRatio == 0 && o.MaxTagSampleRatio != 0 {
		base.MaxTagSampleRatio = o.MaxTagSampleRatio
	}
	if base.SchemaVersion == "" && o.SchemaVersion != "" {
		base.SchemaVersion = o.SchemaVersion
	}
	if base.CostModel == "" && o.CostModel != "" {
		base.CostModel = o.CostModel
	}
	if !base.Fetch && o.Fetch {
		base.Fetch = true
	}
	if !base.FetchOnly && o.FetchOnly {
		base.FetchOnly = true
	}
	if !base.ForceFetch && o.ForceFetch {
		base.ForceFetch = true
	}
	if base.LeetCodeEndpoint == "" && o.LeetCodeEndpoint != "" {
		base.LeetCodeEndpoint = o.LeetCodeEndpoint
	}
	if base.LeetCodeSession == "" && o.LeetCodeSession != "" {
		base.LeetCodeSession = o.LeetCodeSession
	}
	if base.LeetCodeCSRF == "" && o.LeetCodeCSRF != "" {
		base.LeetCodeCSRF = o.LeetCodeCSRF
	}
	if base.FetchPageSize == 0 && o.FetchPageSize != 0 {
		base.FetchPageSize = o.FetchPageSize
	}
	if base.FetchLimit == 0 && o.FetchLimit != 0 {
		base.FetchLimit = o.FetchLimit
	}
	if !base.FetchWriteBack && o.FetchWriteBack {
		base.FetchWriteBack = true
	}
	if !base.FetchTags && o.FetchTags {
		base.FetchTags = true
	}
	if base.CategorySlug == "" && o.CategorySlug != "" {
		base.CategorySlug = o.CategorySlug
	}
	if base.CategorySlugsList == "" && o.CategorySlugsList != "" {
		base.CategorySlugsList = o.CategorySlugsList
	}
	if !base.AcceptEmptyFetch && o.AcceptEmptyFetch {
		base.AcceptEmptyFetch = true
	}
	if !base.DebugFetch && o.DebugFetch {
		base.DebugFetch = true
	}
	if !base.IncludePremium && o.IncludePremium {
		base.IncludePremium = true
	}
	if !base.DatasetStats && o.DatasetStats {
		base.DatasetStats = true
	}
	if base.MinTags == 0 && o.MinTags != 0 {
		base.MinTags = o.MinTags
	}
	if base.MaxTags == 0 && o.MaxTags != 0 {
		base.MaxTags = o.MaxTags
	}
	if base.AllowedTagCounts == "" && o.AllowedTagCounts != "" {
		base.AllowedTagCounts = o.AllowedTagCounts
	}
	if base.ProblemCostAgg == "" && o.ProblemCostAgg != "" {
		base.ProblemCostAgg = o.ProblemCostAgg
	}
	if o.Specialist {
		base.Specialist = true
	}
	if o.AllowDuplicates {
		base.AllowDuplicates = true
	}
	if o.JSONL {
		base.JSONL = true
	}
	if !o.EmitStats {
		base.EmitStats = false
	}
	if o.Paired {
		base.Paired = true
	}
}

// -------------- Fetch (new schema only) --------------

const lcQueryNew = `
query problemsetQuestionList($categorySlug: String, $limit: Int, $skip: Int, $filters: QuestionListFilterInput) {
  questionList(
    categorySlug: $categorySlug
    limit: $limit
    skip: $skip
    filters: $filters
  ) {
    totalNum
    data {
      questionFrontendId
      title
      titleSlug
      difficulty
      acRate
      isPaidOnly
      topicTags { name slug }
    }
  }
}`

type lcRequestNew struct {
	OperationName string                 `json:"operationName"`
	Query         string                 `json:"query"`
	Variables     map[string]interface{} `json:"variables"`
}
type lcRespNew struct {
	Data struct {
		QuestionList struct {
			TotalNum int `json:"totalNum"`
			Data     []struct {
				QuestionFrontendId string  `json:"questionFrontendId"`
				Title              string  `json:"title"`
				TitleSlug          string  `json:"titleSlug"`
				Difficulty         string  `json:"difficulty"`
				AcRate             float64 `json:"acRate"`
				IsPaidOnly         bool    `json:"isPaidOnly"`
				TopicTags          []struct {
					Name string `json:"name"`
					Slug string `json:"slug"`
				} `json:"topicTags"`
			} `json:"data"`
		} `json:"questionList"`
	} `json:"data"`
	Errors any `json:"errors"`
}

type fetchAttemptResult struct {
	Problems []Problem
	Category string
	Total    int
	Err      error
}

func fetchLeetCodeProblems(cfg Config) ([]Problem, error) {
	candidates := buildCategoryCandidates(cfg)
	fmt.Fprintf(os.Stderr, "[fetch] category candidates: %v\n", candidates)
	if cfg.LeetCodeSession == "" {
		fmt.Fprintf(os.Stderr, "[fetch] WARNING: no LEETCODE_SESSION provided; results may be limited/empty.\n")
	}
	for _, cat := range candidates {
		res := fetchCategory(cat, cfg)
		if res.Err != nil {
			fmt.Fprintf(os.Stderr, "[fetch] category=%q error: %v\n", cat, res.Err)
			continue
		}
		if len(res.Problems) == 0 {
			fmt.Fprintf(os.Stderr, "[fetch] category=%q returned 0 (totalNum=%d)\n", cat, res.Total)
			continue
		}
		fmt.Fprintf(os.Stderr, "[fetch] SUCCESS category=%q problems=%d totalNum=%d\n", cat, len(res.Problems), res.Total)
		return res.Problems, nil
	}
	return nil, errors.New("all category attempts returned zero problems or errors")
}

func buildCategoryCandidates(cfg Config) []string {
	var list []string
	if cfg.CategorySlugsList != "" {
		for _, p := range strings.Split(cfg.CategorySlugsList, ",") {
			list = append(list, strings.TrimSpace(p))
		}
	} else if cfg.CategorySlug != "" {
		list = append(list, cfg.CategorySlug)
	}
	list = append(list, "all", "algorithms", "")
	seen := map[string]struct{}{}
	out := []string{}
	for _, c := range list {
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

func fetchCategory(category string, cfg Config) fetchAttemptResult {
	pageSize := cfg.FetchPageSize
	limit := cfg.FetchLimit
	skip := 0
	total := -1
	var out []Problem
	client := &http.Client{Timeout: 30 * time.Second}
	firstRawLogged := false
	for {
		reqPayload := lcRequestNew{
			OperationName: "problemsetQuestionList",
			Query:         lcQueryNew,
			Variables: map[string]interface{}{
				"categorySlug": category,
				"skip":         skip,
				"limit":        pageSize,
				"filters":      map[string]interface{}{},
			},
		}
		reqBytes, _ := json.Marshal(reqPayload)
		req, err := http.NewRequest("POST", cfg.LeetCodeEndpoint, bytes.NewReader(reqBytes))
		if err != nil {
			return fetchAttemptResult{Err: err, Category: category}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "sdge-fetch/1.0")
		var cookies []string
		if cfg.LeetCodeSession != "" {
			cookies = append(cookies, "LEETCODE_SESSION="+cfg.LeetCodeSession)
		}
		if cfg.LeetCodeCSRF != "" {
			cookies = append(cookies, "csrftoken="+cfg.LeetCodeCSRF)
			req.Header.Set("x-csrftoken", cfg.LeetCodeCSRF)
		}
		if len(cookies) > 0 {
			req.Header.Set("Cookie", strings.Join(cookies, "; "))
		}
		resp, err := client.Do(req)
		if err != nil {
			return fetchAttemptResult{Err: err, Category: category}
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if cfg.DebugFetch && !firstRawLogged {
			printTruncatedDebug(category, bodyBytes)
			firstRawLogged = true
		}
		if resp.StatusCode != 200 {
			return fetchAttemptResult{Err: fmt.Errorf("non-200 %d: %s", resp.StatusCode, truncate(string(bodyBytes), 240)), Category: category}
		}
		var parsed lcRespNew
		if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
			return fetchAttemptResult{Err: fmt.Errorf("decode: %w", err), Category: category}
		}
		if total < 0 {
			total = parsed.Data.QuestionList.TotalNum
			if total == 0 && pageSize > 20 {
				fmt.Fprintf(os.Stderr, "[fetch] category=%q totalNum=0 -> retry pageSize=20\n", category)
				pageSize = 20
			}
			if total == 0 {
				break
			}
		}
		data := parsed.Data.QuestionList.Data
		if len(data) == 0 {
			break
		}
		for _, q := range data {
			if q.IsPaidOnly && !cfg.IncludePremium {
				continue
			}
			tags := []string{}
			if cfg.FetchTags {
				for _, tg := range q.TopicTags {
					if tg.Name != "" {
						tags = append(tags, tg.Name)
					}
				}
			}
			out = append(out, Problem{
				ID:             q.QuestionFrontendId,
				Title:          q.Title,
				Slug:           q.TitleSlug,
				Tags:           tags,
				Difficulty:     q.Difficulty,
				URL:            "https://leetcode.com/problems/" + q.TitleSlug + "/",
				AcceptanceRate: q.AcRate / 100.0,
				Premium:        q.IsPaidOnly,
			})
		}
		skip += pageSize
		if limit > 0 && len(out) >= limit {
			out = out[:limit]
			break
		}
		if skip >= total {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	out = dedupeProblems(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return fetchAttemptResult{Problems: out, Category: category, Total: total, Err: nil}
}

func printTruncatedDebug(category string, raw []byte) {
	max := 600
	if len(raw) > max {
		fmt.Fprintf(os.Stderr, "[debug-fetch] category=%q first response (truncated): %s ...\n", category, string(raw[:max]))
	} else {
		fmt.Fprintf(os.Stderr, "[debug-fetch] category=%q first response: %s\n", category, string(raw))
	}
}
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// -------------- Problem Helpers --------------

func loadProblems(path string) ([]Problem, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var probs []Problem
	if err := json.Unmarshal(b, &probs); err != nil {
		return nil, err
	}
	return probs, nil
}
func dedupeProblems(in []Problem) []Problem {
	seen := map[string]struct{}{}
	out := []Problem{}
	for _, p := range in {
		if p.ID == "" {
			continue
		}
		if _, ok := seen[p.ID]; ok {
			continue
		}
		seen[p.ID] = struct{}{}
		out = append(out, p)
	}
	return out
}
func getAllTags(problems []Problem) []string {
	tagSet := map[string]struct{}{}
	for _, p := range problems {
		for _, t := range p.Tags {
			if t != "" {
				tagSet[t] = struct{}{}
			}
		}
	}
	var tags []string
	for t := range tagSet {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	return tags
}
func assignDefaultRewards(problems []Problem) {
	for i := range problems {
		switch problems[i].Difficulty {
		case "Easy":
			problems[i].Reward = 50
		case "Medium":
			problems[i].Reward = 90
		case "Hard":
			problems[i].Reward = 140
		default:
			problems[i].Reward = 70
		}
	}
}
func assignRoundRobin(problems []Problem, agentCount int) [][]Problem {
	assign := make([][]Problem, agentCount)
	for i := range assign {
		assign[i] = []Problem{}
	}
	for i, p := range problems {
		assign[i%agentCount] = append(assign[i%agentCount], p)
	}
	return assign
}

// -------------- Tag Count Filtering --------------

type TagFilterStats struct {
	Initial             int
	AfterAllowedSet     int
	RemovedByAllowedSet int
	AfterMinMax         int
	RemovedByMin        int
	RemovedByMax        int
	Final               int
}

func parseAllowedTagCounts(cfg *Config) {
	cfg.allowedTagCountSet = nil
	if strings.TrimSpace(cfg.AllowedTagCounts) == "" {
		return
	}
	cfg.allowedTagCountSet = map[int]struct{}{}
	for _, part := range strings.Split(cfg.AllowedTagCounts, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, err := strconv.Atoi(part)
		if err != nil || v < 0 {
			fmt.Fprintf(os.Stderr, "[tags] WARNING: invalid allowed tag count %q\n", part)
			continue
		}
		cfg.allowedTagCountSet[v] = struct{}{}
	}
	if len(cfg.allowedTagCountSet) == 0 {
		cfg.allowedTagCountSet = nil
	}
}
func filterByTagCounts(cfg *Config, problems []Problem) ([]Problem, TagFilterStats) {
	parseAllowedTagCounts(cfg)
	stats := TagFilterStats{Initial: len(problems)}
	filtered := problems
	if cfg.allowedTagCountSet != nil {
		tmp := []Problem{}
		for _, p := range filtered {
			if _, ok := cfg.allowedTagCountSet[len(p.Tags)]; ok {
				tmp = append(tmp, p)
			}
		}
		stats.AfterAllowedSet = len(tmp)
		stats.RemovedByAllowedSet = stats.Initial - stats.AfterAllowedSet
		filtered = tmp
	} else {
		stats.AfterAllowedSet = stats.Initial
		if cfg.MinTags > 0 {
			tmp := []Problem{}
			for _, p := range filtered {
				if len(p.Tags) >= cfg.MinTags {
					tmp = append(tmp, p)
				}
			}
			stats.RemovedByMin = len(filtered) - len(tmp)
			filtered = tmp
		}
		if cfg.MaxTags > 0 {
			tmp := []Problem{}
			for _, p := range filtered {
				if len(p.Tags) <= cfg.MaxTags {
					tmp = append(tmp, p)
				}
			}
			stats.RemovedByMax = len(filtered) - len(tmp)
			filtered = tmp
		}
		stats.AfterMinMax = len(filtered)
	}
	stats.Final = len(filtered)
	return filtered, stats
}

// -------------- Sampling --------------

type ProportionalStratifiedSampler struct {
	MaxTagSampleRatio float64
	AllowDuplicates   bool
}

func (ps ProportionalStratifiedSampler) Sample(seed int64, all []Problem, sampleSize int) ([]Problem, SamplingMeta, error) {
	if sampleSize <= 0 {
		return nil, SamplingMeta{}, errors.New("sampleSize must be > 0")
	}
	rng := rand.New(rand.NewSource(seed))
	byDiff := map[string][]Problem{
		"Easy":   {},
		"Medium": {},
		"Hard":   {},
	}
	tagCounts := map[string]int{}
	for _, p := range all {
		byDiff[p.Difficulty] = append(byDiff[p.Difficulty], p)
		for _, t := range p.Tags {
			tagCounts[t]++
		}
	}
	totalAvailable := len(all)
	if !ps.AllowDuplicates && sampleSize > totalAvailable {
		sampleSize = totalAvailable
	}
	diffWeights := map[string]float64{}
	var totalW float64
	for d, list := range byDiff {
		if len(list) == 0 {
			continue
		}
		diffWeights[d] = float64(len(list))
		totalW += float64(len(list))
	}
	for d := range diffWeights {
		diffWeights[d] /= totalW
	}
	diffTargets := map[string]int{}
	remain := sampleSize
	for d, w := range diffWeights {
		tgt := int(math.Round(w * float64(sampleSize)))
		if !ps.AllowDuplicates && tgt > len(byDiff[d]) {
			tgt = len(byDiff[d])
		}
		diffTargets[d] = tgt
		remain -= tgt
	}
	for remain > 0 {
		progress := false
		for d := range diffTargets {
			if remain == 0 {
				break
			}
			if !ps.AllowDuplicates && diffTargets[d] >= len(byDiff[d]) {
				continue
			}
			diffTargets[d]++
			remain--
			progress = true
		}
		if !progress {
			break
		}
	}
	tagCaps := map[string]int{}
	for t := range tagCounts {
		capVal := int(math.Ceil(ps.MaxTagSampleRatio * float64(sampleSize)))
		if capVal < 1 {
			capVal = 1
		}
		tagCaps[t] = capVal
	}
	selected := []Problem{}
	seen := map[string]struct{}{}
	tagUsed := map[string]int{}
	for d := range diffTargets {
		candidates := append([]Problem{}, byDiff[d]...)
		rng.Shuffle(len(candidates), func(i, j int) { candidates[i], candidates[j] = candidates[j], candidates[i] })
		for _, p := range candidates {
			if len(selected) >= sampleSize {
				break
			}
			if !ps.AllowDuplicates {
				if _, ok := seen[p.ID]; ok {
					continue
				}
			}
			if exceedsAnyTagCap(p, tagUsed, tagCaps) {
				continue
			}
			selected = append(selected, p)
			seen[p.ID] = struct{}{}
			for _, tg := range p.Tags {
				tagUsed[tg]++
			}
			if len(selected) >= targetSum(diffTargets) {
				break
			}
			if len(selected) >= sampleSize {
				break
			}
		}
	}
	if len(selected) < sampleSize && ps.AllowDuplicates && len(all) > 0 {
		for len(selected) < sampleSize {
			selected = append(selected, all[rng.Intn(len(all))])
		}
	}
	meta := SamplingMeta{
		TotalAvailable:    totalAvailable,
		TagCaps:           tagCaps,
		DifficultyTargets: diffTargets,
	}
	return selected, meta, nil
}
func exceedsAnyTagCap(p Problem, used, caps map[string]int) bool {
	for _, t := range p.Tags {
		if used[t] >= caps[t] {
			return true
		}
	}
	return false
}
func targetSum(m map[string]int) int {
	s := 0
	for _, v := range m {
		s += v
	}
	return s
}

// -------------- Cost Model --------------

var difficultyMultiplier = map[string]float64{
	"Easy":   0.9,
	"Medium": 1.0,
	"Hard":   1.15,
}

func tagMultiplier(agentHasSpecs bool, isSpec bool) float64 {
	if !agentHasSpecs {
		return 1.0
	}
	if isSpec {
		return 0.9
	}
	return 1.1
}

func computeTagAverages(problems []Problem) (avgDatasetAR float64, tagAvgAR map[string]float64, tagAvgDiffMult map[string]float64) {
	tagSumAR := map[string]float64{}
	tagCount := map[string]int{}
	tagSumDiff := map[string]float64{}
	var totalAR float64
	var totalCount int
	for _, p := range problems {
		ar := p.AcceptanceRate
		if ar <= 0 {
			continue
		}
		totalAR += ar
		totalCount++
		dm := difficultyMultiplier[p.Difficulty]
		if dm == 0 {
			dm = 1.0
		}
		for _, tag := range p.Tags {
			tagSumAR[tag] += ar
			tagSumDiff[tag] += dm
			tagCount[tag]++
		}
	}
	avgDatasetAR = 0.5
	if totalCount > 0 {
		avgDatasetAR = totalAR / float64(totalCount)
	}
	tagAvgAR = map[string]float64{}
	tagAvgDiffMult = map[string]float64{}
	for t, c := range tagCount {
		tagAvgAR[t] = tagSumAR[t] / float64(c)
		tagAvgDiffMult[t] = tagSumDiff[t] / float64(c)
	}
	return
}

func computeSimpleCost(baseCost, avgDatasetAR, tagAR, tagDiffMult, tMult float64) float64 {
	if tagAR <= 0 {
		tagAR = avgDatasetAR
		if tagAR <= 0 {
			tagAR = 0.5
		}
	}
	hardness := avgDatasetAR / tagAR
	return baseCost * hardness * tagDiffMult * tMult
}

// -------------- Agent Generation --------------

func generateAgents(seed int64, cfg Config, allTags []string, avgDatasetAR float64, tagAvgAR, tagAvgDiff map[string]float64) []AgentProfile {
	rng := rand.New(rand.NewSource(seed))
	agents := make([]AgentProfile, cfg.Agents)
	for i := 0; i < cfg.Agents; i++ {
		id := fmt.Sprintf("agent_%03d", i+1)
		var spec []string
		if cfg.Specialist {
			spec = sampleTags(rng, allTags, cfg.SpecTagsPerAgent)
		}
		sort.Strings(spec)
		accMap := map[string]float64{}
		costMap := map[string]float64{}
		hasSpecs := len(spec) > 0
		for _, tag := range allTags {
			isSpec := binarySearch(spec, tag)
			acc := generateAccuracy(rng, cfg.MinAccuracy, cfg.MaxAccuracy, cfg.Specialist, isSpec)
			accMap[tag] = round4(acc)
			tagAR := tagAvgAR[tag]
			tagDiff := tagAvgDiff[tag]
			if tagDiff == 0 {
				tagDiff = 1.0
			}
			tMult := tagMultiplier(hasSpecs, isSpec)
			costMap[tag] = round4(computeSimpleCost(cfg.BaseCost, avgDatasetAR, tagAR, tagDiff, tMult))
		}
		agents[i] = AgentProfile{
			AgentID:        id,
			Specialization: spec,
			AccuracyByTag:  accMap,
			CostByTag:      costMap,
		}
	}
	return agents
}

// NEW: generate with explicit mode (no caller mutation)
func generateAgentsWithMode(seed int64, baseCfg Config, specialist bool, allTags []string, avgDatasetAR float64, tagAvgAR, tagAvgDiff map[string]float64) []AgentProfile {
	cfg := baseCfg
	cfg.Specialist = specialist
	return generateAgents(seed, cfg, allTags, avgDatasetAR, tagAvgAR, tagAvgDiff)
}

func sampleTags(rng *rand.Rand, tags []string, n int) []string {
	if n >= len(tags) {
		cp := append([]string{}, tags...)
		rng.Shuffle(len(cp), func(i, j int) { cp[i], cp[j] = cp[j], cp[i] })
		sort.Strings(cp)
		return cp
	}
	idxs := rng.Perm(len(tags))[:n]
	out := make([]string, n)
	for i, idx := range idxs {
		out[i] = tags[idx]
	}
	sort.Strings(out)
	return out
}
func binarySearch(list []string, v string) bool {
	i := sort.SearchStrings(list, v)
	return i < len(list) && list[i] == v
}
func generateAccuracy(rng *rand.Rand, minA, maxA float64, specialistMode, isSpec bool) float64 {
	if !specialistMode {
		return clamp(minA, maxA, minA+(maxA-minA)*0.5+(rng.Float64()-0.5)*(maxA-minA)*0.25)
	}
	if isSpec {
		x := math.Pow(rng.Float64(), 0.35)
		return clamp(minA, maxA, minA+x*(maxA-minA))
	}
	x := math.Pow(rng.Float64(), 2.0)
	return clamp(minA, maxA, minA+x*(maxA-minA))
}

// -------------- Stats --------------

func computeStats(sampled []Problem) Stats {
	diffCounts := map[string]int{}
	tagCounts := map[string]int{}
	seen := map[string]struct{}{}
	for _, p := range sampled {
		diffCounts[p.Difficulty]++
		seen[p.ID] = struct{}{}
		for _, t := range p.Tags {
			tagCounts[t]++
		}
	}
	return Stats{
		DifficultyCounts:   diffCounts,
		TagCounts:          tagCounts,
		UniqueProblemCount: len(seen),
	}
}

// -------------- Dataset Descriptive Statistics --------------

type DatasetStats struct {
	TotalProblems          int                `json:"total_problems"`
	UniqueProblems         int                `json:"unique_problems"`
	PremiumCount           int                `json:"premium_count"`
	NonPremiumCount        int                `json:"non_premium_count"`
	PremiumRatio           float64            `json:"premium_ratio"`
	DifficultyCounts       map[string]int     `json:"difficulty_counts"`
	DifficultyPercents     map[string]float64 `json:"difficulty_percents"`
	AcceptanceRateSummary  AcceptanceSummary  `json:"acceptance_rate_summary"`
	TagCount               int                `json:"distinct_tag_count"`
	ProblemsWithNoTags     int                `json:"problems_with_no_tags"`
	NoTagRatio             float64            `json:"no_tag_ratio"`
	AverageTagsPerProblem  float64            `json:"average_tags_per_problem"`
	TopTags                []TagFreq          `json:"top_tags"`
	SampleNoTagProblemIDs  []string           `json:"sample_no_tag_problem_ids"`
	GeneratedAt            string             `json:"generated_at"`
	IncludePremium         bool               `json:"include_premium"`
	BaseCost               float64            `json:"base_cost"`
	CostModel              string             `json:"cost_model"`
	CategoryHint           string             `json:"category_hint"`
	AcceptanceDataPoints   int                `json:"acceptance_data_points"`
	TagFilterConfig        TagFilterConfig    `json:"tag_filter_config"`
	TagFilterRemovedCounts TagFilterRemoved   `json:"tag_filter_removed_counts"`
}

type AcceptanceSummary struct {
	Min    float64 `json:"min"`
	P10    float64 `json:"p10"`
	P25    float64 `json:"p25"`
	Median float64 `json:"median"`
	P75    float64 `json:"p75"`
	P90    float64 `json:"p90"`
	Max    float64 `json:"max"`
	Mean   float64 `json:"mean"`
	StdDev float64 `json:"stddev"`
}

type TagFreq struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

type TagFilterConfig struct {
	MinTags          int    `json:"min_tags"`
	MaxTags          int    `json:"max_tags"`
	AllowedTagCounts string `json:"allowed_tag_counts"`
	ActiveAllowedSet bool   `json:"active_allowed_set"`
}

type TagFilterRemoved struct {
	Initial             int `json:"initial"`
	RemovedByAllowedSet int `json:"removed_by_allowed_set"`
	RemovedByMin        int `json:"removed_by_min"`
	RemovedByMax        int `json:"removed_by_max"`
	Final               int `json:"final"`
}

func describeDataset(cfg Config, problems []Problem, tf TagFilterStats) DatasetStats {
	uniqueSet := map[string]struct{}{}
	diffCounts := map[string]int{}
	tagFreq := map[string]int{}
	var totalTags int
	var premiumCount int
	var noTagCount int
	var acRates []float64
	for _, p := range problems {
		if _, ok := uniqueSet[p.ID]; ok {
			continue
		}
		uniqueSet[p.ID] = struct{}{}
		diffCounts[p.Difficulty]++
		if p.Premium {
			premiumCount++
		}
		if len(p.Tags) == 0 {
			noTagCount++
		}
		totalTags += len(p.Tags)
		for _, t := range p.Tags {
			tagFreq[t]++
		}
		if p.AcceptanceRate > 0 {
			acRates = append(acRates, p.AcceptanceRate)
		}
	}
	unique := len(uniqueSet)
	nonPremium := unique - premiumCount
	tagCount := len(tagFreq)
	var avgTags float64
	if unique > 0 {
		avgTags = float64(totalTags) / float64(unique)
	}
	sort.Float64s(acRates)
	as := summarizeAcceptance(acRates)
	type kv struct {
		k string
		v int
	}
	var pairs []kv
	for k, v := range tagFreq {
		pairs = append(pairs, kv{k, v})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].v == pairs[j].v {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v > pairs[j].v
	})
	topN := 25
	if len(pairs) < topN {
		topN = len(pairs)
	}
	var topTags []TagFreq
	for i := 0; i < topN; i++ {
		topTags = append(topTags, TagFreq{Tag: pairs[i].k, Count: pairs[i].v})
	}
	diffPerc := map[string]float64{}
	for k, v := range diffCounts {
		diffPerc[k] = percent(float64(v), float64(unique))
	}
	var sampleNoTag []string
	for _, p := range problems {
		if len(sampleNoTag) >= 10 {
			break
		}
		if len(p.Tags) == 0 {
			sampleNoTag = append(sampleNoTag, p.ID)
		}
	}
	return DatasetStats{
		TotalProblems:         len(problems),
		UniqueProblems:        unique,
		PremiumCount:          premiumCount,
		NonPremiumCount:       nonPremium,
		PremiumRatio:          ratio(float64(premiumCount), float64(unique)),
		DifficultyCounts:      diffCounts,
		DifficultyPercents:    diffPerc,
		AcceptanceRateSummary: as,
		TagCount:              tagCount,
		ProblemsWithNoTags:    noTagCount,
		NoTagRatio:            ratio(float64(noTagCount), float64(unique)),
		AverageTagsPerProblem: round4(avgTags),
		TopTags:               topTags,
		SampleNoTagProblemIDs: sampleNoTag,
		GeneratedAt:           time.Now().UTC().Format(time.RFC3339),
		IncludePremium:        cfg.IncludePremium,
		BaseCost:              cfg.BaseCost,
		CostModel:             cfg.CostModel,
		CategoryHint:          cfg.CategorySlug,
		AcceptanceDataPoints:  len(acRates),
		TagFilterConfig: TagFilterConfig{
			MinTags:          cfg.MinTags,
			MaxTags:          cfg.MaxTags,
			AllowedTagCounts: cfg.AllowedTagCounts,
			ActiveAllowedSet: cfg.allowedTagCountSet != nil,
		},
		TagFilterRemovedCounts: TagFilterRemoved{
			Initial:             tf.Initial,
			RemovedByAllowedSet: tf.RemovedByAllowedSet,
			RemovedByMin:        tf.RemovedByMin,
			RemovedByMax:        tf.RemovedByMax,
			Final:               tf.Final,
		},
	}
}

func summarizeAcceptance(vals []float64) AcceptanceSummary {
	if len(vals) == 0 {
		return AcceptanceSummary{}
	}
	n := len(vals)
	get := func(p float64) float64 {
		if n == 1 {
			return vals[0]
		}
		pos := p * float64(n-1)
		i := int(pos)
		if i >= n-1 {
			return vals[n-1]
		}
		f := pos - float64(i)
		return vals[i]*(1-f) + vals[i+1]*f
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	mean := sum / float64(n)
	var ss float64
	for _, v := range vals {
		d := v - mean
		ss += d * d
	}
	std := 0.0
	if n > 1 {
		std = math.Sqrt(ss / float64(n-1))
	}
	return AcceptanceSummary{
		Min:    round4(vals[0]),
		P10:    round4(get(0.10)),
		P25:    round4(get(0.25)),
		Median: round4(get(0.50)),
		P75:    round4(get(0.75)),
		P90:    round4(get(0.90)),
		Max:    round4(vals[n-1]),
		Mean:   round4(mean),
		StdDev: round4(std),
	}
}

// -------------- Output / Manifest --------------

func newManifest(schema string) *Manifest {
	return &Manifest{
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		SchemaVersion: schema,
		Entries:       []ManifestItem{},
	}
}
func emitTrial(cfg Config, trial TrialConfig, manifest *Manifest, stream io.Writer) error {
	raw, err := json.Marshal(trial)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	item := ManifestItem{
		FileName:     trial.TrialID + ".json",
		SHA256:       hex.EncodeToString(sum[:]),
		TrialID:      trial.TrialID,
		ProblemCount: len(trial.ProblemOrder),
		AgentCount:   len(trial.Agents),
		RandomSeed:   trial.RandomSeed,
	}
	manifest.Entries = append(manifest.Entries, item)
	if cfg.JSONL && stream != nil {
		_, err = fmt.Fprintf(stream, "%s\n", string(raw))
		return err
	}
	if cfg.OutputDir == "" {
		pretty, _ := json.MarshalIndent(trial, "", "  ")
		fmt.Println(string(pretty))
		return nil
	}
	return writeFileAtomic(filepath.Join(cfg.OutputDir, item.FileName), prettyJSON(trial))
}
func finalizeManifest(cfg Config, manifest *Manifest, stream io.Writer) error {
	if cfg.JSONL && (cfg.OutputDir == "" || filepath.Ext(cfg.OutputDir) == ".jsonl") {
		if cfg.OutputDir != "" {
			return writeFileAtomic(cfg.OutputDir+".manifest.json", prettyJSON(manifest))
		}
		return nil
	}
	if cfg.OutputDir == "" {
		return nil
	}
	return writeFileAtomic(filepath.Join(cfg.OutputDir, "manifest.json"), prettyJSON(manifest))
}
func prettyJSON(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return b
}
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// -------------- Problem-Level Cost Aggregation (avg) --------------

func computeProblemCostAvg(cfg Config, agent AgentProfile, p Problem) float64 {
	if len(p.Tags) == 0 {
		dm := difficultyMultiplier[p.Difficulty]
		if dm == 0 {
			dm = 1.0
		}
		return round4(cfg.BaseCost * dm)
	}
	sum := 0.0
	count := 0
	for _, t := range p.Tags {
		if c, ok := agent.CostByTag[t]; ok {
			sum += c
			count++
		}
	}
	if count == 0 {
		dm := difficultyMultiplier[p.Difficulty]
		if dm == 0 {
			dm = 1.0
		}
		return round4(cfg.BaseCost * dm)
	}
	return round4(sum / float64(count))
}

// -------------- Helpers --------------

func clamp(minV, maxV, v float64) float64 {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// RESTORED HELPERS (were missing in v2.5.0)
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

func uniqueIDs(problems []Problem) []string {
	seen := map[string]struct{}{}
	out := []Problem{}
	for _, p := range problems {
		if _, ok := seen[p.ID]; ok {
			continue
		}
		seen[p.ID] = struct{}{}
		out = append(out, p)
	}
	ids := make([]string, 0, len(out))
	for _, p := range out {
		ids = append(ids, p.ID)
	}
	return ids
}

// --- small config helpers for paired mode ---
func cfgWithOutDir(base Config, out string) Config {
	c := base
	c.OutputDir = out
	return c
}

func emitPairedTrial(
	baseCfg Config,
	tIdx int,
	manifestBase, manifestIntv *Manifest,
	sampled []Problem,
	assignments [][]Problem,
	allTags []string,
	avgDatasetAR float64, tagAvgAR, tagAvgDiff map[string]float64,
	usedLiveFetch bool,
	sampleMeta SamplingMeta,
) error {
	trialSeed := baseCfg.Seed + int64(tIdx)

	// Specialization behavior in paired mode:
	// - If baseCfg.Specialist == false:
	//     baselineSpecialist = false, interventionSpecialist = false  (SimB)
	// - If baseCfg.Specialist == true:
	//     baselineSpecialist = false, interventionSpecialist = true   (SimC)
	baselineSpecialist := false
	interventionSpecialist := false
	if baseCfg.Specialist {
		interventionSpecialist = true
	}

	// Build agent sets using the chosen specialization modes
	baselineAgents := generateAgentsWithMode(
		trialSeed, baseCfg, baselineSpecialist,
		allTags, avgDatasetAR, tagAvgAR, tagAvgDiff,
	)
	intervAgents := generateAgentsWithMode(
		trialSeed, baseCfg, interventionSpecialist,
		allTags, avgDatasetAR, tagAvgAR, tagAvgDiff,
	)

	// Attach assigned problems + per-problem cost
	problemCostEnabled := baseCfg.ProblemCostAgg == "avg"

	for ai := range baselineAgents {
		aps := make([]Problem, 0, len(assignments[ai]))
		for _, prob := range assignments[ai] {
			cp := prob
			if problemCostEnabled {
				cp.ProblemCost = computeProblemCostAvg(baseCfg, baselineAgents[ai], prob)
			}
			aps = append(aps, cp)
		}
		baselineAgents[ai].AssignedProblems = aps
	}

	for ai := range intervAgents {
		aps := make([]Problem, 0, len(assignments[ai]))
		for _, prob := range assignments[ai] {
			cp := prob
			if problemCostEnabled {
				cp.ProblemCost = computeProblemCostAvg(baseCfg, intervAgents[ai], prob)
			}
			aps = append(aps, cp)
		}
		intervAgents[ai].AssignedProblems = aps
	}

	// Common order + stats
	order := make([]string, len(sampled))
	for i, p := range sampled {
		order[i] = p.ID
	}

	var statsBlock *Stats
	if baseCfg.EmitStats {
		s := computeStats(sampled)
		statsBlock = &s
	}

	trialID := fmt.Sprintf("trial_%03d", tIdx)

	tBase := TrialConfig{
		TrialID:      trialID,
		RandomSeed:   trialSeed,
		Agents:       baselineAgents,
		ProblemOrder: order,
		Meta: MetaBlock{
			SchemaVersion:         baseCfg.SchemaVersion,
			SourceProblemsFile:    baseCfg.ProblemsFile,
			UsedLiveFetch:         usedLiveFetch, // <-- THIS is the fix
			SpecialistMode:        baselineSpecialist,
			CostModel:             baseCfg.CostModel,
			GenerationTimestamp:   time.Now().UTC().Format(time.RFC3339),
			TotalUniqueSampled:    len(uniqueIDs(sampled)),
			AverageAcceptance:     round4(avgDatasetAR),
			ProblemCostEnabled:    problemCostEnabled,
			ProblemCostAggregator: baseCfg.ProblemCostAgg,
		},
		Stats:        statsBlock,
		SamplingMeta: sampleMeta,
	}

	tIntv := tBase
	tIntv.Agents = intervAgents
	tIntv.Meta.SpecialistMode = interventionSpecialist

	// Emit to subdirs
	cfgBase := cfgWithOutDir(baseCfg, filepath.Join(baseCfg.OutputDir, "baseline"))
	cfgIntv := cfgWithOutDir(baseCfg, filepath.Join(baseCfg.OutputDir, "intervention"))

	if err := os.MkdirAll(cfgBase.OutputDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(cfgIntv.OutputDir, 0o755); err != nil {
		return err
	}

	if err := emitTrial(cfgBase, tBase, manifestBase, nil); err != nil {
		return err
	}
	if err := emitTrial(cfgIntv, tIntv, manifestIntv, nil); err != nil {
		return err
	}
	return nil
}

// -------------- Flag Parsing ----------------

func parseFlags(rawArgs []string) Config {
	cfg := defaultConfig()
	fs := flag.NewFlagSet("sdge", flag.ExitOnError)

	fs.StringVar(&cfg.ConfigFile, "config", cfg.ConfigFile, "Optional config file (YAML/JSON).")
	fs.IntVar(&cfg.Agents, "agents", cfg.Agents, "Number of agents.")
	fs.IntVar(&cfg.ProblemsPerTrial, "problems", cfg.ProblemsPerTrial, "Problems per trial.")
	fs.IntVar(&cfg.Trials, "trials", cfg.Trials, "Number of trials.")
	fs.Int64Var(&cfg.Seed, "seed", cfg.Seed, "Base RNG seed.")
	fs.StringVar(&cfg.ProblemsFile, "problems-file", cfg.ProblemsFile, "Problems JSON cache file path.")
	fs.StringVar(&cfg.OutputDir, "output-dir", cfg.OutputDir, "Directory for trial JSON (or .jsonl file); leave empty to print to stdout.")
	fs.BoolVar(&cfg.Specialist, "specialist", cfg.Specialist, "Enable specialist agents.")
	fs.IntVar(&cfg.SpecTagsPerAgent, "spec-tags", cfg.SpecTagsPerAgent, "Specialization tags per specialist agent.")
	fs.Float64Var(&cfg.MinAccuracy, "min-acc", cfg.MinAccuracy, "Minimum accuracy bound.")
	fs.Float64Var(&cfg.MaxAccuracy, "max-acc", cfg.MaxAccuracy, "Maximum accuracy bound.")
	fs.Float64Var(&cfg.BaseCost, "base-cost", cfg.BaseCost, "Base cost (C_base) for cost model.")
	fs.Float64Var(&cfg.MaxTagSampleRatio, "max-tag-sample-ratio", cfg.MaxTagSampleRatio, "Max fraction of sample for any single tag.")
	fs.BoolVar(&cfg.AllowDuplicates, "allow-duplicates", cfg.AllowDuplicates, "Allow duplicate problems inside a trial sample.")
	fs.BoolVar(&cfg.JSONL, "jsonl", cfg.JSONL, "Emit JSON Lines (stdout or .jsonl path).")
	fs.StringVar(&cfg.SchemaVersion, "schema-version", cfg.SchemaVersion, "Schema version metadata.")
	fs.BoolVar(&cfg.EmitStats, "emit-stats", cfg.EmitStats, "Include stats block in trial output.")
	fs.StringVar(&cfg.CostModel, "cost-model", cfg.CostModel, "Cost model (only 'simple').")

	fs.BoolVar(&cfg.Fetch, "fetch", cfg.Fetch, "Fetch dataset (if cache missing) or refresh with -force-fetch.")
	fs.BoolVar(&cfg.FetchOnly, "fetch-only", cfg.FetchOnly, "Fetch (apply filters) and write problems file ONLY; do not generate trials.")
	fs.BoolVar(&cfg.ForceFetch, "force-fetch", cfg.ForceFetch, "Force refetch ignoring existing cache.")
	fs.StringVar(&cfg.LeetCodeEndpoint, "leetcode-endpoint", cfg.LeetCodeEndpoint, "LeetCode GraphQL endpoint.")
	fs.StringVar(&cfg.LeetCodeSession, "leetcode-session", cfg.LeetCodeSession, "LEETCODE_SESSION cookie value (or env).")
	fs.StringVar(&cfg.LeetCodeCSRF, "leetcode-csrf", cfg.LeetCodeCSRF, "csrftoken cookie value (or env).")
	fs.IntVar(&cfg.FetchPageSize, "fetch-page-size", cfg.FetchPageSize, "Fetch page size (<=100).")
	fs.IntVar(&cfg.FetchLimit, "fetch-limit", cfg.FetchLimit, "Limit number of fetched problems (0=all).")
	fs.BoolVar(&cfg.FetchWriteBack, "fetch-write-back", cfg.FetchWriteBack, "Write fetched problem list to cache file.")
	fs.BoolVar(&cfg.FetchTags, "fetch-tags", cfg.FetchTags, "Fetch problem topic tags.")
	fs.StringVar(&cfg.CategorySlug, "category-slug", cfg.CategorySlug, "Primary category slug to try first.")
	fs.StringVar(&cfg.CategorySlugsList, "category-slugs", cfg.CategorySlugsList, "Comma-separated category slugs to attempt in order.")
	fs.BoolVar(&cfg.AcceptEmptyFetch, "accept-empty-fetch", cfg.AcceptEmptyFetch, "Allow continuing with empty dataset after fetch failure.")
	fs.BoolVar(&cfg.DebugFetch, "debug-fetch", cfg.DebugFetch, "Print truncated first page raw response.")
	fs.BoolVar(&cfg.IncludePremium, "include-premium", cfg.IncludePremium, "Include premium (paid) problems.")
	fs.BoolVar(&cfg.DatasetStats, "dataset-stats", cfg.DatasetStats, "Print dataset descriptive stats (after filters) and exit.")

	fs.IntVar(&cfg.MinTags, "min-tags", cfg.MinTags, "Keep problems with >= this many tags (ignored if --allowed-tag-counts).")
	fs.IntVar(&cfg.MaxTags, "max-tags", cfg.MaxTags, "Keep problems with <= this many tags (0 = no upper bound; ignored if --allowed-tag-counts).")
	fs.StringVar(&cfg.AllowedTagCounts, "allowed-tag-counts", cfg.AllowedTagCounts, "Comma-separated exact tag counts to allow (overrides min/max).")

	fs.StringVar(&cfg.ProblemCostAgg, "problem-cost-agg", cfg.ProblemCostAgg, "Problem-level cost aggregation method (currently only 'avg').")

	// NEW: paired output switch
	fs.BoolVar(&cfg.Paired, "paired", cfg.Paired, "Emit both baseline and intervention under <output-dir>/{baseline,intervention} using identical sampling/order.")

	showVersion := fs.Bool("version", false, "Print version and exit.")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "SDGE v2.6.0\n\nUSAGE:\n  sdge [flags]\n\nMODES:\n  Fetch only:          -fetch (alone) OR -fetch -fetch-only\n  Dataset stats only:  -dataset-stats (optionally with -fetch / filters)\n  Trial generation:    supply sampling/agent flags (e.g. -trials, -problems)\n  Paired emission:     add --paired to emit baseline+intervention together\n\nKEY EXAMPLES:\n  Fetch only:                 sdge -fetch\n  Fetch + stats:              sdge -fetch --dataset-stats\n  Generate trials:            sdge -trials 3 -problems 60 -agents 20 -output-dir out\n  Specialist mode:            sdge -specialist -spec-tags 3 -trials 2 -problems 50 -agents 10 -output-dir out\n  Paired emission:            sdge --paired -trials 1 -problems 400 -agents 40 -seed 1111 -specialist -spec-tags 2 -output-dir ./data/showcaseA\n  Problem-level costs (avg):  (default) included as problem_cost\n\nFLAGS:\n")
		fs.PrintDefaults()
	}

	_ = fs.Parse(rawArgs)

	if *showVersion {
		fmt.Println(versionString)
		os.Exit(0)
	}

	if cfg.OutputDir != "" && filepath.Ext(cfg.OutputDir) == ".jsonl" {
		cfg.JSONL = true
	}

	if cfg.ConfigFile != "" {
		fileCfg, err := loadConfigFile(cfg.ConfigFile)
		if err != nil {
			fatalf("config load: %v", err)
		}
		base := defaultConfig()
		mergeConfig(&base, fileCfg)
		mergeConfig(&base, cfg)
		cfg = base
	}

	if cfg.LeetCodeSession == "" {
		if v := os.Getenv("LEETCODE_SESSION"); v != "" {
			cfg.LeetCodeSession = v
		}
	}
	if cfg.LeetCodeCSRF == "" {
		if v := os.Getenv("LEETCODE_CSRF_TOKEN"); v != "" {
			cfg.LeetCodeCSRF = v
		} else if v2 := os.Getenv("CSRFTOKEN"); v2 != "" {
			cfg.LeetCodeCSRF = v2
		}
	}

	return cfg
}

func userRequestedGeneration(rawArgs []string) bool {
	genPrefixes := []string{
		"-trials", "-problems", "-agents", "-output-dir", "-jsonl",
		"-specialist", "-spec-tags", "-allow-duplicates", "-cost-model",
		"-base-cost", "--paired",
	}
	for _, a := range rawArgs {
		for _, p := range genPrefixes {
			if a == p || strings.HasPrefix(a, p+"=") {
				return true
			}
		}
	}
	return false
}

// -------------- Main --------------

var versionString = "sdge-simplified/2.6.0"

func main() {
	rawArgs := os.Args[1:]
	cfg := parseFlags(rawArgs)

	if cfg.Fetch && !cfg.FetchOnly && !cfg.DatasetStats && !userRequestedGeneration(rawArgs) {
		fmt.Fprintf(os.Stderr, "[sdge] INFO: Detected only '-fetch' (no generation flags) -> implicit fetch-only mode.\n")
		cfg.FetchOnly = true
	}

	if err := cfg.Validate(); err != nil {
		fatalf("invalid configuration: %v", err)
	}

	start := time.Now()
	fmt.Fprintf(os.Stderr, "[sdge] version=%s mode=%s problem_cost_agg=%s paired=%v\n", versionString, modeLabel(cfg), cfg.ProblemCostAgg, cfg.Paired)

	var problems []Problem
	var usedFetch bool
	cacheExists := false
	if !cfg.ForceFetch {
		if _, err := os.Stat(cfg.ProblemsFile); err == nil {
			cacheExists = true
		}
	}

	if cfg.Fetch && (cfg.ForceFetch || !cacheExists) {
		fmt.Fprintf(os.Stderr, "[sdge] fetching dataset (force=%v cacheExists=%v)\n", cfg.ForceFetch, cacheExists)
		fetched, err := fetchLeetCodeProblems(cfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[sdge] fetch failed: %v\n", err)
			if !cfg.AcceptEmptyFetch {
				if cacheExists {
					fmt.Fprintf(os.Stderr, "[sdge] falling back to existing cache %s\n", cfg.ProblemsFile)
					p, err2 := loadProblems(cfg.ProblemsFile)
					if err2 != nil {
						fatalf("fallback cache load failed: %v", err2)
					}
					problems = p
				} else if !cfg.FetchOnly && !cfg.DatasetStats {
					fmt.Fprintf(os.Stderr, "HINTS:\n - Provide LEETCODE_SESSION.\n - Try --category-slugs \"algorithms,all,\".\n - Lower page size: --fetch-page-size 20.\n - Use --debug-fetch.\n - Or --accept-empty-fetch to proceed.\n")
					fatalf("no cache and fetch failed")
				}
			} else {
				fmt.Fprintf(os.Stderr, "[sdge] continuing with empty dataset (--accept-empty-fetch)\n")
			}
		} else {
			usedFetch = true
			problems = fetched
			if cfg.FetchWriteBack && len(problems) > 0 {
				data, _ := json.MarshalIndent(problems, "", "  ")
				if err := os.WriteFile(cfg.ProblemsFile, data, 0o644); err != nil {
					fmt.Fprintf(os.Stderr, "[sdge] cache write error: %v\n", err)
				} else {
					fmt.Fprintf(os.Stderr, "[sdge] wrote cache: %s\n", cfg.ProblemsFile)
				}
			} else if cfg.FetchWriteBack && len(problems) == 0 {
				fmt.Fprintf(os.Stderr, "[sdge] NOTE: zero problems fetched; cache not updated.\n")
			}
		}
	} else if cfg.Fetch {
		p, err := loadProblems(cfg.ProblemsFile)
		if err != nil {
			fatalf("load problems: %v", err)
		}
		problems = p
	} else {
		p, err := loadProblems(cfg.ProblemsFile)
		if err != nil {
			fatalf("load problems: %v", err)
		}
		problems = p
	}

	fmt.Fprintf(os.Stderr, "[sdge] loaded problems=%d\n", len(problems))
	problems = dedupeProblems(problems)
	fmt.Fprintf(os.Stderr, "[sdge] unique problems=%d\n", len(problems))

	filteredProblems, tagFilterStats := filterByTagCounts(&cfg, problems)
	if tagFilterStats.Final != tagFilterStats.Initial {
		fmt.Fprintf(os.Stderr, "[tags] filtering: initial=%d allowedSetRemoved=%d minRemoved=%d maxRemoved=%d final=%d\n",
			tagFilterStats.Initial, tagFilterStats.RemovedByAllowedSet, tagFilterStats.RemovedByMin, tagFilterStats.RemovedByMax, tagFilterStats.Final)
	}
	problems = filteredProblems

	if cfg.FetchOnly {
		fmt.Fprintf(os.Stderr, "[sdge] fetch-only complete problems=%d (after filtering). File: %s\n", len(problems), cfg.ProblemsFile)
		return
	}

	if cfg.DatasetStats {
		stats := describeDataset(cfg, problems, tagFilterStats)
		out, _ := json.MarshalIndent(stats, "", "  ")
		fmt.Println(string(out))
		return
	}

	if len(problems) == 0 && !cfg.AcceptEmptyFetch {
		fatalf("no problems available for sampling (relax filters or use --accept-empty-fetch)")
	}

	assignDefaultRewards(problems)
	allTags := getAllTags(problems)
	fmt.Fprintf(os.Stderr, "[sdge] distinct tags=%d\n", len(allTags))
	if !cfg.AllowDuplicates && cfg.ProblemsPerTrial > len(problems) && len(problems) > 0 {
		fmt.Fprintf(os.Stderr, "[sdge] WARNING: requested problems (%d) > available (%d); truncating sample size.\n",
			cfg.ProblemsPerTrial, len(problems))
	}

	avgDatasetAR, tagAvgAR, tagAvgDiff := computeTagAverages(problems)
	fmt.Fprintf(os.Stderr, "[sdge] dataset average acceptance=%.4f\n", avgDatasetAR)

	var jsonlWriter io.Writer
	var jsonlCloser io.Closer
	if cfg.JSONL {
		if cfg.OutputDir == "" {
			jsonlWriter = os.Stdout
		} else {
			if filepath.Ext(cfg.OutputDir) != ".jsonl" {
				fatalf("when using -jsonl the output path must end with .jsonl")
			}
			f, err := os.Create(cfg.OutputDir)
			if err != nil {
				fatalf("create jsonl file: %v", err)
			}
			jsonlWriter = f
			jsonlCloser = f
			defer jsonlCloser.Close()
		}
	} else if cfg.OutputDir != "" {
		if err := os.MkdirAll(cfg.OutputDir, 0o755); err != nil {
			fatalf("mkdir output: %v", err)
		}
	}

	manifest := newManifest(cfg.SchemaVersion)
	sampler := ProportionalStratifiedSampler{
		MaxTagSampleRatio: cfg.MaxTagSampleRatio,
		AllowDuplicates:   cfg.AllowDuplicates,
	}

	// ---------- NEW: Paired emission branch ----------
	if cfg.Paired {
		// Prepare subdir manifests
		baseDir := filepath.Join(cfg.OutputDir, "baseline")
		intvDir := filepath.Join(cfg.OutputDir, "intervention")
		if err := os.MkdirAll(baseDir, 0o755); err != nil {
			fatalf("mkdir baseline: %v", err)
		}
		if err := os.MkdirAll(intvDir, 0o755); err != nil {
			fatalf("mkdir intervention: %v", err)
		}

		manifestBase := newManifest(cfg.SchemaVersion)
		manifestIntv := newManifest(cfg.SchemaVersion)

		for tIdx := 1; tIdx <= cfg.Trials; tIdx++ {
			trialSeed := cfg.Seed + int64(tIdx)

			// Sample ONCE per trial
			var sampled []Problem
			var sampleMeta SamplingMeta
			if len(problems) == 0 {
				sampled = []Problem{}
				sampleMeta = SamplingMeta{TotalAvailable: 0, TagCaps: map[string]int{}, DifficultyTargets: map[string]int{}}
			} else {
				var err error
				sampled, sampleMeta, err = sampler.Sample(trialSeed, problems, cfg.ProblemsPerTrial)
				if err != nil {
					fatalf("sampling trial %d: %v", tIdx, err)
				}
				rng := rand.New(rand.NewSource(trialSeed))
				rng.Shuffle(len(sampled), func(i, j int) { sampled[i], sampled[j] = sampled[j], sampled[i] })
			}

			// Identical assignment for both
			assignments := assignRoundRobin(sampled, cfg.Agents)

			if err := emitPairedTrial(cfg, tIdx, manifestBase, manifestIntv, sampled, assignments, allTags, avgDatasetAR, tagAvgAR, tagAvgDiff, usedFetch, sampleMeta); err != nil {
				fatalf("emit paired trial %d: %v", tIdx, err)
			}
		}

		// finalize both manifests
		if err := writeFileAtomic(filepath.Join(baseDir, "manifest.json"), prettyJSON(manifestBase)); err != nil {
			fatalf("finalize baseline manifest: %v", err)
		}
		if err := writeFileAtomic(filepath.Join(intvDir, "manifest.json"), prettyJSON(manifestIntv)); err != nil {
			fatalf("finalize intervention manifest: %v", err)
		}

		fmt.Fprintf(os.Stderr, "[sdge] complete paired trials=%d elapsed=%s\n", cfg.Trials, time.Since(start).Truncate(time.Millisecond))
		return
	}

	// ---------- Original single-mode path ----------
	for tIdx := 1; tIdx <= cfg.Trials; tIdx++ {
		trialSeed := cfg.Seed + int64(tIdx)
		var sampled []Problem
		var sampleMeta SamplingMeta
		var err error
		if len(problems) == 0 {
			sampled = []Problem{}
			sampleMeta = SamplingMeta{TotalAvailable: 0, TagCaps: map[string]int{}, DifficultyTargets: map[string]int{}}
		} else {
			sampled, sampleMeta, err = sampler.Sample(trialSeed, problems, cfg.ProblemsPerTrial)
			if err != nil {
				fatalf("sampling trial %d: %v", tIdx, err)
			}
			rng := rand.New(rand.NewSource(trialSeed))
			rng.Shuffle(len(sampled), func(i, j int) { sampled[i], sampled[j] = sampled[j], sampled[i] })
		}

		assignments := assignRoundRobin(sampled, cfg.Agents)
		agentProfiles := generateAgents(trialSeed, cfg, allTags, avgDatasetAR, tagAvgAR, tagAvgDiff)

		problemCostEnabled := cfg.ProblemCostAgg == "avg"
		for ai := range agentProfiles {
			agentAssignments := assignments[ai]
			withCosts := make([]Problem, 0, len(agentAssignments))
			for _, prob := range agentAssignments {
				cp := prob
				if problemCostEnabled {
					cp.ProblemCost = computeProblemCostAvg(cfg, agentProfiles[ai], prob)
				}
				withCosts = append(withCosts, cp)
			}
			agentProfiles[ai].AssignedProblems = withCosts
		}

		var statsBlock *Stats
		if cfg.EmitStats {
			s := computeStats(sampled)
			statsBlock = &s
		}
		order := make([]string, len(sampled))
		for i, p := range sampled {
			order[i] = p.ID
		}

		trial := TrialConfig{
			TrialID:      fmt.Sprintf("trial_%03d", tIdx),
			RandomSeed:   trialSeed,
			Agents:       agentProfiles,
			ProblemOrder: order,
			Meta: MetaBlock{
				SchemaVersion:         cfg.SchemaVersion,
				SourceProblemsFile:    cfg.ProblemsFile,
				UsedLiveFetch:         usedFetch,
				SpecialistMode:        cfg.Specialist,
				CostModel:             cfg.CostModel,
				GenerationTimestamp:   time.Now().UTC().Format(time.RFC3339),
				TotalUniqueSampled:    len(uniqueIDs(sampled)),
				AverageAcceptance:     round4(avgDatasetAR),
				ProblemCostEnabled:    problemCostEnabled,
				ProblemCostAggregator: cfg.ProblemCostAgg,
			},
			Stats:        statsBlock,
			SamplingMeta: sampleMeta,
		}

		if err := emitTrial(cfg, trial, manifest, jsonlWriter); err != nil {
			fatalf("emit trial %d: %v", tIdx, err)
		}
		if !cfg.JSONL && cfg.OutputDir != "" {
			fmt.Fprintf(os.Stderr, "[sdge] wrote %s/%s.json\n", cfg.OutputDir, trial.TrialID)
		}
	}

	if err := finalizeManifest(cfg, manifest, jsonlWriter); err != nil {
		fatalf("finalize manifest: %v", err)
	}

	fmt.Fprintf(os.Stderr, "[sdge] complete trials=%d elapsed=%s\n", cfg.Trials, time.Since(start).Truncate(time.Millisecond))
}

func modeLabel(cfg Config) string {
	if cfg.FetchOnly {
		return "fetch-only"
	}
	if cfg.DatasetStats {
		return "dataset-stats"
	}
	if cfg.Fetch {
		return "fetch+generate"
	}
	return "generate-from-cache"
}

func fatalf(msg string, args ...any) {
	fmt.Fprintf(os.Stderr, "ERROR: "+msg+"\n", args...)
	os.Exit(1)
}
