package helps

import "github.com/tidwall/gjson"

// ResponsesResponseIsEmpty reports whether a terminal Responses object carries
// nothing a client could use: the upstream reported zero output tokens and no
// output item has content.
//
// Some OpenAI-compatible upstreams answer HTTP 200 with a completed response
// that has zero output tokens and an empty output list. That is a dead
// generation, not an answer, so callers treat it as a failure the conductor can
// retry on another credential. Anything this function cannot positively
// classify as empty is reported as non-empty: a response without a usage object
// (the upstream never counted tokens), an incomplete response that names its
// reason (for example max_output_tokens), a queued or in-progress status, and
// any output item that is a tool call, encrypted reasoning, a refusal or a kind
// this code does not know.
func ResponsesResponseIsEmpty(response gjson.Result) bool {
	if !response.IsObject() {
		return false
	}
	switch response.Get("status").String() {
	case "queued", "in_progress", "failed", "cancelled":
		return false
	case "incomplete":
		if response.Get("incomplete_details.reason").String() != "" {
			return false
		}
	}
	if !response.Get("usage").IsObject() || response.Get("usage.output_tokens").Int() > 0 {
		return false
	}
	for _, item := range response.Get("output").Array() {
		if responsesOutputItemHasSubstance(item) {
			return false
		}
	}
	return true
}

func responsesOutputItemHasSubstance(item gjson.Result) bool {
	switch item.Get("type").String() {
	case "message":
		for _, part := range item.Get("content").Array() {
			switch part.Get("type").String() {
			case "output_text", "text", "refusal", "":
				if part.Get("text").String() != "" || part.Get("refusal").String() != "" {
					return true
				}
			default:
				return true
			}
		}
		return false
	case "reasoning":
		if item.Get("encrypted_content").String() != "" {
			return true
		}
		for _, part := range item.Get("summary").Array() {
			if part.Get("text").String() != "" {
				return true
			}
		}
		for _, part := range item.Get("content").Array() {
			if part.Get("text").String() != "" {
				return true
			}
		}
		return false
	case "function_call", "custom_tool_call":
		return item.Get("name").String() != ""
	default:
		return true
	}
}
