package callout

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// lockedBuffer lets cnode writer goroutines log while the test reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ownerInfoLines captures the INFO lines of pkg=callout written while run runs.
func ownerInfoLines(t *testing.T, run func()) []map[string]any {
	t.Helper()
	out := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	run()

	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("log line %q: %v", raw, err)
		}
		if line["pkg"] == "callout" && line["level"] == "INFO" {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestOwner_OneInfoLine_ForACalloutThatNeededMoreThanOneTry(t *testing.T) {
	yes := true
	e := newEnv(t, Config{FixedNumRetries: 3})
	e.attach(t, "m-1", tenantA, "x", detaches())
	// The marker is letters only, so no timestamp, number or id in the line can
	// contain it by chance.
	e.attach(t, "m-2", tenantA, "x", fails("card of holder QUOKKAZEBRA declined", &yes))

	lines := ownerInfoLines(t, func() { _, _ = e.dispatchFunction(userCtx(tenantA), "x", "") })

	if len(lines) != 1 {
		t.Fatalf("INFO lines = %v, want exactly one", lines)
	}
	line := lines[0]
	if line["tries"] != float64(2) || line["tenantId"] != string(tenantA) || line["tags"] != "x" || line["succeeded"] != false {
		t.Errorf("line = %v, want tries=2, the tenant, the tags and succeeded=false", line)
	}
	if _, ok := line["elapsedMs"]; !ok {
		t.Errorf("line = %v, want elapsedMs", line)
	}
	// The whole line, nested attributes included, must not repeat it.
	raw, err := json.Marshal(line)
	if err != nil {
		t.Fatalf("marshal line: %v", err)
	}
	if strings.Contains(string(raw), "QUOKKAZEBRA") {
		t.Errorf("the line repeats the cnode's own failure text, which is tenant content: %s", raw)
	}
}

func TestOwner_OneInfoLine_ForACalloutThatWaited(t *testing.T) {
	e := newEnv(t, Config{FixedNumRetries: 3, Patience: 5 * time.Second})
	time.AfterFunc(50*time.Millisecond, func() { e.attach(t, "m-1", tenantA, "x", answers("m-1")) })

	lines := ownerInfoLines(t, func() {
		if _, err := e.dispatchFunction(userCtx(tenantA), "x", ""); err != nil {
			t.Errorf("dispatch: %v", err)
		}
	})

	if len(lines) != 1 || lines[0]["tries"] != float64(1) || lines[0]["succeeded"] != true {
		t.Fatalf("INFO lines = %v, want one line: one try, succeeded, after a wait", lines)
	}
	if waited, _ := lines[0]["waitedMs"].(float64); waited <= 0 {
		t.Errorf("waitedMs = %v, want the wait on record", lines[0]["waitedMs"])
	}
}

// A pause has a field of its own: it is not a wait for a cnode to exist.
func TestOwner_OneInfoLine_ForACalloutThatPaused(t *testing.T) {
	for name, tc := range map[string]struct {
		callerLeaves time.Duration // 0: it stays
		tries        float64
		paused       float64
		succeeded    bool
	}{
		"two pauses":                     {tries: 3, paused: 750, succeeded: true},
		"caller gone in the first pause": {callerLeaves: 100 * time.Millisecond, tries: 1, paused: 100},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, Config{FixedNumRetries: 3, Patience: 5 * time.Second, ReadyTimeout: 20 * time.Second})
				e.useEndpoint(down(0), down(0), endpointAnswers(t, "orders"))
				ctx, cancel := context.WithCancel(userCtx(tenantA))
				defer cancel()
				if tc.callerLeaves > 0 {
					time.AfterFunc(tc.callerLeaves, cancel)
				}

				lines := ownerInfoLines(t, func() { _, _ = e.dispatchFunction(ctx, "x", "") })

				if len(lines) != 1 {
					t.Fatalf("INFO lines = %v, want exactly one", lines)
				}
				line := lines[0]
				if line["pausedMs"] != tc.paused || line["elapsedMs"] != tc.paused || line["waitedMs"] != float64(0) {
					t.Errorf("pausedMs %v, elapsedMs %v, waitedMs %v; want %v, the same and 0", line["pausedMs"], line["elapsedMs"], line["waitedMs"], tc.paused)
				}
				if line["tries"] != tc.tries || line["succeeded"] != tc.succeeded {
					t.Errorf("tries %v, succeeded %v; want %v, %v", line["tries"], line["succeeded"], tc.tries, tc.succeeded)
				}
			})
		})
	}
}

func TestOwner_NoInfoLine_ForACalloutAnsweredByItsFirstTry(t *testing.T) {
	e := newEnv(t, Config{FixedNumRetries: 3})
	e.attach(t, "m-1", tenantA, "x", answers("m-1"))

	lines := ownerInfoLines(t, func() { _, _ = e.dispatchFunction(userCtx(tenantA), "x", "") })

	if len(lines) != 0 {
		t.Errorf("INFO lines = %v, want none: the ordinary callout is logged at DEBUG only", lines)
	}
}
