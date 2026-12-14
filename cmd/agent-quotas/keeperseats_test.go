package main

import (
	"context"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/keeper"
	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/paseo"
)

// The recheck before a send re-reads a reading older than a minute, and
// the seat carries the fullest account-wide window.
func TestKeeperSeatFreshBeforeSend(t *testing.T) {
	old := float64(time.Now().Add(-10 * time.Minute).Unix())
	pct := func(p float64) *float64 { return &p }
	stored := model.Snapshot{Verdict: model.Usable, FetchedAt: &old, Windows: []model.Window{
		{Scope: model.ScopeAccount, UsedPercent: pct(80)},
		{Scope: model.ScopeModel, UsedPercent: pct(100)},
	}}
	now := float64(time.Now().Unix())
	refreshed := model.Snapshot{Verdict: model.Usable, FetchedAt: &now, Windows: []model.Window{
		{Scope: model.ScopeAccount, UsedPercent: pct(99)},
	}}
	reads := 0
	s := keeperSeats{
		snap: func(context.Context, string) (model.Snapshot, error) { return stored, nil },
		refresh: func(context.Context, string) (model.Snapshot, error) {
			reads++
			return refreshed, nil
		},
	}
	id := paseo.Identity{Agent: model.Claude, Profile: "default"}
	seat, err := s.Seat(context.Background(), id, "")
	if err != nil || reads != 0 || seat.Peak == nil || *seat.Peak != 80 {
		t.Fatalf("plain lookup: seat %+v, reads %d, err %v", seat, reads, err)
	}
	seat, err = s.Seat(keeper.WithFreshSeat(context.Background()), id, "")
	if err != nil || reads != 1 || seat.Peak == nil || *seat.Peak != 99 {
		t.Fatalf("fresh lookup: seat %+v, reads %d, err %v", seat, reads, err)
	}
	stored = refreshed
	if _, _ = s.Seat(keeper.WithFreshSeat(context.Background()), id, ""); reads != 1 {
		t.Fatalf("a fresh reading was read again")
	}
}
