package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/NightMachinery/agent-quotas/internal/model"
	"github.com/NightMachinery/agent-quotas/internal/procx"
)

// blRunner answers bl's usage command and passes sqlite3 to the fake DB.
type blRunner struct {
	db  *fakeSQL
	out string
	err error
	// signedOut answers as bl does with no console login.
	signedOut bool
	called    int
}

func (b *blRunner) Run(ctx context.Context, c procx.Cmd) (procx.Result, error) {
	if len(c.Argv) > 2 && c.Argv[1] == "usage" && c.Argv[2] == "token-plan" {
		b.called++
		if b.signedOut {
			return procx.Result{ExitCode: 3, Stderr: []byte(`{"error":{"code":3,"message":"No console access token found.","hint":"Run bl auth login --console."}}` + "\n")},
				errors.New("exit status 3")
		}
		if b.err != nil {
			return procx.Result{ExitCode: 1, Stderr: []byte("Not logged in. Run bl auth login\nmore")}, b.err
		}
		return procx.Result{Stdout: []byte(b.out)}, nil
	}
	return b.db.Run(ctx, c)
}

// Fake figures only.
func TestParsePlanUsage(t *testing.T) {
	w, ok, err := ParsePlanUsage([]byte(`{"per1MonthPercentage":0.425,"per1MonthResetTime":1798761600000,
"per5HourPercentage":0.1,"per5HourResetTime":1796500000000,"hasQuotaData":true}`))
	if err != nil || !ok || len(w) != 2 || w[0].Name() != "5h" || w[1].Name() != "monthly" ||
		*w[1].Used != 42.5 || *w[1].ResetsAt != 1798761600 {
		t.Fatalf("parsed %+v %v %v", w, ok, err)
	}
	if _, ok, _ := ParsePlanUsage([]byte(`{"hasQuotaData":false}`)); ok {
		t.Error("no ratio is no data")
	}
	if !IsTokenPlan(Provider{BaseURL: "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1"}) ||
		IsTokenPlan(Provider{BaseURL: "https://dashscope-intl.aliyuncs.com/compatible-mode/v1"}) {
		t.Error("token plan host")
	}
}

func TestTokenPlanSeatReadsPlanUsage(t *testing.T) {
	cfg, _ := setup(t)
	cfg.OpenCode.BlBinary = "bl"
	db := &fakeSQL{turns: fixture(t, "turns.json")}
	bl := &blRunner{db: db, out: `{"per1MonthPercentage":0.425,"per1MonthResetTime":1798761600000,"hasQuotaData":true}`}
	r := NewReader(cfg, bl, nil)
	installed := true
	r.lookPathFn = func(string) (string, error) {
		if installed {
			return "/opt/bin/bl", nil
		}
		return "", errors.New("not found")
	}
	r.discover = func() ([]Provider, error) {
		return []Provider{{ID: "alibaba-model-studio", Label: "Token Plan", Kind: KindTurns, Probe: false,
			BaseURL: "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1"}}, nil
	}
	failedAt := time.Unix(1796475000, 0)
	read := func() model.Snapshot {
		s, err := r.Read(context.Background(), ref("alibaba-model-studio"),
			model.ReadOptions{Now: func() time.Time { return failedAt.Add(time.Hour) }})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// The fixture's last turn failed on quota, but the plan says 42.5% used.
	s := read()
	if s.Verdict != model.Usable || s.Source != SourcePlanUsage || len(s.Windows) != 1 ||
		*s.Windows[0].UsedPercent != 42.5 || s.Windows[0].Window != "monthly" || *s.Windows[0].ResetsAt != 1798761600 {
		t.Fatalf("plan usage: %s %s %+v", s.Verdict, s.Source, s.Windows)
	}
	bl.out = `{"per1MonthPercentage":1,"per1MonthResetTime":1798761600000,"hasQuotaData":true}`
	if s = read(); s.Verdict != model.Blocked || s.BlockedUntil == nil || *s.BlockedUntil != 1798761600 {
		t.Errorf("used up: %s until %v", s.Verdict, s.BlockedUntil)
	}
	// Signed out: back to the turns (blocked by the failure), with a warning.
	bl.err = errors.New("exit status 1")
	s = read()
	if s.Verdict != model.Blocked || s.Source != SourceTurns || len(s.Notes) == 0 || s.Notes[0].Severity != model.Warning {
		t.Errorf("bl failing: %s %s %+v", s.Verdict, s.Source, s.Notes)
	}
	// Signed out: the seat asks for the CLI's sign-in.
	bl.err, bl.signedOut = nil, true
	s = read()
	var n Native
	if err := json.Unmarshal(s.Native, &n); err != nil || n.Login != LoginAlibabaCLI || n.Connect != LoginAlibabaCLI || s.Source != SourceTurns ||
		len(s.Notes) == 0 || !strings.Contains(s.Notes[0].Text, "signed out") {
		t.Errorf("signed out: login %q, %s %+v", n.Login, s.Source, s.Notes)
	}
	bl.signedOut = false
	// Not installed: the turns, silently.
	installed, bl.called = false, 0
	if s = read(); s.Source != SourceTurns || bl.called != 0 {
		t.Errorf("no bl: %s, %d calls", s.Source, bl.called)
	}
	// With no bl, the card still suggests the AccessKey.
	if n = (Native{}); json.Unmarshal(s.Native, &n) != nil || n.Connect != ConnectAlibaba || n.Login != "" {
		t.Errorf("no bl: connect %q, login %q", n.Connect, n.Login)
	}
}
