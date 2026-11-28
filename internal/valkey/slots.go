// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import "fmt"

// SlotRanges divides the keyspace over the shards.
//
// Every one of the 16384 slots is assigned exactly once: a gap makes part of the keyspace
// unreachable and an overlap makes two shards claim the same keys, and neither is visible from the
// outside until a client happens to hash into it. The remainder is spread over the first shards
// rather than dumped on the last one, so the largest shard is at most one slot bigger than the
// smallest.
func SlotRanges(shards int32) ([]SlotRange, error) {
	if shards < 1 {
		return nil, fmt.Errorf("slot ranges: %d shards, want at least one", shards)
	}
	if int(shards) > TotalSlots {
		return nil, fmt.Errorf("slot ranges: %d shards, want at most %d, one slot each", shards, TotalSlots)
	}

	base := TotalSlots / int(shards)
	remainder := TotalSlots % int(shards)

	ranges := make([]SlotRange, 0, shards)
	next := 0
	for shard := range int(shards) {
		size := base
		if shard < remainder {
			size++
		}
		ranges = append(ranges, SlotRange{From: next, To: next + size - 1})
		next += size
	}

	return ranges, nil
}

// SlotsToMove computes the migrations that turn the current assignment into the desired one.
//
// Only whole ranges are compared, not individual slots: the operator owns the layout, so the
// current state is either the layout of a different shard count or already the desired one.
type SlotMove struct {
	// Slots is the range to move.
	Slots SlotRange
	// FromShard and ToShard are the shard indexes.
	FromShard int32
	ToShard   int32
}

// PlanReshard works out which slots move when the shard count changes.
//
// Scaling out takes slots off the existing shards; scaling in drains the shards that disappear.
// The plan is computed from the desired layout rather than from a diff of the live one, so two
// runs of the same change produce the same plan and a reconcile interrupted halfway can be
// resumed by recomputing it.
func PlanReshard(current, desired int32) ([]SlotMove, error) {
	currentRanges, err := SlotRanges(current)
	if err != nil {
		return nil, fmt.Errorf("plan reshard: current: %w", err)
	}
	desiredRanges, err := SlotRanges(desired)
	if err != nil {
		return nil, fmt.Errorf("plan reshard: desired: %w", err)
	}

	// owner[slot] is the shard that holds it now, which makes the overlap between the two
	// layouts explicit instead of arithmetic that has to be re-derived to be checked.
	owner := make([]int32, TotalSlots)
	for shard, slots := range currentRanges {
		for slot := slots.From; slot <= slots.To; slot++ {
			owner[slot] = int32(shard)
		}
	}

	var moves []SlotMove
	for shard, slots := range desiredRanges {
		target := int32(shard)

		var run *SlotMove
		for slot := slots.From; slot <= slots.To; slot++ {
			from := owner[slot]
			if from == target {
				// Already in the right place, so any run in progress ends here.
				if run != nil {
					moves = append(moves, *run)
					run = nil
				}
				continue
			}

			// Contiguous slots from the same source are one move, which keeps the plan short
			// and lets a migration work on a range instead of 5461 single slots.
			if run != nil && run.FromShard == from && run.Slots.To == slot-1 {
				run.Slots.To = slot
				continue
			}
			if run != nil {
				moves = append(moves, *run)
			}
			run = &SlotMove{
				Slots:     SlotRange{From: slot, To: slot},
				FromShard: from,
				ToShard:   target,
			}
		}
		if run != nil {
			moves = append(moves, *run)
		}
	}

	return moves, nil
}

// TotalAssigned counts the slots a set of ranges covers.
func TotalAssigned(ranges []SlotRange) int {
	total := 0
	for _, slots := range ranges {
		total += slots.Count()
	}
	return total
}
