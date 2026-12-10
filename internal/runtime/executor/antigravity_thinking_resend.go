package executor

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// antigravityThinkingOnlyResendInstruction mirrors cortexkit/antigravity-auth
// engine/streaming/invalid-output-resend.ts answerInstruction: the single user
// nudge appended to the request body when a thinking-only STOP is resent once.
const antigravityThinkingOnlyResendInstruction = "Your previous attempt did not produce a final answer or a tool call. Continue with a final answer for the user or the next tool call."

// appendAntigravityThinkingOnlyResendInstruction returns the request body with a
// single answer instruction appended, mirroring cortexkit's
// appendThinkingOnlyResendInstruction. The instruction joins the last user turn
// when that turn carries no functionResponse part (keeping ordinary user tails as
// one content); a tool-result tail or any non-user tail instead gains a new user
// content so the historical separate-completion-prompt wire shape is preserved.
// It reports appended=false (and returns the input unchanged) when the body has no contents array
// to extend or the edit fails, so the caller can skip the extra upstream send.
func appendAntigravityThinkingOnlyResendInstruction(payload []byte) ([]byte, bool) {
	if len(payload) == 0 {
		return payload, false
	}
	doc := ojson.NewDoc(payload)
	path := "request.contents"
	contents := doc.Get(path)
	if !contents.IsArray() {
		path = "contents"
		contents = doc.Get(path)
	}
	if !contents.IsArray() {
		return payload, false
	}

	instrPart, errPart := json.Marshal(map[string]string{"text": antigravityThinkingOnlyResendInstruction})
	if errPart != nil {
		return payload, false
	}

	arr := contents.Array()
	if len(arr) > 0 {
		last := arr[len(arr)-1]
		if strings.EqualFold(last.Get("role").String(), "user") {
			parts := last.Get("parts")
			if parts.IsArray() && !antigravityContentPartsHaveFunctionResponse(parts) {
				partRaws := make([]string, 0, len(parts.Array())+1)
				for _, p := range parts.Array() {
					partRaws = append(partRaws, p.Raw)
				}
				partRaws = append(partRaws, string(instrPart))
				partsPath := path + "." + strconv.Itoa(len(arr)-1) + ".parts"
				if err := doc.SetRaw(partsPath, "["+strings.Join(partRaws, ",")+"]"); err != nil {
					return payload, false
				}
				return doc.Bytes(), true
			}
		}
	}

	newContent := `{"role":"user","parts":[` + string(instrPart) + `]}`
	itemRaws := make([]string, 0, len(arr)+1)
	for _, c := range arr {
		itemRaws = append(itemRaws, c.Raw)
	}
	itemRaws = append(itemRaws, newContent)
	if err := doc.SetRaw(path, "["+strings.Join(itemRaws, ",")+"]"); err != nil {
		return payload, false
	}
	return doc.Bytes(), true
}

func antigravityContentPartsHaveFunctionResponse(parts ojson.Result) bool {
	for _, p := range parts.Array() {
		if p.Get("functionResponse").Exists() || p.Get("function_response").Exists() {
			return true
		}
	}
	return false
}
