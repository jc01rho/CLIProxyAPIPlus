// Package registry provides model definitions for various AI service providers.
package registry

// GetZcodeModels returns the GLM ZCode (unofficial) model catalog. The zcode
// provider logs in via ZCode's OAuth but auto-provisions a real Z.AI API key
// and calls api.z.ai directly (Anthropic-compatible messages API).
func GetZcodeModels() []*ModelInfo {
	return []*ModelInfo{
		{
			// glm-5.4 always thinks: api.z.ai rejects thinking.type="disabled" with
			// error 1210 and accepts only the low, high and max effort levels. Declaring
			// the levels (ZeroAllowed false) makes a disable request fall back to "low".
			ID:                        "glm-5.4",
			Object:                    "model",
			Type:                      "claude",
			DisplayName:               "GLM-5.4",
			ContextLength:             1000000,
			MaxCompletionTokens:       131072,
			SupportedInputModalities:  []string{"TEXT"},
			SupportedOutputModalities: []string{"TEXT"},
			Thinking:                  &ThinkingSupport{Levels: []string{"low", "high", "max"}},
		},
		{
			ID:                        "glm-5.3-flash",
			Object:                    "model",
			Type:                      "claude",
			DisplayName:               "GLM-5.3-Flash",
			ContextLength:             1000000,
			MaxCompletionTokens:       131072,
			SupportedInputModalities:  []string{"TEXT"},
			SupportedOutputModalities: []string{"TEXT"},
		},
		{
			ID:                        "glm-5.2",
			Object:                    "model",
			Type:                      "claude",
			DisplayName:               "GLM-5.2",
			ContextLength:             1000000,
			MaxCompletionTokens:       131072,
			SupportedInputModalities:  []string{"TEXT"},
			SupportedOutputModalities: []string{"TEXT"},
		},
	}
}
