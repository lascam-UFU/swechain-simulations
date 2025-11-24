package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/looplab/fsm"
)

type AgentConfig struct {
	Initial string      `json:"initial_state"`
	States  []StateSpec `json:"states"`
}

type StateSpec struct {
	Name    string  `json:"name"`
	Prompts Prompts `json:"prompts"`
}

type Prompts struct {
	NextState NextStatePrompt `json:"next_state"`
}

type NextStatePrompt struct {
	Allowed  []string `json:"allowed"`
	Fallback string   `json:"fallback"`
}

func main() {
	spec := flag.String("spec", "config/agent.json", "Path to agent spec JSON")
	out := flag.String("o", "", "Output file (.dot or .pdf). If empty, prints DOT to stdout.")
	mode := flag.String("mode", "events", "Visualization mode: events (fully connected, like runtime) | allowed (use prompts.next_state.allowed)")
	includeFallback := flag.Bool("include-fallback", true, "In allowed mode, include fallback edges as events")
	flag.Parse()

	cfg, err := loadConfig(*spec)
	if err != nil {
		fail("load spec: %v", err)
	}
	if strings.TrimSpace(cfg.Initial) == "" {
		fail("initial_state is empty in %s", *spec)
	}
	if len(cfg.States) == 0 {
		fail("no states in %s", *spec)
	}

	stateNames := make([]string, 0, len(cfg.States))
	for _, s := range cfg.States {
		stateNames = append(stateNames, s.Name)
	}
	sort.Strings(stateNames)

	var events []fsm.EventDesc
	switch strings.ToLower(*mode) {
	case "events":
		// Fully connected: same as swechain_agent.go runtime
		for _, dst := range stateNames {
			events = append(events, fsm.EventDesc{
				Name: "to_" + dst,
				Src:  append([]string{}, stateNames...),
				Dst:  dst,
			})
		}
	case "allowed":
		// Allowed-only: edges only if listed in prompts.next_state.allowed
		byName := map[string]StateSpec{}
		for _, s := range cfg.States {
			byName[s.Name] = s
		}
		for _, src := range stateNames {
			s := byName[src]
			seen := map[string]struct{}{}
			for _, dst := range s.Prompts.NextState.Allowed {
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
			if *includeFallback {
				fb := strings.TrimSpace(s.Prompts.NextState.Fallback)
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
		fail("unknown -mode=%q (use events | allowed)", *mode)
	}

	m := fsm.NewFSM(cfg.Initial, events, fsm.Callbacks{})
	dot := fsm.Visualize(m)

	if *out == "" {
		fmt.Print(dot)
		return
	}
	lower := strings.ToLower(*out)
	switch {
	case strings.HasSuffix(lower, ".dot"):
		if err := os.WriteFile(*out, []byte(dot), 0o644); err != nil {
			fail("write dot: %v", err)
		}
		fmt.Printf("DOT written to %s\n", *out)
	case strings.HasSuffix(lower, ".pdf"):
		if err := renderPDF(dot, *out); err != nil {
			fail("render pdf: %v", err)
		}
		fmt.Printf("PDF written to %s\n", *out)
	default:
		fail("unknown output extension (use .dot or .pdf): %s", *out)
	}
}

func loadConfig(path string) (AgentConfig, error) {
	var cfg AgentConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func renderPDF(dot, out string) error {
	cmd := exec.Command("dot", "-Tpdf", "-o", out)
	cmd.Stdin = strings.NewReader(dot)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(1)
}
