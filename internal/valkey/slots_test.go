// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import "testing"

// assertCoversEverySlotOnce is the invariant that matters: a gap makes part of the keyspace
// unreachable and an overlap makes two shards claim the same keys, and neither shows up until a
// client happens to hash into it.
func assertCoversEverySlotOnce(t *testing.T, ranges []SlotRange) {
	t.Helper()

	seen := make([]int, TotalSlots)
	for _, slots := range ranges {
		if slots.From < 0 || slots.To >= TotalSlots {
			t.Fatalf("range %+v is outside 0-%d", slots, TotalSlots-1)
		}
		if slots.To < slots.From {
			t.Fatalf("range %+v ends before it starts", slots)
		}
		for slot := slots.From; slot <= slots.To; slot++ {
			seen[slot]++
		}
	}

	for slot, count := range seen {
		switch {
		case count == 0:
			t.Fatalf("slot %d is unassigned", slot)
		case count > 1:
			t.Fatalf("slot %d is assigned %d times", slot, count)
		}
	}
}

func TestSlotRangesCoverTheKeyspace(t *testing.T) {
	// Every shard count the CRD permits, plus the extremes.
	for _, shards := range []int32{1, 2, 3, 4, 5, 6, 7, 8, 11, 16, 17, 31, 32, 64, 100, 16384} {
		t.Run(itoa32(shards), func(t *testing.T) {
			ranges, err := SlotRanges(shards)
			if err != nil {
				t.Fatalf("SlotRanges(%d) unexpected error: %v", shards, err)
			}
			if len(ranges) != int(shards) {
				t.Fatalf("got %d ranges, want %d", len(ranges), shards)
			}
			assertCoversEverySlotOnce(t, ranges)
			if got := TotalAssigned(ranges); got != TotalSlots {
				t.Errorf("TotalAssigned() = %d, want %d", got, TotalSlots)
			}
		})
	}
}

func TestSlotRangesAreBalanced(t *testing.T) {
	// The remainder is spread over the first shards rather than dumped on the last one, so the
	// largest shard is at most one slot bigger than the smallest.
	for _, shards := range []int32{3, 5, 7, 11, 64} {
		t.Run(itoa32(shards), func(t *testing.T) {
			ranges, err := SlotRanges(shards)
			if err != nil {
				t.Fatalf("SlotRanges(%d) unexpected error: %v", shards, err)
			}

			smallest, largest := ranges[0].Count(), ranges[0].Count()
			for _, slots := range ranges {
				if slots.Count() < smallest {
					smallest = slots.Count()
				}
				if slots.Count() > largest {
					largest = slots.Count()
				}
			}
			if largest-smallest > 1 {
				t.Errorf("shard sizes range from %d to %d, want a spread of at most one", smallest, largest)
			}
		})
	}
}

func TestSlotRangesThreeShards(t *testing.T) {
	// The canonical three shard layout, pinned so a refactor cannot quietly renumber it and
	// move every key in an existing cluster.
	ranges, err := SlotRanges(3)
	if err != nil {
		t.Fatalf("SlotRanges(3) unexpected error: %v", err)
	}

	want := []SlotRange{
		{From: 0, To: 5461},
		{From: 5462, To: 10922},
		{From: 10923, To: 16383},
	}
	for i := range want {
		if ranges[i] != want[i] {
			t.Errorf("range %d = %+v, want %+v", i, ranges[i], want[i])
		}
	}
}

func TestSlotRangesRejectsImpossibleCounts(t *testing.T) {
	for _, shards := range []int32{0, -1, TotalSlots + 1} {
		t.Run(itoa32(shards), func(t *testing.T) {
			if _, err := SlotRanges(shards); err == nil {
				t.Errorf("SlotRanges(%d) = nil error, want one", shards)
			}
		})
	}
}

