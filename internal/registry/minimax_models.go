package registry

// GetMinimaxModels returns the MiniMax model catalog served through the
// Anthropic Messages endpoint. Context and output limits follow the MiniMax
// Code shared catalog.
func GetMinimaxModels() []*ModelInfo {
	return []*ModelInfo{
		minimaxStaticModel("MiniMax-M4", "MiniMax M4", 400_000, &ThinkingSupport{
			Levels: []string{"low", "medium", "high", "xhigh", "max"},
		}),
		minimaxStaticModel("MiniMax-M3", "MiniMax M3", 512_000, &ThinkingSupport{
			Min:            1024,
			Max:            127_999,
			ZeroAllowed:    true,
			DynamicAllowed: true,
		}),
		minimaxStaticModel("MiniMax-M3.1-Flash", "MiniMax M3.1 Flash", 512_000, &ThinkingSupport{
			Levels: []string{"low", "medium", "high", "xhigh", "max"},
		}),
	}
}

func minimaxStaticModel(id, displayName string, contextLength int, thinking *ThinkingSupport) *ModelInfo {
	return &ModelInfo{
		ID:                        id,
		Name:                      id,
		Object:                    "model",
		Created:                   1790035200,
		OwnedBy:                   "minimax",
		Type:                      "minimax",
		DisplayName:               displayName,
		ContextLength:             contextLength,
		MaxCompletionTokens:       128_000,
		SupportedEndpoints:        []string{"/messages"},
		SupportedInputModalities:  []string{"TEXT", "IMAGE", "VIDEO"},
		SupportedOutputModalities: []string{"TEXT"},
		Thinking:                  thinking,
	}
}
