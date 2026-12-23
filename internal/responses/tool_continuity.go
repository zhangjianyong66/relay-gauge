package responses

import "encoding/json"

type toolContinuity struct {
	Calls   int
	Results int
	Status  string
}

// inspectToolContinuity counts completed-call history without exposing the
// tool arguments or results. Repeated call IDs are retained as a diagnostic
// because client stream recovery may legitimately repeat history in a request.
func inspectToolContinuity(body []byte) toolContinuity {
	var request struct {
		Input []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		} `json:"input"`
	}
	if json.Unmarshal(body, &request) != nil {
		return toolContinuity{Status: "unavailable"}
	}
	seenCalls := make(map[string]bool)
	seenResults := make(map[string]bool)
	result := toolContinuity{Status: "complete"}
	replayedCalls, replayedResults := false, false
	for _, item := range request.Input {
		switch item.Type {
		case "function_call", "custom_tool_call":
			if item.CallID == "" {
				result.Status = "missing_call_id"
				continue
			}
			result.Calls++
			if seenCalls[item.CallID] {
				replayedCalls = true
			}
			seenCalls[item.CallID] = true
		case "function_call_output", "custom_tool_call_output":
			if item.CallID == "" {
				result.Status = "missing_result_id"
				continue
			}
			result.Results++
			if seenResults[item.CallID] {
				replayedResults = true
			}
			seenResults[item.CallID] = true
		}
	}
	if replayedCalls && replayedResults {
		result.Status = "replayed_tool_history"
	} else if replayedCalls {
		result.Status = "replayed_call_history"
	} else if replayedResults {
		result.Status = "replayed_result_history"
	}
	return result
}
