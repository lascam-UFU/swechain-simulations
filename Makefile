SHELL := /bin/bash

GO      ?= go
GOFLAGS ?=
BIN_DIR := bin
SRC_DIR := src

# mains (each binary is built from its own main only)
AGENT_MAIN := $(SRC_DIR)/swechain_agent.go
TRIAL_MAIN := $(SRC_DIR)/trial.go
SDGE_MAIN  := $(SRC_DIR)/sdge.go

AGENT_BIN := $(BIN_DIR)/swechain_agent
TRIAL_BIN := $(BIN_DIR)/trial
SDGE_BIN  := $(BIN_DIR)/sdge

.PHONY: help build build-agent build-trial build-sdge clean fmt vet run-agent run-trial run-sdge

# Default target builds everything
.DEFAULT_GOAL := build

help:
	@echo "Targets:"
	@echo "  build           Build sdge, swechain_agent, and trial into ./bin"
	@echo "  build-agent     Build only swechain_agent"
	@echo "  build-trial     Build only trial"
	@echo "  build-sdge      Build only sdge"
	@echo "  run-agent       Build then run a single agent (see env below)"
	@echo "  run-trial       Build then run the trial orchestrator"
	@echo "  run-sdge        Build then run sdge (pass args via SDGE_ARGS)"
	@echo "  fmt / vet / clean"
	@echo ""
	@echo "Env for run-agent:"
	@echo "  AGENT_ID=agent_001                          (default)"
	@echo "  AGENT_DATA_FILE=data/specialist_data/trial_001.json (default)"
	@echo "  DEBUG=1|0                                    (default: 1)"
	@echo ""
	@echo "Env for run-trial:"
	@echo "  TRIAL_JSON=data/specialist_data/trial_001.json (required)"
	@echo "  MINUTES=30                                      (default)"
	@echo ""
	@echo "Env for run-sdge:"
	@echo "  SDGE_ARGS='...'   (passed to ./bin/sdge)"

$(BIN_DIR):
	@mkdir -p $(BIN_DIR)

$(AGENT_BIN): $(AGENT_MAIN) | $(BIN_DIR)
	@echo ">> building $@"
	$(GO) build $(GOFLAGS) -o $@ $<

$(TRIAL_BIN): $(TRIAL_MAIN) | $(BIN_DIR)
	@echo ">> building $@"
	$(GO) build $(GOFLAGS) -o $@ $<

$(SDGE_BIN): $(SDGE_MAIN) | $(BIN_DIR)
	@echo ">> building $@"
	$(GO) build $(GOFLAGS) -o $@ $<

build: $(SDGE_BIN) $(AGENT_BIN) $(TRIAL_BIN)
	@echo ">> build complete"

build-agent: $(AGENT_BIN)
build-trial: $(TRIAL_BIN)
build-sdge: $(SDGE_BIN)

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

clean:
	@rm -rf $(BIN_DIR)

# ---- Run targets (auto-build) ----

run-agent: $(AGENT_BIN)
	@AGENT_ID="$${AGENT_ID:-agent_001}"; \
	AGENT_DATA_FILE="$${AGENT_DATA_FILE:-data/specialist_data/trial_001.json}"; \
	if [ ! -f "$$AGENT_DATA_FILE" ]; then \
	  echo "AGENT_DATA_FILE not found: $$AGENT_DATA_FILE" >&2; exit 1; \
	fi; \
	AGENT_DATA="$$(jq -c '.agents[0]' "$$AGENT_DATA_FILE")"; \
	CMD="$(AGENT_BIN) -t $$AGENT_ID -agent-data '$$AGENT_DATA'"; \
	if [ "$${DEBUG:-1}" = "1" ]; then CMD="$$CMD -debug"; fi; \
	echo ">> $$CMD"; \
	eval $$CMD

run-trial: $(TRIAL_BIN) $(AGENT_BIN)
	@TRIAL_JSON="$${TRIAL_JSON:-}"; \
	MINUTES="$${MINUTES:-30}"; \
	if [ -z "$$TRIAL_JSON" ]; then \
	  echo "Set TRIAL_JSON=path/to/trial.json" >&2; exit 1; \
	fi; \
	if [ ! -f "$$TRIAL_JSON" ]; then \
	  echo "TRIAL_JSON not found: $$TRIAL_JSON" >&2; exit 1; \
	fi; \
	CMD="$(TRIAL_BIN) -minutes $$MINUTES $$TRIAL_JSON"; \
	echo ">> $$CMD"; \
	eval $$CMD

run-sdge: $(SDGE_BIN)
	@echo ">> $(SDGE_BIN) $(SDGE_ARGS)"; \
	$(SDGE_BIN) $(SDGE_ARGS)
