package content

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// ReaderGateComponentType is the canonical componentBlock name for paywall / reader access gates.
const ReaderGateComponentType = "reader_gate"

func isReaderGateNode(node map[string]any) bool {
	if node == nil || strVal(node["type"]) != "componentBlock" {
		return false
	}
	attrs := mapVal(node["attrs"])
	return strings.TrimSpace(strVal(attrs["component"])) == ReaderGateComponentType
}

// HasReaderGate reports whether the Tiptap JSON document contains a top-level reader_gate block.
func HasReaderGate(raw string) bool {
	_, ok := ExtractReaderGateParams(raw)
	return ok
}

// ExtractReaderGateParams returns the params map of the first top-level reader_gate componentBlock.
func ExtractReaderGateParams(raw string) (map[string]any, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || strVal(doc["type"]) != "doc" {
		return nil, false
	}
	for _, n := range sliceVal(doc["content"]) {
		m, ok := n.(map[string]any)
		if !ok {
			continue
		}
		if isReaderGateNode(m) {
			attrs := mapVal(m["attrs"])
			params := mapVal(attrs["params"])
			if params == nil {
				params = map[string]any{}
			}
			return params, true
		}
	}
	return nil, false
}

// PrepareBodyForSave hashes any plaintext per-post passcode in reader_gate component blocks,
// preserves an existing hash when the editor leaves the passcode field blank, and reports
// whether the document contains a reader_gate block.
func PrepareBodyForSave(rawBody, existingBody string) (string, bool, error) {
	trimmed := strings.TrimSpace(rawBody)
	if trimmed == "" {
		return rawBody, false, nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil || strVal(doc["type"]) != "doc" {
		return rawBody, false, nil
	}
	nodes := sliceVal(doc["content"])
	if len(nodes) == 0 {
		return rawBody, false, nil
	}

	var existingHash, existingVer string
	if prevParams, ok := ExtractReaderGateParams(existingBody); ok {
		existingHash = strings.TrimSpace(strVal(prevParams["passcode_hash"]))
		existingVer = strings.TrimSpace(strVal(prevParams["passcode_ver"]))
	}

	hasGate := false
	modified := false
	for _, n := range nodes {
		m, ok := n.(map[string]any)
		if !ok || !isReaderGateNode(m) {
			continue
		}
		hasGate = true
		attrs := mapVal(m["attrs"])
		if attrs == nil {
			attrs = map[string]any{}
			m["attrs"] = attrs
		}
		params := mapVal(attrs["params"])
		if params == nil {
			params = map[string]any{}
			attrs["params"] = params
		}

		plain := strings.TrimSpace(strVal(params["passcode"]))
		clearFlag, _ := params["clear_passcode"].(bool)
		if !clearFlag {
			clearFlag = strings.EqualFold(strings.TrimSpace(strVal(params["clear_passcode"])), "true")
		}

		if clearFlag {
			delete(params, "passcode")
			delete(params, "passcode_hash")
			delete(params, "passcode_ver")
			delete(params, "clear_passcode")
			modified = true
			continue
		}

		if plain != "" {
			if existingHash != "" && bcrypt.CompareHashAndPassword([]byte(existingHash), []byte(plain)) == nil {
				params["passcode_hash"] = existingHash
				if existingVer == "" {
					existingVer = randomShortHex(6)
				}
				params["passcode_ver"] = existingVer
			} else {
				hashBytes, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
				if err != nil {
					return "", true, err
				}
				params["passcode_hash"] = string(hashBytes)
				params["passcode_ver"] = randomShortHex(6)
			}
			delete(params, "passcode")
			delete(params, "clear_passcode")
			modified = true
		} else {
			if _, hadPlain := params["passcode"]; hadPlain {
				delete(params, "passcode")
				modified = true
			}
			if _, hadClear := params["clear_passcode"]; hadClear {
				delete(params, "clear_passcode")
				modified = true
			}
			// Preserve previously saved per-post passcode hash when re-saving without re-entering it.
			if strings.TrimSpace(strVal(params["passcode_hash"])) == "" && existingHash != "" {
				params["passcode_hash"] = existingHash
				if existingVer == "" {
					existingVer = randomShortHex(6)
				}
				params["passcode_ver"] = existingVer
				modified = true
			}
		}
	}

	if !modified {
		return rawBody, hasGate, nil
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return "", hasGate, err
	}
	return string(b), hasGate, nil
}

// StripPostPasscodeForEditor removes secret hash internals from params while keeping a hint
// boolean (has_passcode) if needed; currently hashes are safe to keep server-side,
// and editor modals only expose the write-only "passcode" input.
func randomShortHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "v1"
	}
	return hex.EncodeToString(buf)
}
