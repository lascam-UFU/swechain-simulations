#!/bin/bash

CHAIN_ID="swechain"
KEYRING="test"
DENOM="token"
VALIDATOR="validator"
FEES="200${DENOM}"

# Create keys for 30 agents
for i in $(seq -w 1 30); do
  echo "Creating key agent_$i"
  swechaind keys add agent_$i --keyring-backend $KEYRING --output json >/dev/null
done

# Fund agents from validator
for i in $(seq -w 1 30); do
  addr=$(swechaind keys show agent_$i -a --keyring-backend $KEYRING)
  echo "Sending 1000000${DENOM} to agent_$i ($addr)"
  swechaind tx bank send $VALIDATOR $addr 1000000${DENOM} --chain-id $CHAIN_ID --keyring-backend $KEYRING --fees $FEES --yes
done

sleep 10  # wait for funding txs to be included

# Create 90 auctions (3 auctions per agent 001..030)
auction_id=1
for agent_id in $(seq -w 1 30); do
  for j in 1 2 3; do
    echo "Creating auction $auction_id by agent_$agent_id"
    swechaind tx issuemarket create-auction \
      "Task: Test Auction $auction_id" \
      "Auto-generated task $auction_id" \
      "open" \
      "none" \
      --from agent_$agent_id \
      --chain-id $CHAIN_ID \
      --keyring-backend $KEYRING \
      --fees $FEES \
      --yes
    ((auction_id++))
  done
done

sleep 15  # wait for auction txs to be included

# Create 120 bids:
# Each auction gets bids from 4 different agents (skipping the auction creator)
# Bidders chosen cyclically from agents 001..030 excluding the creator

auction_id=1
for agent_id in $(seq -w 1 30); do
  for j in 1 2 3; do
    # For each auction created by agent_id, pick 4 bidders other than agent_id
    bidders=()
    # Collect 4 bidder IDs skipping the auction creator
    b=1
    candidate=1
    while [ ${#bidders[@]} -lt 4 ]; do
      candidate_id=$(printf "%03d" $candidate)
      if [ "$candidate_id" != "$agent_id" ]; then
        bidders+=($candidate_id)
      fi
      ((candidate++))
      if [ $candidate -gt 30 ]; then
        candidate=1
      fi
    done

    for bidder_id in "${bidders[@]}"; do
      echo "Creating bid on auction $auction_id from agent_$bidder_id"
      swechaind tx issuemarket create-bid \
        $auction_id \
        agent_$bidder_id \
        500${DENOM} \
        "Bid by agent_$bidder_id" \
        --from agent_$bidder_id \
        --chain-id $CHAIN_ID \
        --keyring-backend $KEYRING \
        --fees $FEES \
        --yes
    done
    ((auction_id++))
  done
done
