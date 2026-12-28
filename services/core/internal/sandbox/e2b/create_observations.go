package e2b

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	obslog "github.com/MiniMax-AI/OpenAgentCore/internal/obs/log"
)

type createObservation struct {
	Event      string `json:"event"`
	Stage      string `json:"stage"`
	DurationUS *int64 `json:"duration_us"`
	Completed  *bool  `json:"completed"`
}

// Helper stderr is untrusted. Only fixed stage names and bounded numeric fields
// reach the logger; arbitrary SDK diagnostics are never forwarded.
func parseStageObservations(raw []byte, event string) []createObservation {
	var out []createObservation
	seen := make(map[string]bool)
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(line) > 256 {
			continue
		}
		var value createObservation
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&value) != nil || value.Event != event || value.DurationUS == nil || value.Completed == nil {
			continue
		}
		var extra any
		if decoder.Decode(&extra) != io.EOF || *value.DurationUS < 0 || *value.DurationUS > 1_800_000_000 || seen[value.Stage] {
			continue
		}
		if event == "e2b_helper_stage" {
			if value.Stage == "helper_startup" || value.Stage == "helper_execute" || value.Stage == "helper_response_serialize" || value.Stage == "helper_stdout_write" {
				seen[value.Stage] = true
				out = append(out, value)
			}
			continue
		}
		if event != "e2b_create_stage" {
			continue
		}
		switch value.Stage {
		case "sandbox_create", "ownership_check", "template_check", "bootstrap_write", "bootstrap_run", "ready_inspect",
			"bootstrap_stream_open", "bootstrap_stream_completion", "template_get_info", "template_read_check",
			"bootstrap_claim", "bootstrap_protection", "bootstrap_layout", "bootstrap_credentials", "bootstrap_spawn", "bootstrap_receipt":
			seen[value.Stage] = true
			out = append(out, value)
		}
	}
	return out
}

// parseUpstreamStatus returns the helper's single reported E2B API status, or
// nil. Only the exact event with one integer HTTP status in 300..599 counts.
func parseUpstreamStatus(raw []byte) any {
	var status any
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(line) > 64 || !bytes.Contains(line, []byte(`"e2b_helper_upstream"`)) {
			continue
		}
		var value struct {
			Event  string `json:"event"`
			Status *int   `json:"status"`
		}
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		var extra any
		if decoder.Decode(&value) != nil || decoder.Decode(&extra) != io.EOF || value.Event != "e2b_helper_upstream" ||
			value.Status == nil || *value.Status < 300 || *value.Status > 599 || status != nil {
			return nil
		}
		status = *value.Status
	}
	return status
}

func observeHelperStages(ctx context.Context, q Request, raw []byte) {
	for _, value := range parseStageObservations(raw, "e2b_helper_stage") {
		obslog.Ctx(ctx).Info("e2b helper stage", "stage", value.Stage, "operation", q.Operation,
			"duration_ms", float64(*value.DurationUS)/1000, "completed", *value.Completed,
			"environment_id", q.Reference.EnvironmentID, "allocation_id", q.Reference.AllocationID)
	}

	if q.Operation != "create" {
		return
	}
	for _, value := range parseStageObservations(raw, "e2b_create_stage") {
		obslog.Ctx(ctx).Info("e2b create stage", "stage", value.Stage,
			"duration_ms", float64(*value.DurationUS)/1000, "completed", *value.Completed,
			"environment_id", q.Reference.EnvironmentID, "allocation_id", q.Reference.AllocationID)
	}
}
