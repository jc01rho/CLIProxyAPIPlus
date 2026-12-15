package helps

import "github.com/tidwall/gjson"

// ResponsesResponseIsEmpty reports whether a terminal Responses object carries
// nothing a client could use: the upstream reported no output tokens and no
// output item has content.
//
// Some OpenAI-compatible upstreams answer HTTP 200 with a completed response
// that has zero output tokens and an empty output list. That is a dead
// generation, not an answer, so callers treat it as a failure the conductor can
// retry on another credential. Anything this function cannot positively
// classify as empty is reported as non-empty: a response without a usage object
// (the upstream never counted tokens), any usage field that counts generated
// tokens, an incomplete response that names its reason (for example
// max_output_tokens), a status other than completed or incomplete, and any
// output item that is a tool call, encrypted reasoning, a refusal or a kind
// this code does not know.
func ResponsesResponseIsEmpty(response gjson.Result) bool {
	if !response.IsObject() {
		return false
	}
	if response.Get("incomplete_details.reason").String() != "" {
		return false
	}
	switch response.Get("status").String() {
	case "completed", "incomplete", "":
	default:
		return false
	}
	usage := response.Get("usage")
	if !usage.IsObject() {
		return false
	}
	for _, path := range []string{"output_tokens", "completion_tokens", "output_tokens_details.reasoning_tokens", "completion_tokens_details.reasoning_tokens"} {
		if usage.Get(path).Int() > 0 {
			return false
		}
	}
	for _, item := range response.Get("output").Array() {
		if ResponsesOutputItemHasSubstance(item) {
			return false
		}
	}
	return true
}

// ResponsesOutputItemHasSubstance reports whether one Responses output item
// carries content a client could use. An item that is not an object has nothing
// to judge; an object of a kind this code does not know counts as substance.
func ResponsesOutputItemHasSubstance(item gjson.Result) bool {
	if !item.IsObject() {
		return false
	}
	switch item.Get("type").String() {
	case "message":
		for _, part := range item.Get("content").Array() {
			if part.Type == gjson.String {
				if part.String() != "" {
					return true
				}
				continue
			}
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
		for _, path := range []string{"summary", "content"} {
			for _, part := range item.Get(path).Array() {
				if part.Type == gjson.String && part.String() != "" || part.Get("text").String() != "" {
					return true
				}
			}
		}
		return false
	case "function_call", "custom_tool_call":
		return item.Get("name").String() != ""
	default:
		return true
	}
}
