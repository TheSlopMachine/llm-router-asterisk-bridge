package limits

import (
	"testing"
	"time"

	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/failure"
	"github.com/TheSlopMachine/llm-router-asterisk-bridge/internal/harness"
)

func TestWindowsReplaceByNameAndExpire(t *testing.T) {
	store := New()
	now := time.Unix(1_800_000_000, 0)
	store.now = func() time.Time { return now }
	used := 40.0
	store.Record("a", []harness.Window{
		{Name: "primary", UsedPercent: &used, WindowMinutes: 300, ResetsAt: now.Unix() + 60},
		{Name: "secondary", WindowMinutes: 10080, ResetsAt: now.Unix() + 3600},
	})
	store.RecordFailure("a", &failure.Error{Code: failure.RateLimit, Window: "primary", ResetAt: now.Unix() + 120})
	windows := store.Get("a")
	if len(windows) != 2 || windows[0].Name != "primary" || windows[0].Status != "rejected" || windows[0].ResetsAt != now.Unix()+120 || windows[0].WindowMinutes != 300 {
		t.Fatalf("windows = %+v", windows)
	}
	now = now.Add(10 * time.Minute)
	windows = store.Get("a")
	if len(windows) != 1 || windows[0].Name != "secondary" {
		t.Fatalf("after the primary reset, windows = %+v", windows)
	}
	store.Forget("a")
	if windows := store.Get("a"); len(windows) != 0 {
		t.Fatalf("after forget, windows = %+v", windows)
	}
}

func TestOtherFailuresRecordNothing(t *testing.T) {
	store := New()
	store.RecordFailure("a", &failure.Error{Code: failure.Billing, Window: "primary"})
	store.RecordFailure("a", &failure.Error{Code: failure.RateLimit})
	if windows := store.Get("a"); len(windows) != 0 {
		t.Fatalf("windows = %+v", windows)
	}
}
