// trial.go
//
// Runs many swechain_agent processes in parallel for a fixed duration.
// Passes -spec, -trial, -db, and -agent-data to each agent.
// Streams stdout/stderr line-by-line with per-agent prefixes.
//
// Trial file schema (minimal):
// {
//   "agents": [
//     {
//       "agent_id": "agent_101",
//       "spec": "./config/agent.json",        // optional (overrides global -spec)
//       "trial": "./trials/001",              // optional (overrides global -trial)
//       "db": "./runs/state/agent_101.bbolt", // optional (overrides -dbdir default)
//       ... // anything else you want to include is passed via -agent-data
//     },
//     ...
//   ]
// }

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/log"
)

type Trial struct {
	Agents []json.RawMessage `json:"agents"`
}

// Optional per-agent launch hints (all fields optional except agent_id).
type AgentHeader struct {
	AgentID string `json:"agent_id"`
	Spec    string `json:"spec,omitempty"`
	Trial   string `json:"trial,omitempty"`
	DB      string `json:"db,omitempty"`
}

// --- helpers ---------------------------------------------------------------

func compactOneLine(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}

func stream(r io.Reader, l *log.Logger, wg *sync.WaitGroup) {
	defer wg.Done()
	sc := bufio.NewScanner(r)
	// allow very long lines from agent logs
	const maxLine = 2 * 1024 * 1024
	buf := make([]byte, 64*1024)
	sc.Buffer(buf, maxLine)
	for sc.Scan() {
		l.Info(sc.Text())
	}
	if err := sc.Err(); err != nil {
		l.Warn("stream error", "err", err)
	}
}

// --- per-agent runner ------------------------------------------------------

func runOneAgent(
	ctx context.Context,
	agent json.RawMessage,
	root *log.Logger,
	wg *sync.WaitGroup,
	agentBin, defaultSpec, defaultTrial, dbDir, extraArgs string,
) {
	defer wg.Done()

	oneLine := compactOneLine(agent)

	// Peek header to get id / per-agent overrides
	var hdr AgentHeader
	if err := json.Unmarshal([]byte(oneLine), &hdr); err != nil || strings.TrimSpace(hdr.AgentID) == "" {
		root.Warn("skipping agent: missing agent_id", "err", err)
		return
	}

	// Resolve flags with per-agent overrides or global defaults
	spec := firstNonEmpty(hdr.Spec, defaultSpec)
	trialDir := firstNonEmpty(hdr.Trial, defaultTrial)
	dbPath := hdr.DB
	if dbPath == "" {
		if strings.TrimSpace(dbDir) == "" {
			dbDir = "."
		}
		_ = os.MkdirAll(dbDir, 0o755)
		dbPath = filepath.Join(dbDir, fmt.Sprintf("%s.bbolt", sanitize(hdr.AgentID)))
	}

	// Loggers for this process
	lo := log.NewWithOptions(os.Stderr, log.Options{ReportTimestamp: true, TimeFormat: time.Kitchen})
	le := log.NewWithOptions(os.Stderr, log.Options{ReportTimestamp: true, TimeFormat: time.Kitchen})
	lo.SetPrefix(fmt.Sprintf("AGENT %s OUT", hdr.AgentID))
	le.SetPrefix(fmt.Sprintf("AGENT %s ERR", hdr.AgentID))

	// Build args
	args := []string{
		"-agent", hdr.AgentID,
		"-spec", spec,
		"-trial", trialDir,
		"-db", dbPath,
		"-agent-data", oneLine,
	}
	if strings.TrimSpace(extraArgs) != "" {
		args = append(args, strings.Fields(extraArgs)...)
	}

	cmd := exec.CommandContext(ctx, agentBin, args...)
	// Hint to the agent that a supervisor is prefixing logs
	cmd.Env = append(os.Environ(), "SWECHAIN_PREFIXED_BY_TRIAL=1")

	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()

	lo.Info("starting", "bin", agentBin, "args", args)

	if err := cmd.Start(); err != nil {
		le.Error("start error", "err", err)
		return
	}

	var lwg sync.WaitGroup
	lwg.Add(2)
	go stream(stdout, lo, &lwg)
	go stream(stderr, le, &lwg)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		lwg.Wait()
		if err != nil {
			le.Error("exited with error", "err", err)
		} else {
			lo.Info("exited")
		}
	case <-ctx.Done():
		// graceful shutdown
		le.Warn("cancel received, sending SIGTERM...")
		_ = cmd.Process.Signal(syscall.SIGTERM)

		select {
		case err := <-done:
			lwg.Wait()
			if err != nil {
				le.Warn("stopped after SIGTERM", "exit", err)
			} else {
				lo.Info("stopped after SIGTERM")
			}
		case <-time.After(10 * time.Second):
			le.Warn("still running after grace, sending SIGKILL...")
			_ = cmd.Process.Kill()
			<-done
			lwg.Wait()
			le.Warn("killed (SIGKILL after grace)")
		}
	}
}

// --- main ------------------------------------------------------------------

func main() {
	// Supervisor flags (global defaults; per-agent JSON can override spec/trial/db)
	minutes := flag.Int("minutes", 30, "how long to run the trial (in minutes)")
	agentBin := flag.String("agent-bin", "./bin/swechain_agent", "path to swechain_agent binary")
	spec := flag.String("spec", "./config/agent.json", "default path to agent.json for all agents")
	trialDir := flag.String("trial", "./trials/001", "default trial directory passed to agents")
	dbDir := flag.String("dbdir", "./runs/state", "directory for per-agent .bbolt files (used if agent JSON has no db)")
	extra := flag.String("agent-extra", "", "extra args appended to each agent invocation (space-separated)")
	flag.Parse()

	if flag.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: bin/trial [flags] path/to/trial.json")
		flag.PrintDefaults()
		os.Exit(2)
	}
	trialPath := flag.Arg(0)

	root := log.NewWithOptions(os.Stderr, log.Options{ReportTimestamp: true, TimeFormat: time.Kitchen})
	root.SetPrefix("TRIAL")

	f, err := os.Open(trialPath)
	if err != nil {
		root.Fatal("open trial file", "err", err, "path", trialPath)
	}
	defer f.Close()

	var trial Trial
	if err := json.NewDecoder(f).Decode(&trial); err != nil {
		root.Fatal("decode trial json", "err", err)
	}
	if len(trial.Agents) == 0 {
		root.Fatal("no agents found in trial", "path", trialPath)
	}

	root.Info("starting", "agents", len(trial.Agents), "minutes", *minutes)

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*minutes)*time.Minute)
	defer cancel()

	// Handle Ctrl-C / SIGTERM to cancel the context
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case sig := <-sigCh:
			root.Warn("signal received, canceling", "signal", sig)
			cancel()
		case <-ctx.Done():
		}
	}()

	var wg sync.WaitGroup
	for _, agent := range trial.Agents {
		wg.Add(1)
		go runOneAgent(ctx, agent, root, &wg, *agentBin, *spec, *trialDir, *dbDir, *extra)
	}
	wg.Wait()
	root.Info("finished")
}

// --- tiny utils ------------------------------------------------------------

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func sanitize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	sb := strings.Builder{}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') ||
			(r >= '0' && r <= '9') ||
			r == '_' || r == '-' {
			sb.WriteRune(r)
		} else if r == ' ' {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}