func TestPlanReshardMovesNothingWhenTheCountIsUnchanged(t *testing.T) {
	moves, err := PlanReshard(3, 3)
	if err != nil {
		t.Fatalf("PlanReshard() unexpected error: %v", err)
	}
	if len(moves) != 0 {
		t.Errorf("moves = %+v, want none", moves)
	}
}

func TestPlanReshardScaleOut(t *testing.T) {
	moves, err := PlanReshard(3, 4)
	if err != nil {
		t.Fatalf("PlanReshard() unexpected error: %v", err)
	}
	if len(moves) == 0 {
		t.Fatal("scaling out has to move slots onto the new shard")
	}

	// Whatever the plan is, applying it has to land exactly on the desired layout.
	assertPlanReachesDesired(t, 3, 4, moves)

	// The new shard only receives; it holds nothing to give away.
	for _, move := range moves {
		if move.FromShard == 3 {
			t.Errorf("move %+v takes slots off a shard that does not exist yet", move)
		}
	}
}

func TestPlanReshardScaleIn(t *testing.T) {
	moves, err := PlanReshard(4, 3)
	if err != nil {
		t.Fatalf("PlanReshard() unexpected error: %v", err)
	}
	assertPlanReachesDesired(t, 4, 3, moves)

	// The shard that disappears must end up with nothing, otherwise removing it drops keys.
	for _, move := range moves {
		if move.ToShard == 3 {
			t.Errorf("move %+v sends slots to a shard that is going away", move)
		}
	}
}

func TestPlanReshardIsDeterministic(t *testing.T) {
	// A reconcile interrupted halfway resumes by recomputing the plan, so the same change has
	// to produce the same plan every time.
	first, err := PlanReshard(3, 6)
	if err != nil {
		t.Fatalf("PlanReshard() unexpected error: %v", err)
	}

	for range 20 {
		again, err := PlanReshard(3, 6)
		if err != nil {
			t.Fatalf("PlanReshard() unexpected error: %v", err)
		}
		if len(again) != len(first) {
			t.Fatalf("plan length changed between runs: %d then %d", len(first), len(again))
		}
		for i := range first {
			if again[i] != first[i] {
				t.Fatalf("move %d changed between runs: %+v then %+v", i, first[i], again[i])
			}
		}
	}
}

func TestPlanReshardCoalescesContiguousSlots(t *testing.T) {
	// A plan of 5461 single slot moves would be correct and useless. Contiguous slots from the
	// same source have to come out as one move.
	moves, err := PlanReshard(1, 2)
	if err != nil {
		t.Fatalf("PlanReshard() unexpected error: %v", err)
	}
	if len(moves) != 1 {
		t.Fatalf("got %d moves, want one contiguous range: %+v", len(moves), moves)
	}
	if moves[0].Slots.Count() != TotalSlots/2 {
		t.Errorf("move covers %d slots, want %d", moves[0].Slots.Count(), TotalSlots/2)
	}
}

func TestPlanReshardAcrossManyCounts(t *testing.T) {
	for _, from := range []int32{1, 3, 4, 6, 8} {
		for _, to := range []int32{1, 3, 4, 6, 8} {
			t.Run(itoa32(from)+"to"+itoa32(to), func(t *testing.T) {
				moves, err := PlanReshard(from, to)
				if err != nil {
					t.Fatalf("PlanReshard(%d, %d) unexpected error: %v", from, to, err)
				}
				assertPlanReachesDesired(t, from, to, moves)
			})
		}
	}
}

