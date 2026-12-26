package prommetrics_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/subpathdev/jayantic-call/internal/call"
	"github.com/subpathdev/jayantic-call/internal/prommetrics"
)

func scrape(t *testing.T, r prommetrics.Registry) string {
	t.Helper()
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("scrape: %s %s", resp.Status, resp.Header.Get("Content-Type"))
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestScrapeShowsWhatWasReported(t *testing.T) {
	r := prommetrics.New()
	r.CallStarted()
	r.CallStarted()
	r.CallStarted()
	r.CallResumed()
	r.CallDetached()
	r.CallEnded(call.EndBye, 42*time.Second)
	r.CallEnded(call.EndTokenExpired, 3*time.Minute)
	r.CallEnded(call.EndMaxDuration, 30*time.Minute)
	r.Turn()
	r.Stage(call.StageHangover, 500*time.Millisecond)
	r.Stage(call.StageTranscript, 800*time.Millisecond)
	r.Stage(call.StageFirstToken, 1000*time.Millisecond)
	r.Stage(call.StageFirstSynth, 1100*time.Millisecond)
	r.Stage(call.StageFirstAudio, 1300*time.Millisecond)
	r.BargeIn(3 * time.Millisecond)
	r.TokenRenewal(true)
	r.TokenRenewal(false)
	r.UpgradeRejected(call.RejectExpired)
	r.BackendError(call.BackendTTS, call.ErrorStatus)
	body := scrape(t, r)

	for _, want := range []string{
		"jayantic_call_active_calls 0", // three started, three ended
		"jayantic_call_calls_started_total 3",
		"jayantic_call_resumes_total 1",
		"jayantic_call_connection_drops_total 1",
		`jayantic_call_calls_ended_total{reason="hangup"} 1`,
		`jayantic_call_calls_ended_total{reason="auth_expired"} 1`,
		`jayantic_call_calls_ended_total{reason="max_duration"} 1`,
		"jayantic_call_duration_seconds_count 3",
		"jayantic_call_turns_total 1",
		`jayantic_call_turn_stage_seconds_count{stage="transcript"} 1`,
		`jayantic_call_turn_stage_seconds_count{stage="first_token"} 1`,
		`jayantic_call_turn_stage_seconds_count{stage="first_synth"} 1`,
		`jayantic_call_turn_stage_seconds_count{stage="first_audio"} 1`,
		`jayantic_call_turn_stage_seconds_bucket{stage="first_audio",le="1.5"} 1`,
		`jayantic_call_turn_stage_seconds_bucket{stage="first_audio",le="1"} 0`,
		"jayantic_call_endpoint_hangover_seconds_count 1",
		"jayantic_call_bargeins_total 1",
		"jayantic_call_bargein_stop_seconds_count 1",
		`jayantic_call_token_renewals_total{result="ok"} 1`,
		`jayantic_call_token_renewals_total{result="refused"} 1`,
		`jayantic_call_upgrades_rejected_total{reason="expired"} 1`,
		`jayantic_call_backend_errors_total{backend="tts",kind="status"} 1`,
		"go_goroutines",
		"process_resident_memory_bytes",
	} {
		if !strings.Contains(body, want+"\n") && !strings.Contains(body, want+" ") {
			t.Errorf("scrape lacks %q", want)
		}
	}
}

func TestSeriesExistFromTheFirstScrape(t *testing.T) {
	body := scrape(t, prommetrics.New())
	for _, want := range []string{
		`jayantic_call_upgrades_rejected_total{reason="no_token"} 0`,
		`jayantic_call_upgrades_rejected_total{reason="wrong_audience"} 0`,
		`jayantic_call_backend_errors_total{backend="stt",kind="timeout"} 0`,
		`jayantic_call_backend_errors_total{backend="llm",kind="cancelled"} 0`,
		`jayantic_call_turn_stage_seconds_count{stage="first_audio"} 0`,
		`jayantic_call_token_renewals_total{result="refused"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("a fresh scrape lacks %q", want)
		}
	}
}

// No label may carry a call, a person or text: only these label names are allowed.
func TestLabelNamesStayBounded(t *testing.T) {
	r := prommetrics.New()
	r.CallEnded(call.EndBye, time.Second)
	body := scrape(t, r)
	allowed := map[string]bool{"reason": true, "stage": true, "result": true, "backend": true, "kind": true, "le": true,
		"tool": true, "outcome": true, "quantile": true, "version": true, "goversion": true, "name": true, "slice": true, "class": true}
	for _, m := range regexp.MustCompile(`([a-z_]+)="`).FindAllStringSubmatch(body, -1) {
		if !allowed[m[1]] {
			t.Errorf("unexpected label name %q", m[1])
		}
	}
}

func TestToolAndConfirmationMetrics(t *testing.T) {
	add, _ := call.ParseToolName("add_items")
	r := prommetrics.New(prommetrics.WithTools(add))
	r.ToolCall(add, call.ToolOK, 120*time.Millisecond)
	r.ToolCall(add, call.ToolCancelled, 0)
	odd, _ := call.ParseToolName("invented_by_the_model")
	r.ToolCall(odd, call.ToolDenied, 0)
	r.Confirmation(call.ConfirmYes)

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	for _, want := range []string{
		`jayantic_call_tool_calls_total{outcome="ok",tool="add_items"} 1`,
		`jayantic_call_tool_calls_total{outcome="cancelled",tool="add_items"} 1`,
		`jayantic_call_tool_calls_total{outcome="denied",tool="other"} 1`,
		`jayantic_call_tool_seconds_count{tool="add_items"} 1`, // the cancelled call has no duration
		`jayantic_call_confirmations_total{result="yes"} 1`,
		`jayantic_call_confirmations_total{result="timeout"} 0`, // series start at zero
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(body, "invented_by_the_model") {
		t.Error("a name the model made up became a label")
	}
}