// assertPlanReachesDesired applies the plan to the current layout and checks the result is the
// desired layout, slot for slot.
func assertPlanReachesDesired(t *testing.T, current, desired int32, moves []SlotMove) {
	t.Helper()

	currentRanges, err := SlotRanges(current)
	if err != nil {
		t.Fatalf("SlotRanges(%d): %v", current, err)
	}
	desiredRanges, err := SlotRanges(desired)
	if err != nil {
		t.Fatalf("SlotRanges(%d): %v", desired, err)
	}

	owner := make([]int32, TotalSlots)
	for shard, slots := range currentRanges {
		for slot := slots.From; slot <= slots.To; slot++ {
			owner[slot] = int32(shard)
		}
	}

	for _, move := range moves {
		for slot := move.Slots.From; slot <= move.Slots.To; slot++ {
			if owner[slot] != move.FromShard {
				t.Fatalf("move %+v takes slot %d from shard %d, but it belongs to %d",
					move, slot, move.FromShard, owner[slot])
			}
			owner[slot] = move.ToShard
		}
	}

	want := make([]int32, TotalSlots)
	for shard, slots := range desiredRanges {
		for slot := slots.From; slot <= slots.To; slot++ {
			want[slot] = int32(shard)
		}
	}

	for slot := range owner {
		if owner[slot] != want[slot] {
			t.Fatalf("after the plan, slot %d is on shard %d, want %d", slot, owner[slot], want[slot])
		}
	}
}

// ownerTable is the owner of every slot under the even layout of shards.
func ownerTable(t *testing.T, shards int32) []int32 {
	t.Helper()

	ranges, err := SlotRanges(shards)
	if err != nil {
		t.Fatalf("SlotRanges(%d): %v", shards, err)
	}
	owner := make([]int32, TotalSlots)
	for shard, slots := range ranges {
		for slot := slots.From; slot <= slots.To; slot++ {
			owner[slot] = int32(shard)
		}
	}
	return owner
}

func TestPlanSlotMoves(t *testing.T) {
	t.Parallel()

	// A scale out from three to four shards that stopped after the first move had landed.
	interrupted := ownerTable(t, 3)
	full, err := PlanReshard(3, 4)
	if err != nil {
		t.Fatalf("PlanReshard(3, 4): %v", err)
	}
	first := full[0]
	for slot := first.Slots.From; slot <= first.Slots.To; slot++ {
		interrupted[slot] = first.ToShard
	}

	unassigned := ownerTable(t, 3)
	unassigned[100] = Unassigned

	tests := []struct {
		name      string
		owner     []int32
		desired   int32
		wantMoves int
		wantErr   bool
	}{
		{name: "layout already desired", owner: ownerTable(t, 4), desired: 4, wantMoves: 0},
		{name: "scale out from the even layout", owner: ownerTable(t, 3), desired: 4, wantMoves: len(full)},
		{name: "interrupted scale out", owner: interrupted, desired: 4, wantMoves: len(full) - 1},
		{name: "unassigned slot", owner: unassigned, desired: 3, wantErr: true},
		{name: "short owner table", owner: make([]int32, 10), desired: 3, wantErr: true},
		{name: "no shards", owner: ownerTable(t, 3), desired: 0, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			moves, err := PlanSlotMoves(tt.owner, tt.desired)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("PlanSlotMoves() = %+v, want an error", moves)
				}
				return
			}
			if err != nil {
				t.Fatalf("PlanSlotMoves() unexpected error: %v", err)
			}
			if len(moves) != tt.wantMoves {
				t.Errorf("PlanSlotMoves() = %d moves %+v, want %d", len(moves), moves, tt.wantMoves)
			}

			// Applying the plan to the live table has to land on the desired layout.
			owner := append([]int32(nil), tt.owner...)
			for _, move := range moves {
				for slot := move.Slots.From; slot <= move.Slots.To; slot++ {
					if owner[slot] != move.FromShard {
						t.Fatalf("move %+v takes slot %d from %d, it is on %d", move, slot, move.FromShard, owner[slot])
					}
					owner[slot] = move.ToShard
				}
			}
			want := ownerTable(t, tt.desired)
			for slot := range owner {
				if owner[slot] != want[slot] {
					t.Fatalf("after the plan slot %d is on %d, want %d", slot, owner[slot], want[slot])
				}
			}
		})
	}
}
